// Package media runs the native media tools and reads their reports.
package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Command is a process to run: an executable and its arguments, never a shell string.
type Command struct {
	Name string
	Args []string
}

// Options bounds one command.
type Options struct {
	Timeout time.Duration
	// StdinFrom feeds this command's stdin from another command's stdout; both must exit 0.
	StdinFrom *Command
}

// Runner runs a command and returns its stdout. Aborting ctx kills the command
// (and its producer) and returns the abort cause.
type Runner func(ctx context.Context, name string, args []string, options Options) (string, error)

const (
	// StderrTailBytes is how much of a failed command's stderr is kept: enough to classify the failure.
	StderrTailBytes = 4 * 1024
	// StdoutLimitBytes bounds a report: the commands answer on stdout in a few lines.
	StdoutLimitBytes = 1024 * 1024
	// exitWaitDelay bounds the wait for a command's output pipes once it has exited.
	exitWaitDelay = 2 * time.Second
)

// ExitCodeKilled is the exit code of a command that was killed rather than exiting.
const ExitCodeKilled = -1

// CommandFailure is a command that ran and did not exit 0: it failed, was killed
// at its timeout, or overran the stdout limit. StderrTail exists only to classify
// the failure; it is tool output and must never be logged or returned.
type CommandFailure struct {
	Command    string
	ExitCode   int
	StderrTail string
}

func (failure *CommandFailure) Error() string {
	if failure.ExitCode == ExitCodeKilled {
		return failure.Command + " exited with code unknown"
	}

	return fmt.Sprintf("%s exited with code %d", failure.Command, failure.ExitCode)
}

// tail keeps only the last StderrTailBytes written, so a chatty tool never blocks on a full pipe.
type tail struct {
	mu    sync.Mutex
	bytes []byte
}

func (t *tail) Write(chunk []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bytes = append(t.bytes, chunk...)
	if len(t.bytes) > 2*StderrTailBytes {
		t.bytes = append(t.bytes[:0], t.bytes[len(t.bytes)-StderrTailBytes:]...)
	}

	return len(chunk), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.bytes) > StderrTailBytes {
		return string(t.bytes[len(t.bytes)-StderrTailBytes:])
	}

	return string(t.bytes)
}

// report collects stdout up to StdoutLimitBytes and calls overflow once past it.
type report struct {
	mu       sync.Mutex
	bytes    []byte
	exceeded bool
	overflow func()
}

func (r *report) Write(chunk []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exceeded || len(r.bytes)+len(chunk) > StdoutLimitBytes {
		if !r.exceeded {
			r.exceeded = true
			r.overflow()
		}

		return len(chunk), nil
	}

	r.bytes = append(r.bytes, chunk...)

	return len(chunk), nil
}

// childEnvironmentVariables is all a child inherits of the Executor's
// environment: where to find executables, and a home, temporary directory, and
// locale for fontconfig and the like. The rest holds the role token and storage
// credentials, which no media tool needs.
var childEnvironmentVariables = []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}

func childEnvironment() []string {
	environment := []string{}
	for _, name := range childEnvironmentVariables {
		if value, set := os.LookupEnv(name); set {
			environment = append(environment, name+"="+value)
		}
	}

	return environment
}

type stage struct {
	name   string
	cmd    *exec.Cmd
	stderr *tail
	code   int
}

func newStage(command Command) *stage {
	cmd := exec.Command(command.Name, command.Args...)
	cmd.Env = childEnvironment()
	cmd.WaitDelay = exitWaitDelay
	stderr := &tail{}
	cmd.Stderr = stderr

	return &stage{name: command.Name, cmd: cmd, stderr: stderr}
}

// Run runs a command without a shell and returns its stdout. With StdinFrom, the
// producer's stdout is piped into the command's stdin and the pair succeeds only
// if both exit 0, so a truncated stream can never pass as output. stderr is
// drained into a bounded tail for classification only.
func Run(ctx context.Context, name string, args []string, options Options) (string, error) {
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}

	consumer := newStage(Command{Name: name, Args: args})
	stages := []*stage{consumer}
	if options.StdinFrom != nil {
		stages = []*stage{newStage(*options.StdinFrom), consumer}
	}

	var kill sync.Once
	killAll := func() {
		kill.Do(func() {
			for _, running := range stages {
				if running.cmd.Process != nil {
					_ = running.cmd.Process.Kill()
				}
			}
		})
	}

	stdout := &report{overflow: func() { go killAll() }}
	consumer.cmd.Stdout = stdout

	if len(stages) == 2 {
		reader, writer, err := os.Pipe()
		if err != nil {
			return "", err
		}

		stages[0].cmd.Stdout = writer
		consumer.cmd.Stdin = reader
		defer reader.Close()
		defer writer.Close()
	}

	started := 0
	for _, starting := range stages {
		if err := starting.cmd.Start(); err != nil {
			for _, running := range stages[:started] {
				_ = running.cmd.Process.Kill()
				_ = running.cmd.Wait()
			}

			return "", err
		}
		started++
	}

	if len(stages) == 2 {
		// The children hold the pipe now; keeping these open would hide the producer's EOF.
		_ = consumer.cmd.Stdin.(*os.File).Close()
		_ = stages[0].cmd.Stdout.(*os.File).Close()
	}

	timeout := time.AfterFunc(options.Timeout, killAll)
	defer timeout.Stop()
	stopOnAbort := context.AfterFunc(ctx, killAll)
	defer stopOnAbort()

	var exits sync.WaitGroup
	for _, running := range stages {
		exits.Add(1)
		go func() {
			defer exits.Done()
			_ = running.cmd.Wait()
			running.code = running.cmd.ProcessState.ExitCode()
			// A failed stage, or a consumer that stopped reading, leaves nothing worth waiting for.
			if running.code != 0 || running == consumer {
				killAll()
			}
		}()
	}
	exits.Wait()

	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}

	for _, finished := range stages {
		if finished.code != 0 {
			return "", &CommandFailure{
				Command:    finished.name,
				ExitCode:   finished.code,
				StderrTail: finished.stderr.String(),
			}
		}
	}

	if stdout.exceeded {
		return "", &CommandFailure{Command: name, ExitCode: ExitCodeKilled}
	}

	return string(stdout.bytes), nil
}
