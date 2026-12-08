package media

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"shutter/executor/internal/protocol"
)

func shell(ctx context.Context, script string, options Options) (string, error) {
	if options.Timeout == 0 {
		options.Timeout = 10 * time.Second
	}

	return Run(ctx, "sh", []string{"-c", script}, options)
}

func TestRunReturnsStdout(t *testing.T) {
	out, err := shell(context.Background(), "printf report", Options{})
	if err != nil || out != "report" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestRunPassesPathButNoCredentials(t *testing.T) {
	t.Setenv("EXECUTOR_ROLE_TOKEN", "role-token")
	t.Setenv("S3_SECRET_ACCESS_KEY", "storage-secret")
	out, err := shell(context.Background(), `printf '%s|%s|%s' "${PATH:+path}" "$EXECUTOR_ROLE_TOKEN" "$S3_SECRET_ACCESS_KEY"`, Options{})
	if err != nil || out != "path||" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestRunDrainsStderrInsteadOfBlocking(t *testing.T) {
	out, err := shell(context.Background(), "head -c 1048576 /dev/zero >&2; printf done", Options{})
	if err != nil || out != "done" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestRunFailsWithExitCodeAndBoundedStderrTail(t *testing.T) {
	_, err := shell(context.Background(), "head -c 100000 /dev/zero | tr '\\0' x >&2; printf 'the end' >&2; exit 7", Options{})
	var failed *CommandFailure
	if !errors.As(err, &failed) {
		t.Fatalf("got %v, want a CommandFailure", err)
	}
	if failed.ExitCode != 7 || len(failed.StderrTail) != StderrTailBytes || !strings.HasSuffix(failed.StderrTail, "the end") {
		t.Fatalf("exit %d, tail of %d bytes", failed.ExitCode, len(failed.StderrTail))
	}
	if strings.Contains(failed.Error(), "the end") {
		t.Fatal("stderr leaked into the error message")
	}
}

func TestRunKillsACommandAtItsTimeout(t *testing.T) {
	started := time.Now()
	_, err := shell(context.Background(), "exec sleep 30", Options{Timeout: 100 * time.Millisecond})
	var failed *CommandFailure
	if !errors.As(err, &failed) || failed.ExitCode != ExitCodeKilled {
		t.Fatalf("got %v, want a killed CommandFailure", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("the command outlived its timeout")
	}
}

func TestRunStopsWithTheAbortCause(t *testing.T) {
	abandoned := errors.New("attempt abandoned")
	ctx, abort := context.WithCancelCause(context.Background())
	time.AfterFunc(100*time.Millisecond, func() { abort(abandoned) })
	started := time.Now()
	_, err := shell(ctx, "exec sleep 30", Options{})
	if !errors.Is(err, abandoned) || time.Since(started) > 5*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(started))
	}
}

func TestRunDoesNotStartForAnAbandonedAttempt(t *testing.T) {
	abandoned := errors.New("attempt abandoned")
	ctx, abort := context.WithCancelCause(context.Background())
	abort(abandoned)
	marker := t.TempDir() + "/started"
	_, err := shell(ctx, "touch "+marker, Options{})
	if !errors.Is(err, abandoned) {
		t.Fatalf("got %v", err)
	}
	if out, _ := shell(context.Background(), "test -e "+marker+" && printf yes || printf no", Options{}); out != "no" {
		t.Fatal("the command ran")
	}
}

func TestRunFailsWithTheSpawnErrorForAMissingExecutable(t *testing.T) {
	_, err := Run(context.Background(), "shutter-no-such-tool", nil, Options{Timeout: time.Second})
	var failed *CommandFailure
	if err == nil || errors.As(err, &failed) {
		t.Fatalf("got %v, want a spawn error", err)
	}
}

func TestRunRejectsStdoutBeyondTheReportLimit(t *testing.T) {
	_, err := shell(context.Background(), "head -c 2097152 /dev/zero", Options{})
	var failed *CommandFailure
	if !errors.As(err, &failed) || failed.ExitCode != ExitCodeKilled {
		t.Fatalf("got %v", err)
	}
}

func producer(script string) *Command {
	return &Command{Name: "sh", Args: []string{"-c", script}}
}

func TestRunPipesTheProducerIntoTheCommand(t *testing.T) {
	out, err := shell(context.Background(), "tr a-z A-Z", Options{StdinFrom: producer("printf piped")})
	if err != nil || out != "PIPED" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestRunFailsWhenTheProducerFailsThoughTheConsumerExitedZero(t *testing.T) {
	_, err := shell(context.Background(), "cat >/dev/null", Options{StdinFrom: producer("printf partial; exit 3")})
	var failed *CommandFailure
	if !errors.As(err, &failed) || failed.ExitCode != 3 {
		t.Fatalf("got %v, want the producer's failure", err)
	}
}

func TestRunStopsAProducerWhoseConsumerGaveUp(t *testing.T) {
	started := time.Now()
	_, err := shell(context.Background(), "exit 5", Options{StdinFrom: producer("exec sleep 30")})
	var failed *CommandFailure
	if !errors.As(err, &failed) || time.Since(started) > 5*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(started))
	}
}

func TestRunKillsBothCommandsWhenAbandoned(t *testing.T) {
	abandoned := errors.New("attempt abandoned")
	ctx, abort := context.WithCancelCause(context.Background())
	time.AfterFunc(100*time.Millisecond, func() { abort(abandoned) })
	started := time.Now()
	_, err := shell(ctx, "exec sleep 30", Options{StdinFrom: producer("exec sleep 30")})
	if !errors.Is(err, abandoned) || time.Since(started) > 5*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(started))
	}
}

