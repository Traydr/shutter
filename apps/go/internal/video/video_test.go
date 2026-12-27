package video

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"shutter/internal/media"
	"shutter/internal/protocol"
)

// frame is a real 3x5 libwebp frame (`-c:v libwebp -quality 90`).
var frame, _ = base64.StdEncoding.DecodeString(
	"UklGRkAAAABXRUJQVlA4IDQAAAAwAgCdASoDAAUAAMASJaACdLoB+AH4AARoAAD++kXL/3easNN39a3/9aOfron+tHP/WVgA",
)

var sourceBytes = func() []byte {
	out := make([]byte, 1024*1024)
	for i := range out {
		out[i] = byte(i*31 + i>>8)
	}

	return out
}()

// answer is how the origin treats one request: honoring its range, ignoring it,
// never answering, or answering with a bare status.
type answer struct {
	whole  bool
	hang   bool
	status int
}

var honorRange = answer{}

// origin is a TLS source origin that records the Range of every request.
type origin struct {
	*httptest.Server
	mu     sync.Mutex
	ranges []string
}

func newOrigin(t *testing.T, content []byte, decide func(byteRange string, index int) answer) *origin {
	t.Helper()
	recorded := &origin{}
	recorded.Server = httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		byteRange := request.Header.Get("Range")
		recorded.mu.Lock()
		index := len(recorded.ranges)
		recorded.ranges = append(recorded.ranges, byteRange)
		recorded.mu.Unlock()

		planned := honorRange
		if decide != nil {
			planned = decide(byteRange, index)
		}

		switch {
		case planned.hang:
			<-request.Context().Done()
		case planned.status != 0:
			response.WriteHeader(planned.status)
		case planned.whole:
			request.Header.Del("Range")
			http.ServeContent(response, request, "", time.Time{}, bytes.NewReader(content))
		default:
			http.ServeContent(response, request, "", time.Time{}, bytes.NewReader(content))
		}
	}))
	t.Cleanup(recorded.Close)

	return recorded
}

func (o *origin) seen() []string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return slices.Clone(o.ranges)
}

func (o *origin) dependencies(run media.Runner) Dependencies {
	return Dependencies{
		Sources:              o.Client(),
		Run:                  run,
		AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: o.URL}},
	}
}

func paths(t *testing.T) Request {
	t.Helper()
	directory := t.TempDir()

	return Request{InputPath: filepath.Join(directory, "source"), OutputPath: filepath.Join(directory, "preview.webp")}
}

type result int

const (
	writesFrame result = iota
	writesEmpty
	fails
)

// ffmpegCall is the input ffmpeg was given, whether it was asked to seek to one
// second, and whether it was asked for a bright frame.
type ffmpegCall struct {
	input   string
	seeking bool
	bright  bool
	args    []string
}

// fakeFFmpeg reads its input the way ffmpeg does (two byte ranges over HTTP,
// giving up on one after readTimeout, or the local file), then writes what
// decide picks. Like media.Run, it returns the abort cause when the attempt is
// abandoned.
type fakeFFmpeg struct {
	decide      func(ffmpegCall) result
	readTimeout time.Duration
	mu          sync.Mutex
	calls       []ffmpegCall
}

func (fake *fakeFFmpeg) run(ctx context.Context, name string, args []string, _ media.Options) (string, error) {
	call := ffmpegCall{
		input:   args[slices.Index(args, "-i")+1],
		seeking: slices.Contains(args, "-ss"),
		bright:  args[slices.Index(args, "-vf")+1] == brightFilter,
		args:    args,
	}
	fake.mu.Lock()
	fake.calls = append(fake.calls, call)
	fake.mu.Unlock()

	if err := fake.read(ctx, call.input); err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}

		return "", &media.CommandFailure{Command: name, ExitCode: 1, StderrTail: "Input/output error"}
	}

	picked := writesFrame
	if fake.decide != nil {
		picked = fake.decide(call)
	}

	switch picked {
	case fails:
		return "", &media.CommandFailure{Command: name, ExitCode: 1}
	case writesEmpty:
		return "", os.WriteFile(args[len(args)-1], nil, 0o600)
	default:
		return "", os.WriteFile(args[len(args)-1], frame, 0o600)
	}
}

