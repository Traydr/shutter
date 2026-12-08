package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// output is a process stream that several goroutines may write.
type output struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (stream *output) Write(written []byte) (int, error) {
	stream.mutex.Lock()
	defer stream.mutex.Unlock()

	return stream.buffer.Write(written)
}

func (stream *output) String() string {
	stream.mutex.Lock()
	defer stream.mutex.Unlock()

	return stream.buffer.String()
}

// events decodes the JSON lines of an event log.
func (stream *output) events(t *testing.T) []map[string]any {
	t.Helper()

	events := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(stream.String()), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("stdout carries a line that is not a JSON event: %q", line)
		}
		events = append(events, event)
	}

	return events
}

func named(events []map[string]any, name string) []map[string]any {
	matching := []map[string]any{}
	for _, event := range events {
		if event["event"] == name {
			matching = append(matching, event)
		}
	}

	return matching
}

// freePort is a port nothing listened on a moment ago.
func freePort(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

// process is one run of the service.
type process struct {
	stdout *output
	stderr *output
	exit   chan int
	stop   context.CancelFunc
	port   string
}

// start runs Serve on a free port and returns once it listens.
func start(t *testing.T, environment map[string]string) *process {
	t.Helper()

	ctx, stop := context.WithCancel(context.Background())
	running := &process{stdout: &output{}, stderr: &output{}, exit: make(chan int, 1), stop: stop, port: freePort(t)}
	environment["PORT"] = running.port

	listening := make(chan struct{})
	go func() {
		running.exit <- Serve(ctx, Process{
			Lookup:    lookupIn(environment),
			Stdout:    running.stdout,
			Stderr:    running.stderr,
			Listening: func(net.Addr) { close(listening) },
		})
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-running.exit:
		case <-time.After(10 * time.Second):
		}
	})

	select {
	case <-listening:
	case code := <-running.exit:
		running.exit <- code
		t.Fatalf("the service exited with %d before listening: %s", code, running.stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not listen")
	}

	return running
}

func (running *process) get(t *testing.T, path string) (int, string) {
	t.Helper()

	response, err := http.Get("http://127.0.0.1:" + running.port + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}

	return response.StatusCode, string(body)
}

// finish ends the run and returns its exit code.
func (running *process) finish(t *testing.T) int {
	t.Helper()

	running.stop()
	select {
	case code := <-running.exit:
		running.exit <- code

		return code
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not stop")

		return -1
	}
}

func TestServeRunsTheServiceUntilItIsToldToStop(t *testing.T) {
	running := start(t, map[string]string{})

	if status, body := running.get(t, "/healthz"); status != http.StatusOK {
		t.Errorf("healthz answered %d %s", status, body)
	}
	// Nothing is configured, so the Job API answers its fallback.
	if status, body := running.get(t, "/v1/spaces/example/sources/source/previews/video"); status != http.StatusServiceUnavailable || body != `{"error":{"code":"service_unavailable"}}` {
		t.Errorf("a job read answered %d %s", status, body)
	}

	if code := running.finish(t); code != 0 {
		t.Errorf("exit code %d; stderr %s", code, running.stderr.String())
	}
	if running.stderr.String() != "" {
		t.Errorf("stderr: %s", running.stderr.String())
	}

	events := running.stdout.events(t)
	started := named(events, "control.service.started")
	if len(started) != 1 || started[0]["outcome"] != "ready" || started[0]["level"] != "info" {
		t.Errorf("started events %v", started)
	}
	features := named(events, "control.service.features")
	// The inputs of each feature, in the order runtime.ts lists them.
	wantFeatures := "spaceRegistry=DATABASE_URL,SHUTTER_ENCRYPTION_KEY jobApi=DATABASE_URL,SHUTTER_ENCRYPTION_KEY " +
		"edgeConfig=DATABASE_URL,SHUTTER_ENCRYPTION_KEY,EDGE_CONFIG_TOKEN adminApi=DATABASE_URL,SHUTTER_ENCRYPTION_KEY,ADMIN_API_TOKEN " +
		"masterStore=S3_ENDPOINT,S3_ACCESS_KEY_ID,S3_SECRET_ACCESS_KEY,S3_BUCKET " +
		"sourcePurge=DATABASE_URL,SHUTTER_ENCRYPTION_KEY,S3_ENDPOINT,S3_ACCESS_KEY_ID,S3_SECRET_ACCESS_KEY,S3_BUCKET," +
		"CLOUDFLARE_ZONE_ID,CLOUDFLARE_CACHE_PURGE_TOKEN,EDGE_BASE_URL,ORIGIN_AUTH_TOKEN " +
		"imgproxy=IMGPROXY_BASE_URL,IMGPROXY_KEY,IMGPROXY_SALT,IMGPROXY_SECRET " +
		"executorDispatch=VIDEO_EXECUTOR_BASE_URL,VIDEO_EXECUTOR_TOKEN,PDF_EXECUTOR_BASE_URL,PDF_EXECUTOR_TOKEN"
	if len(features) != 1 || features[0]["count"] != float64(8) || features[0]["features"] != wantFeatures {
		t.Errorf("feature events %v", features)
	}
	if stopping := named(events, "control.service.stopping"); len(stopping) != 1 {
		t.Errorf("stopping events %v", stopping)
	}
	// The health check is not logged; the job read is, by its route template.
	completed := named(events, "control.http.completed")
	if len(completed) != 1 || completed[0]["httpRoute"] != "/v1/spaces/:spaceId/sources/:sourceId/previews/:kind" {
		t.Errorf("request events %v", completed)
	}
	if failed := named(events, "control.service.failed"); len(failed) != 0 {
		t.Errorf("failure events %v", failed)
	}
}

