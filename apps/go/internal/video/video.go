// Package video renders the Master Preview of a video: one frame, as WebP.
package video

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"shutter/internal/executor"
	"shutter/internal/media"
	"shutter/internal/protocol"
	"shutter/internal/source"
)

// MaxBytes is the largest video source an attempt reads.
const MaxBytes = 512 * 1024 * 1024

// AttemptTimeout bounds one ffmpeg run.
const AttemptTimeout = 10 * time.Minute

// Formats are the containers ffmpeg may demux; playlists, concat lists, and
// image sequences are not among them.
const Formats = "mov,matroska,avi,mpegts,flv,ogg,asf,mpeg"

// decoderOptions are the decoder limits. Four threads keep a 4K decode near
// 270 MB, where automatic threading takes 2-3 times the memory for no speed on
// four vCPUs; the pixel cap (8K) rejects anything larger before a frame buffer
// is allocated.
var decoderOptions = []string{"-threads", "4", "-max_pixels", "33177600"}

var fileInputOptions = []string{"-protocol_whitelist", "file"}

// proxyInputOptions let ffmpeg speak only plain HTTP to the loopback proxy. Its
// read timeout is 30 s beyond the longest the proxy can keep it waiting on the
// origin, so a slow origin is reported by the proxy, as a retryable timeout,
// before ffmpeg gives up on it. `-rw_timeout` is in microseconds.
func proxyInputOptions() []string {
	readTimeout := source.ProxyMaxSilence() + 30*time.Second

	return []string{
		"-protocol_whitelist", "http,tcp",
		"-multiple_requests", "1",
		"-rw_timeout", strconv.FormatInt(readTimeout.Microseconds(), 10),
	}
}

// brightFilter drops near-black frames, then keeps the most representative of
// the next 24. YAVG is the mean luma of an 8-bit frame, where black is 16.
// Frames are scaled first, because `thumbnail` holds all 24 in memory. The
// leading `format` only admits opaque YUV: `signalstats` would flatten
// transparency, so with automatic conversion off anything else fails here and
// gets the plain one-second frame.
const brightFilter = "format=yuv420p|yuvj420p|yuv422p|yuvj422p|yuv444p|yuvj444p" +
	"|yuv420p10|yuv422p10|yuv444p10|yuv420p12|yuv422p12|yuv444p12," +
	media.ScaleFilter + ",format=yuv420p,signalstats," +
	"metadata=mode=select:key=lavfi.signalstats.YAVG:value=32:function=greater," +
	"thumbnail=24"

// pick is one way to choose the frame.
type pick struct {
	inputOptions []string
	filter       string
}

// picks are tried in order until one yields a frame: a bright, representative
// one from the ten seconds after the first, then the one-second frame for a
// video that is dark throughout, then the first decodable frame for a clip too
// short to have either.
var picks = []pick{
	{inputOptions: []string{"-noauto_conversion_filters", "-ss", "1", "-t", "10"}, filter: brightFilter},
	{inputOptions: []string{"-ss", "1"}, filter: media.ScaleFilter},
	{filter: media.ScaleFilter},
}

// Request names one video and where its preview work happens.
type Request struct {
	Locator string
	// InputPath is where the source is written when it has to be downloaded whole.
	InputPath  string
	OutputPath string
}

// Dependencies are what the processor reaches the outside world through.
type Dependencies struct {
	Sources              *http.Client
	Run                  media.Runner
	AllowedSourceOrigins []protocol.SourceOriginRule
}

// capture is one ffmpeg run: what it opens, under which protocol whitelist, and
// where it writes.
type capture struct {
	// location is the proxy URL or the downloaded file.
	location     string
	inputOptions []string
	outputPath   string
	run          media.Runner
}