func (fake *fakeFFmpeg) read(ctx context.Context, input string) error {
	if _, err := os.Stat(input); err == nil {
		_, err := os.ReadFile(input)

		return err
	}

	timeout := fake.readTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}

	for _, byteRange := range []string{"bytes=0-1023", "bytes=500000-500999"} {
		bounded, cancel := context.WithTimeout(ctx, timeout)
		request, _ := http.NewRequestWithContext(bounded, http.MethodGet, input, nil)
		request.Header.Set("Range", byteRange)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			cancel()

			return err
		}

		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		cancel()
		if err != nil || response.StatusCode != http.StatusPartialContent {
			return errors.New("source unavailable")
		}
	}

	return nil
}

func (fake *fakeFFmpeg) inputs(local string) []bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var readLocal []bool
	for _, call := range fake.calls {
		readLocal = append(readLocal, call.input == local)
	}

	return readLocal
}

func refused(url string) bool {
	response, err := http.Get(url)
	if err == nil {
		response.Body.Close()
	}

	return err != nil
}

func wantFailure(t *testing.T, err error, code protocol.FailureCode, retryable bool) {
	t.Helper()
	var failure *protocol.ProcessingFailure
	if !errors.As(err, &failure) || failure.Code != code || failure.Retryable != retryable {
		t.Fatalf("got %v, want %s (retryable %v)", err, code, retryable)
	}
}

func TestProcessPreviewReadsOnlyTheRangesFFmpegAsksForThroughALoopbackProxy(t *testing.T) {
	source := newOrigin(t, sourceBytes, nil)
	capture := &fakeFFmpeg{}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil {
		t.Fatal(err)
	}
	if preview.Width != 3 || preview.Height != 5 || !bytes.Equal(preview.Bytes, frame) {
		t.Fatalf("got %dx%d, %d bytes", preview.Width, preview.Height, len(preview.Bytes))
	}

	url := capture.calls[0].input
	if !regexp.MustCompile(`^http://127\.0\.0\.1:\d+/[A-Za-z0-9_-]{43}$`).MatchString(url) {
		t.Fatalf("proxy URL %q", url)
	}

	want := []string{
		"-hide_banner", "-loglevel", "error",
		"-noauto_conversion_filters", "-ss", "1", "-t", "10",
		"-threads", "4", "-max_pixels", "33177600",
		"-format_whitelist", "mov,matroska,avi,mpegts,flv,ogg,asf,mpeg",
		"-protocol_whitelist", "http,tcp", "-multiple_requests", "1", "-rw_timeout", "150000000",
		"-i", url,
		"-frames:v", "1",
		"-vf", "format=yuv420p|yuvj420p|yuv422p|yuvj422p|yuv444p|yuvj444p" +
			"|yuv420p10|yuv422p10|yuv444p10|yuv420p12|yuv422p12|yuv444p12," +
			"scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease," +
			"format=yuv420p,signalstats," +
			"metadata=mode=select:key=lavfi.signalstats.YAVG:value=32:function=greater," +
			"thumbnail=24",
		"-c:v", "libwebp", "-quality", "90", "-compression_level", "4",
		"-y", request.OutputPath,
	}
	if len(capture.calls) != 1 || !slices.Equal(capture.calls[0].args, want) {
		t.Fatalf("ffmpeg ran %d times with\n%q\nwant\n%q", len(capture.calls), capture.calls[0].args, want)
	}

	// The proxy fetches windows, so ffmpeg's two reads reach the origin as the windows that hold them.
	ranges := source.seen()
	if len(ranges) != 3 || ranges[0] != "bytes=0-0" {
		t.Fatalf("origin saw %q", ranges)
	}
	if _, err := os.Stat(request.InputPath); !os.IsNotExist(err) {
		t.Fatal("the source was downloaded although the origin honors ranges")
	}
	if !refused(url) {
		t.Fatal("the proxy outlived the capture")
	}
}

func TestProcessPreviewDownloadsWhenTheOriginIgnoresRange(t *testing.T) {
	source := newOrigin(t, sourceBytes, func(string, int) answer { return answer{whole: true} })
	capture := &fakeFFmpeg{}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 || preview.Height != 5 {
		t.Fatalf("got %+v, %v", preview.Width, err)
	}

	downloaded, _ := os.ReadFile(request.InputPath)
	if !bytes.Equal(downloaded, sourceBytes) || len(source.seen()) != 1 {
		t.Fatalf("downloaded %d bytes over %q", len(downloaded), source.seen())
	}

	want := []string{"-protocol_whitelist", "file", "-i", request.InputPath}
	args := capture.calls[0].args
	at := slices.Index(args, "-protocol_whitelist")
	if len(capture.calls) != 1 || !slices.Equal(args[at:at+4], want) {
		t.Fatalf("ffmpeg ran with %q", args)
	}
}