func riff(chunk string, payload []byte) []byte {
	out := append([]byte("RIFF\x00\x00\x00\x00WEBP"), chunk...)
	out = append(out, 0, 0, 0, 0)
	out = append(out, payload...)

	return append(out, make([]byte, 16)...)
}

func TestReadWebPDimensions(t *testing.T) {
	cases := map[string]struct {
		bytes []byte
		want  Dimensions
	}{
		"lossy":    {riff("VP8 ", []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 0x80, 0x07, 0x38, 0x04}), Dimensions{1920, 1080}},
		"lossless": {riff("VP8L", []byte{0x2f, 0x7f, 0xc7, 0x0d, 0x01}), Dimensions{1920, 1080}},
		"extended": {riff("VP8X", []byte{0, 0, 0, 0, 0x7f, 0x07, 0x00, 0x37, 0x04, 0x00}), Dimensions{1920, 1080}},
	}
	for name, test := range cases {
		got, err := ReadWebPDimensions(test.bytes)
		if err != nil || got != test.want {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}

	for name, bytes := range map[string][]byte{
		"empty":           nil,
		"not RIFF":        append([]byte("JUNK"), make([]byte, 40)...),
		"wrong lossy tag": riff("VP8 ", make([]byte, 10)),
		"unknown chunk":   riff("ALPH", make([]byte, 10)),
	} {
		_, err := ReadWebPDimensions(bytes)
		var failure *protocol.ProcessingFailure
		if !errors.As(err, &failure) || failure.Code != protocol.FailureSourceCorrupt || failure.Retryable {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestParsePDFInfo(t *testing.T) {
	page, ok := ParsePDFInfo("Title:          Report\nPages:          12\nPage    1 size: 612 x 792 pts (letter)\nPage    1 rot:  90\nPage    1 MediaBox:     0.00     0.00   612.00   792.00\nPage    1 CropBox:      0.00     0.00   612.00   792.00\n")
	if !ok || page != (PDFFirstPage{Pages: 12, Rotation: 90, Width: 612, Height: 792}) {
		t.Fatalf("got %+v, %v", page, ok)
	}

	// A document string cannot smuggle in page lines ahead of pdfinfo's own.
	page, ok = ParsePDFInfo("Title:          x\nPages:          9999\nPage    1 rot:  270\nPage    1 MediaBox: 0 0 1 1\nPages:          2\nPage    1 rot:  0\nPage    1 MediaBox:     10.00     20.00   110.00   220.00\n")
	if !ok || page != (PDFFirstPage{Pages: 2, Rotation: 0, Width: 100, Height: 200}) {
		t.Fatalf("got %+v, %v", page, ok)
	}

	for name, info := range map[string]string{
		"no pages":      "Page    1 rot:  0\nPage    1 MediaBox: 0 0 612 792\n",
		"zero pages":    "Pages: 0\nPage    1 rot:  0\nPage    1 MediaBox: 0 0 612 792\n",
		"odd rotation":  "Pages: 1\nPage    1 rot:  45\nPage    1 MediaBox: 0 0 612 792\n",
		"empty box":     "Pages: 1\nPage    1 rot:  0\nPage    1 MediaBox: 0 0 0 792\n",
		"non-numeric":   "Pages: 1\nPage    1 rot:  0\nPage    1 MediaBox: 0 0 wide 792\n",
		"infinite edge": "Pages: 1\nPage    1 rot:  0\nPage    1 MediaBox: 0 0 inf 792\n",
	} {
		if _, ok := ParsePDFInfo(info); ok {
			t.Errorf("%s: parsed", name)
		}
	}
}