// ProcessPreview captures the Master Preview frame. ffmpeg reads the source
// through a loopback Range proxy, so it fetches only the bytes it decodes. When
// the origin does not honor ranges, stops honoring them, or yields no frame
// through the proxy, the source is downloaded to InputPath and read locally:
// only a complete local copy can show a video is corrupt.
func ProcessPreview(ctx context.Context, request Request, dependencies Dependencies) (executor.Preview, error) {
	download := source.Download{
		Request: source.Request{
			Locator:         request.Locator,
			AllowedOrigins:  dependencies.AllowedSourceOrigins,
			Client:          dependencies.Sources,
			MaxBytes:        MaxBytes,
			TooLargeMessage: "video exceeds limit",
		},
		Destination: request.InputPath,
	}

	opened, err := source.OpenRangeSource(ctx, download)
	if err != nil {
		return executor.Preview{}, err
	}

	if opened.Proxy != nil {
		bytes, err := captureThroughProxy(ctx, opened.Proxy, request.OutputPath, dependencies.Run)
		if err != nil {
			return executor.Preview{}, err
		}
		if bytes != nil {
			return preview(bytes)
		}
		if err := source.DownloadSource(ctx, download); err != nil {
			return executor.Preview{}, err
		}
	}

	local := capture{
		location:     request.InputPath,
		inputOptions: fileInputOptions,
		outputPath:   request.OutputPath,
		run:          dependencies.Run,
	}
	for _, pick := range picks {
		bytes, err := local.frame(ctx, pick)
		if err != nil {
			return executor.Preview{}, err
		}
		if bytes != nil {
			return preview(bytes)
		}
	}

	return executor.Preview{}, protocol.Terminal(protocol.FailureSourceCorrupt, "video has no decodable frame")
}

// captureThroughProxy captures through the proxy, trusting ffmpeg's result only
// when the proxy saw no problem. It returns no bytes when a download should
// replace the proxy: no frame without a problem still falls back, since what
// ffmpeg read through the proxy is not enough to call the video corrupt.
func captureThroughProxy(ctx context.Context, proxy *source.Proxy, outputPath string, run media.Runner) ([]byte, error) {
	defer proxy.Close()
	streamed := capture{
		location:     proxy.URL,
		inputOptions: proxyInputOptions(),
		outputPath:   outputPath,
		run:          run,
	}
	for _, pick := range picks {
		bytes, err := streamed.frame(ctx, pick)
		if err != nil {
			return nil, err
		}

		proxy.Idle()
		if outcome := proxy.Outcome(); outcome != nil {
			if outcome.Failure != nil {
				return nil, outcome.Failure
			}

			return nil, nil
		}
		if bytes != nil {
			return bytes, nil
		}
	}

	return nil, nil
}

// frame runs one ffmpeg capture and returns the WebP, or nothing when ffmpeg
// failed or wrote an empty file (a seek past the end of a short clip, or no
// bright frame, exits 0 with one). Aborts and spawn errors are returned.
func (input capture) frame(ctx context.Context, pick pick) ([]byte, error) {
	arguments := []string{"-hide_banner", "-loglevel", "error"}
	arguments = append(arguments, pick.inputOptions...)
	arguments = append(arguments, decoderOptions...)
	arguments = append(arguments, "-format_whitelist", Formats)
	arguments = append(arguments, input.inputOptions...)
	arguments = append(arguments, "-i", input.location, "-frames:v", "1", "-vf", pick.filter)
	arguments = append(arguments, media.EncoderOptions...)
	arguments = append(arguments, "-y", input.outputPath)

	if _, err := input.run(ctx, "ffmpeg", arguments, media.Options{Timeout: AttemptTimeout}); err != nil {
		var failed *media.CommandFailure
		if errors.As(err, &failed) {
			return nil, nil
		}

		return nil, err
	}

	bytes, err := os.ReadFile(input.outputPath)
	if err != nil {
		return nil, err
	}
	if len(bytes) == 0 {
		return nil, nil
	}

	return bytes, nil
}

func preview(bytes []byte) (executor.Preview, error) {
	size, err := media.ReadWebPDimensions(bytes)
	if err != nil {
		return executor.Preview{}, err
	}

	return executor.Preview{Bytes: bytes, Width: size.Width, Height: size.Height}, nil
}

// Processor is the video Executor's Processor.
type Processor struct {
	Run media.Runner
}

// Kind is the kind of job this Processor claims.
func (Processor) Kind() protocol.PreviewKind { return protocol.KindVideo }

// Process renders one claimed video.
func (processor Processor) Process(ctx context.Context, input executor.ProcessInput) (executor.Preview, error) {
	return ProcessPreview(ctx, Request{
		Locator:    input.Locator,
		InputPath:  filepath.Join(input.Directory, "source"),
		OutputPath: filepath.Join(input.Directory, "preview.webp"),
	}, Dependencies{
		Sources:              input.Sources,
		Run:                  processor.Run,
		AllowedSourceOrigins: input.AllowedSourceOrigins,
	})
}

// Failure classifies whatever Process returned.
func (Processor) Failure(cause error) executor.Failure { return executor.Classify(cause) }