func TestServeDoesNotExitBeneathARequestItIsStillServing(t *testing.T) {
	running := start(t, with(nil))

	// A request whose body is still arriving is in its handler when the
	// service is told to stop.
	connection, err := net.Dial("tcp", "127.0.0.1:"+running.port)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	const body = `{"spaceId":`
	head := "POST /internal/v2/optimize HTTP/1.1\r\nHost: control\r\nAuthorization: Bearer " + token +
		"\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)+1) + "\r\n\r\n"
	if _, err := io.WriteString(connection, head+body); err != nil {
		t.Fatal(err)
	}
	// Give the handler time to start reading before the service is stopped.
	time.Sleep(200 * time.Millisecond)

	running.stop()
	// The drain's own budget is three seconds. Past it the service still
	// waits for the request, where exiting would reset the connection.
	select {
	case code := <-running.exit:
		t.Fatalf("the service exited with %d beneath a request it was still serving", code)
	case <-time.After(3500 * time.Millisecond):
	}

	if _, err := io.WriteString(connection, "}"); err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(connection)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(answer), "HTTP/1.1 400 Bad Request\r\n") || !strings.HasSuffix(string(answer), `{"error":{"code":"request_invalid"}}`) {
		t.Errorf("the request was answered %q", answer)
	}

	select {
	case code := <-running.exit:
		running.exit <- code
		if code != 0 {
			t.Errorf("exit code %d; stderr %s", code, running.stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the service did not exit once the request was answered")
	}
}

func TestServeReportsEveryFeatureReadyWithAFullEnvironment(t *testing.T) {
	running := start(t, with(nil))

	// The pool connects lazily: an unreachable database fails requests, not the boot.
	if status, _ := running.get(t, "/healthz"); status != http.StatusOK {
		t.Errorf("healthz answered %d", status)
	}
	if code := running.finish(t); code != 0 {
		t.Errorf("exit code %d; stderr %s", code, running.stderr.String())
	}

	features := named(running.stdout.events(t), "control.service.features")
	if len(features) != 1 || features[0]["count"] != float64(0) {
		t.Fatalf("feature events %v", features)
	}
	if _, present := features[0]["features"]; present {
		t.Errorf("a full environment reports missing inputs: %v", features[0])
	}
	for _, secret := range []string{token, "736563726574", strings.Repeat("a", 64), "shutter:secret"} {
		if strings.Contains(running.stdout.String(), secret) {
			t.Error("the event log carries a configured secret")
		}
	}
}

func TestServeRefusesToBootOnAMalformedValue(t *testing.T) {
	cases := []struct {
		name        string
		environment map[string]string
		stderr      string
		secret      string
	}{
		{
			"an encryption key of the wrong length",
			map[string]string{"SHUTTER_ENCRYPTION_KEY": "not-a-key-0123456789"},
			"SHUTTER_ENCRYPTION_KEY is set but not usable: expected 32 bytes encoded as hex or base64url\n",
			"not-a-key-0123456789",
		},
		{
			"a database URL for another database",
			map[string]string{"DATABASE_URL": "mysql://shutter:hunter2hunter2@db.internal/shutter"},
			"DATABASE_URL is set but not usable: expected a postgres:// or postgresql:// URL\n",
			"hunter2hunter2",
		},
		{
			"a port that is not one",
			map[string]string{"PORT": "seventy-thousand"},
			"invalid environment variables: PORT\n",
			"seventy-thousand",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stdout, stderr := &output{}, &output{}
			if _, set := testCase.environment["PORT"]; !set {
				testCase.environment["PORT"] = freePort(t)
			}

			listened := false
			code := Serve(context.Background(), Process{
				Lookup:    lookupIn(testCase.environment),
				Stdout:    stdout,
				Stderr:    stderr,
				Listening: func(net.Addr) { listened = true },
			})

			if code != 1 || listened {
				t.Errorf("exit code %d, listened %t", code, listened)
			}
			if stderr.String() != testCase.stderr {
				t.Errorf("stderr %q", stderr.String())
			}
			if strings.Contains(stderr.String()+stdout.String(), testCase.secret) {
				t.Error("the boot failure repeats the value")
			}
		})
	}
}

func TestServeFailsWhenThePortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	stdout, stderr := &output{}, &output{}
	code := Serve(context.Background(), Process{
		Lookup: lookupIn(map[string]string{"PORT": strconv.Itoa(taken.Addr().(*net.TCPAddr).Port)}),
		Stdout: stdout,
		Stderr: stderr,
	})
	if code != 1 || stderr.String() != "Control could not listen on PORT.\n" {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}
