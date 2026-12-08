package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"

	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// Process is the outside of the service: where its configuration comes from
// and where it writes.
type Process struct {
	// Lookup reads an environment variable; os.LookupEnv when nil.
	Lookup func(name string) (string, bool)
	// Stdout receives the event log; os.Stdout when nil.
	Stdout io.Writer
	// Stderr receives a boot failure; os.Stderr when nil.
	Stderr io.Writer
	// Dependencies overrides what Build would otherwise construct. Its Logger
	// and Now are filled in when unset.
	Dependencies Dependencies
	// Listening, when not nil, is told the address the server listens on.
	Listening func(address net.Addr)
}

func (process Process) withDefaults() Process {
	if process.Lookup == nil {
		process.Lookup = os.LookupEnv
	}
	if process.Stdout == nil {
		process.Stdout = os.Stdout
	}
	if process.Stderr == nil {
		process.Stderr = os.Stderr
	}

	return process
}

// Serve runs Control until ctx ends or the process is signalled, then shuts
// down in order: background work, HTTP, the runtime's connections, the log
// flush. It returns the process exit code. A boot failure is written to stderr
// by variable name and rule, never by value.
func Serve(ctx context.Context, process Process) int {
	process = process.withDefaults()

	env, err := control.LoadEnv(process.Lookup)
	if err != nil {
		fmt.Fprintln(process.Stderr, err.Error())

		return 1
	}

	deps := process.Dependencies
	if deps.Now == nil {
		deps.Now = clock.System
	}
	if deps.Logger == nil {
		deps.Logger = telemetry.New(
			telemetry.ReadEnvironment(func(name string) string {
				value, _ := process.Lookup(name)

				return value
			}),
			telemetry.Options{Stdout: process.Stdout},
		)
	}
	logger := deps.Logger

	runtime, err := Build(env, deps)
	if err != nil {
		var refused *ConfigError
		if errors.As(err, &refused) {
			fmt.Fprintln(process.Stderr, refused.Error())
		} else {
			fmt.Fprintln(process.Stderr, "Control could not be configured.")
		}

		return 1
	}

	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(env.Port)))
	if err != nil {
		fmt.Fprintln(process.Stderr, "Control could not listen on PORT.")
		_ = runtime.Close()

		return 1
	}
	if process.Listening != nil {
		process.Listening(listener.Addr())
	}

	var exitCode atomic.Int32
	server := control.NewServer(runtime.Handler(), env.Port)
	stopRecovery := func() {}
	shutdown := control.NewShutdown(control.ShutdownParts{
		Logger:   logger,
		Recovery: control.StopFunc(func() { stopRecovery() }),
		// Shutdown stops accepting and returns when the in-flight requests are done.
		Server:      control.CloseFunc(func() error { return server.Shutdown(context.Background()) }),
		Runtime:     control.CloseFunc(runtime.Close),
		SetExitCode: func(code int) { exitCode.Store(int32(code)) },
	})

	running, stop := context.WithCancel(ctx)
	defer stop()
	wait := shutdown.OnSignal(running)

	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			exitCode.Store(1)
			logger.Emit(telemetry.Error, protocol.Event{
				Event:       "control.service.failed",
				Outcome:     "failed",
				FailureCode: "service_unavailable",
				ErrorType:   control.ErrorType(err),
			})
			stop()
		}
	}()

	stopRecovery = runtime.StartRecovery()
	logger.Emit(telemetry.Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	count, report := FeatureReport(runtime.Features)
	logger.Emit(telemetry.Info, protocol.Event{Event: "control.service.features", Count: &count, Features: report})

	wait()

	return int(exitCode.Load())
}