func TestProcessPreviewFallsBackToADownloadWhenTheOriginStopsHonoringRanges(t *testing.T) {
	source := newOrigin(t, sourceBytes, func(_ string, index int) answer {
		return answer{whole: index >= 2}
	})
	capture := &fakeFFmpeg{}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 {
		t.Fatalf("got %v", err)
	}
	if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("ffmpeg read locally: %v", got)
	}
	if ranges := source.seen(); ranges[len(ranges)-1] != "" {
		t.Fatalf("the fallback asked for a range: %q", ranges)
	}
}

func TestProcessPreviewCapturesTheOneSecondFrameWhenNoneIsBright(t *testing.T) {
	source := newOrigin(t, sourceBytes, nil)
	capture := &fakeFFmpeg{decide: func(call ffmpegCall) result {
		if call.bright {
			return writesEmpty
		}

		return writesFrame
	}}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 {
		t.Fatalf("got %v", err)
	}
	if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, false}) {
		t.Fatalf("ffmpeg read locally: %v", got)
	}
	if second := capture.calls[1]; second.bright || !second.seeking {
		t.Fatalf("the second capture was not the plain one-second frame: %q", second.args)
	}
}

func TestProcessPreviewCapturesTheFirstFrameOfAClipShorterThanTheSeek(t *testing.T) {
	source := newOrigin(t, sourceBytes, nil)
	capture := &fakeFFmpeg{decide: func(call ffmpegCall) result {
		if call.seeking {
			return writesEmpty
		}

		return writesFrame
	}}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 {
		t.Fatalf("got %v", err)
	}
	if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, false, false}) {
		t.Fatalf("ffmpeg read locally: %v", got)
	}
	if capture.calls[2].seeking {
		t.Fatal("the last capture did not drop the seek")
	}
}

func TestProcessPreviewFailsAsCorruptOnlyOnceADownloadedCopyHasNoFrame(t *testing.T) {
	for name, picked := range map[string]result{"ffmpeg fails": fails, "ffmpeg writes nothing": writesEmpty} {
		source := newOrigin(t, sourceBytes, nil)
		capture := &fakeFFmpeg{decide: func(ffmpegCall) result { return picked }}
		request := paths(t)
		request.Locator = source.URL + "/video.mp4"

		_, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
		wantFailure(t, err, protocol.FailureSourceCorrupt, false)
		if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, false, false, true, true, true}) {
			t.Fatalf("%s: ffmpeg read locally: %v", name, got)
		}
	}
}

func TestProcessPreviewDownloadsWhenFFmpegFindsNoFrameThroughTheProxy(t *testing.T) {
	source := newOrigin(t, sourceBytes, nil)
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"
	capture := &fakeFFmpeg{decide: func(call ffmpegCall) result {
		if call.input == request.InputPath {
			return writesFrame
		}

		return fails
	}}

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 {
		t.Fatalf("got %v", err)
	}
	if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, false, false, true}) {
		t.Fatalf("ffmpeg read locally: %v", got)
	}
}

func TestProcessPreviewDownloadsWhenFFmpegGivesUpOnAReadTheOriginHasNotAnswered(t *testing.T) {
	source := newOrigin(t, sourceBytes, func(byteRange string, index int) answer {
		return answer{hang: index == 1 && byteRange != ""}
	})
	capture := &fakeFFmpeg{readTimeout: 150 * time.Millisecond}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	if err != nil || preview.Width != 3 {
		t.Fatalf("got %v", err)
	}
	if got := capture.inputs(request.InputPath); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("ffmpeg read locally: %v", got)
	}
}

func TestProcessPreviewReportsAnOriginFailureDuringCaptureAsRetryable(t *testing.T) {
	source := newOrigin(t, sourceBytes, func(_ string, index int) answer {
		if index == 0 {
			return honorRange
		}

		return answer{status: http.StatusServiceUnavailable}
	})
	capture := &fakeFFmpeg{}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	_, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
	wantFailure(t, err, protocol.FailureSourceMissing, true)
	if len(capture.calls) != 1 {
		t.Fatalf("ffmpeg ran %d times", len(capture.calls))
	}
}

func TestProcessPreviewRejectsASourceOverTheLimitBeforeRunningFFmpeg(t *testing.T) {
	source := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Range", "bytes 0-0/"+strconv.Itoa(MaxBytes+1))
		response.WriteHeader(http.StatusPartialContent)
		_, _ = response.Write([]byte{0})
	}))
	defer source.Close()
	capture := &fakeFFmpeg{}
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	_, err := ProcessPreview(context.Background(), request, Dependencies{
		Sources:              source.Client(),
		Run:                  capture.run,
		AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: source.URL}},
	})
	wantFailure(t, err, protocol.FailureSourceTooLarge, false)
	if len(capture.calls) != 0 {
		t.Fatal("ffmpeg ran on a source over the limit")
	}
}

func TestProcessPreviewRejectsARedirectOffTheAllowlistBeforeFetchingIt(t *testing.T) {
	for name, location := range map[string]string{
		"downgrades to HTTP":         "http://media.example/video.mp4",
		"leaves the Space allowlist": "https://evil.example/video.mp4",
	} {
		source := newOrigin(t, nil, nil)
		source.Config.Handler = http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
			source.mu.Lock()
			source.ranges = append(source.ranges, "")
			source.mu.Unlock()
			response.Header().Set("Location", location)
			response.WriteHeader(http.StatusFound)
		})
		capture := &fakeFFmpeg{}
		request := paths(t)
		request.Locator = source.URL + "/start"

		_, err := ProcessPreview(context.Background(), request, source.dependencies(capture.run))
		wantFailure(t, err, protocol.FailureSourceMissing, false)
		if len(source.seen()) != 1 || len(capture.calls) != 0 {
			t.Fatalf("%s: %d requests, %d captures", name, len(source.seen()), len(capture.calls))
		}
	}
}

func TestProcessPreviewStopsWithTheAttemptsReasonAndClosesTheProxy(t *testing.T) {
	source := newOrigin(t, sourceBytes, nil)
	ctx, abandon := context.WithCancelCause(context.Background())
	reason := errors.New("lease lost")
	url := ""
	request := paths(t)
	request.Locator = source.URL + "/video.mp4"

	_, err := ProcessPreview(ctx, request, source.dependencies(func(ctx context.Context, _ string, args []string, _ media.Options) (string, error) {
		url = args[slices.Index(args, "-i")+1]
		abandon(reason)

		return "", context.Cause(ctx)
	}))
	if err != reason {
		t.Fatalf("got %v, want the attempt's reason", err)
	}
	if !refused(url) {
		t.Fatal("the proxy outlived the abandoned attempt")
	}
}

// clip encodes a test pattern with the real ffmpeg, or skips when there is none.
func clip(t *testing.T, size string, seconds string) []byte {
	t.Helper()

	return encode(t, fmt.Sprintf("testsrc2=size=%s:rate=25:duration=%s", size, seconds), "-c:v", "mpeg4", "-q:v", "4")
}

// encode encodes what a lavfi graph draws with the real ffmpeg, or skips when there is none.
func encode(t *testing.T, graph string, encoder ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("SHUTTER_REQUIRE_MEDIA_TOOLS") != "" {
			t.Fatal("ffmpeg is required but not installed")
		}
		t.Skip("ffmpeg is not installed")
	}

	path := filepath.Join(t.TempDir(), "clip.mov")
	arguments := append([]string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", graph}, encoder...)
	arguments = append(arguments, "-movflags", "+faststart", "-y", path)
	output, err := exec.Command("ffmpeg", arguments...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func TestRealFFmpegCapturesAFrameThroughTheProxyReadingPartOfTheSource(t *testing.T) {
	encoded := clip(t, "2560x1440", "4")
	source := newOrigin(t, encoded, nil)
	request := paths(t)
	request.Locator = source.URL + "/clip.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	if err != nil {
		t.Fatal(err)
	}
	if preview.Width != 1920 || preview.Height != 1080 {
		t.Fatalf("got %dx%d, want the 2560x1440 frame fitted to 1920x1080", preview.Width, preview.Height)
	}
	if _, err := os.Stat(request.InputPath); !os.IsNotExist(err) {
		t.Fatal("the source was downloaded although the origin honors ranges")
	}
	if ranges := source.seen(); slices.Contains(ranges[1:], "") {
		t.Fatalf("the capture fetched the whole source: %q", ranges)
	}
}

func TestRealFFmpegCapturesFromADownloadWhenTheOriginIgnoresRange(t *testing.T) {
	encoded := clip(t, "320x240", "2")
	source := newOrigin(t, encoded, func(string, int) answer { return answer{whole: true} })
	request := paths(t)
	request.Locator = source.URL + "/clip.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	if err != nil || preview.Width != 320 || preview.Height != 240 {
		t.Fatalf("got %dx%d, %v", preview.Width, preview.Height, err)
	}
}

func TestRealFFmpegCapturesTheFirstFrameOfAClipShorterThanOneSecond(t *testing.T) {
	encoded := clip(t, "320x240", "0.4")
	source := newOrigin(t, encoded, nil)
	request := paths(t)
	request.Locator = source.URL + "/clip.mp4"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	if err != nil || preview.Width != 320 || preview.Height != 240 {
		t.Fatalf("got %dx%d, %v", preview.Width, preview.Height, err)
	}
}

// luma is the mean brightness of an image: 0 is black, 255 is white.
func luma(t *testing.T, image []byte) byte {
	t.Helper()
	command := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "webp_pipe", "-i", "pipe:0",
		"-vf", "scale=1:1:flags=area", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	command.Stdin = bytes.NewReader(image)
	pixel, err := command.Output()
	if err != nil || len(pixel) != 1 {
		t.Fatalf("read %d pixels, %v", len(pixel), err)
	}

	return pixel[0]
}

func TestRealFFmpegSkipsADarkIntro(t *testing.T) {
	const intro = "testsrc2=size=320x240:rate=25:duration=6,fade=in:start_time=3:duration=0.2"
	for name, encoder := range map[string][]string{
		"8-bit":  {"-c:v", "mpeg4", "-q:v", "4"},
		"10-bit": {"-c:v", "prores_ks", "-pix_fmt", "yuv422p10le"},
	} {
		source := newOrigin(t, encode(t, intro, encoder...), nil)
		request := paths(t)
		request.Locator = source.URL + "/clip.mov"

		preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := luma(t, preview.Bytes); got < 60 {
			t.Fatalf("%s: captured a dark frame, luma %d", name, got)
		}
	}
}

func TestRealFFmpegStillCapturesAVideoThatIsDarkThroughout(t *testing.T) {
	encoded := encode(t, "color=black:size=320x240:rate=25:duration=3", "-c:v", "mpeg4")
	source := newOrigin(t, encoded, nil)
	request := paths(t)
	request.Locator = source.URL + "/clip.mov"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	if err != nil || preview.Width != 320 || preview.Height != 240 {
		t.Fatalf("got %dx%d, %v", preview.Width, preview.Height, err)
	}
	if got := luma(t, preview.Bytes); got > 20 {
		t.Fatalf("captured luma %d from a black video", got)
	}
}

func TestRealFFmpegKeepsTheTransparencyOfAVideo(t *testing.T) {
	encoded := encode(t, "testsrc2=size=320x240:rate=25:duration=3,format=argb,colorchannelmixer=aa=0.5",
		"-c:v", "qtrle", "-pix_fmt", "argb")
	source := newOrigin(t, encoded, nil)
	request := paths(t)
	request.Locator = source.URL + "/clip.mov"

	preview, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(preview.Bytes, []byte("ALPH")) {
		t.Fatal("the preview has no alpha channel")
	}
}

func TestRealFFmpegReportsBytesThatAreNotAVideoAsCorrupt(t *testing.T) {
	clip(t, "16x16", "0.1")
	source := newOrigin(t, sourceBytes, nil)
	request := paths(t)
	request.Locator = source.URL + "/clip.mp4"

	_, err := ProcessPreview(context.Background(), request, source.dependencies(media.Run))
	wantFailure(t, err, protocol.FailureSourceCorrupt, false)
}

func TestProcessorClaimsVideoJobs(t *testing.T) {
	if (Processor{}).Kind() != protocol.KindVideo {
		t.Fatal("the video Processor claims another kind")
	}
}
