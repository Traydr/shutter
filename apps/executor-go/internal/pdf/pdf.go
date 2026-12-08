// Package pdf renders the Master Preview of a PDF: page one, as WebP.
package pdf

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"shutter/executor/internal/executor"
	"shutter/executor/internal/media"
	"shutter/executor/internal/protocol"
	"shutter/executor/internal/source"
)

// MaxBytes is the largest PDF source an attempt reads.
const MaxBytes = 128 * 1024 * 1024

// AttemptTimeout bounds the render.
const AttemptTimeout = 10 * time.Minute

// RenderDPI is the resolution page one renders at, unless that would exceed the Master Preview box.
const RenderDPI = 150

const pdfInfoTimeout = 30 * time.Second

// Request names one PDF and where its preview work happens.
type Request struct {
	Locator string
	// InputPath is where the source is downloaded.
	InputPath  string
	OutputPath string
}

// Dependencies are what the processor reaches the outside world through.
type Dependencies struct {
	Sources              *http.Client
	Run                  media.Runner
	AllowedSourceOrigins []protocol.SourceOriginRule
}

// PageRender is how page one is rendered: the long edge handed to pdftoppm and
// the pixel size that should come back.
type PageRender struct {
	LongEdge int
	Width    int
	Height   int
}

// PlanPageRender sizes page one's render from its MediaBox: RenderDPI, capped so
// the long edge is at most MasterPreviewMaxDimension. pdftoppm is given that
// long edge (`-scale-to`) rather than a resolution, so it derives the scale from
// the page box it actually renders and no page size can make it allocate a
// larger bitmap.
func PlanPageRender(page media.PDFFirstPage) PageRender {
	longest := math.Max(page.Width, page.Height)
	longEdge := int(math.Min(protocol.MasterPreviewMaxDimension, math.Ceil(longest*RenderDPI/72)))
	// pdftoppm lands the long side on longEdge and rounds the other side up.
	side := func(points float64) int {
		if points == longest {
			return longEdge
		}

		return int(math.Max(1, math.Ceil(points*float64(longEdge)/longest)))
	}

	width, height := side(page.Width), side(page.Height)
	if page.Rotation == 90 || page.Rotation == 270 {
		return PageRender{LongEdge: longEdge, Width: height, Height: width}
	}

	return PageRender{LongEdge: longEdge, Width: width, Height: height}
}

// ProcessPreview renders page one to the Master Preview. The source is
// downloaded to InputPath, pdfinfo reads the page box, pdftoppm renders it
// straight to the target size as PPM, and its stdout is piped into ffmpeg's WebP
// encoder; the pair must both exit 0.
func ProcessPreview(ctx context.Context, request Request, dependencies Dependencies) (executor.Preview, error) {
	err := source.DownloadSource(ctx, source.Download{
		Request: source.Request{
			Locator:         request.Locator,
			AllowedOrigins:  dependencies.AllowedSourceOrigins,
			Client:          dependencies.Sources,
			MaxBytes:        MaxBytes,
			TooLargeMessage: "PDF exceeds limit",
		},
		Destination: request.InputPath,
	})
	if err != nil {
		return executor.Preview{}, err
	}

	page, err := readFirstPage(ctx, request.InputPath, dependencies.Run)
	if err != nil {
		return executor.Preview{}, err
	}

	render := PlanPageRender(page)
	arguments := []string{
		"-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "pipe",
		"-f", "ppm_pipe", "-i", "pipe:0",
		"-vf", media.ScaleFilter,
	}
	arguments = append(arguments, media.EncoderOptions...)
	arguments = append(arguments, "-y", request.OutputPath)
	_, err = dependencies.Run(ctx, "ffmpeg", arguments, media.Options{
		Timeout: AttemptTimeout,
		StdinFrom: &media.Command{
			Name: "pdftoppm",
			Args: []string{"-f", "1", "-l", "1", "-singlefile", "-scale-to", strconv.Itoa(render.LongEdge), request.InputPath},
		},
	})
	if err != nil {
		var failed *media.CommandFailure
		if errors.As(err, &failed) {
			return executor.Preview{}, protocol.Terminal(protocol.FailureSourceCorrupt, "PDF page one could not be rendered")
		}

		return executor.Preview{}, err
	}

	bytes, err := os.ReadFile(request.OutputPath)
	if err != nil {
		return executor.Preview{}, err
	}

	size, err := media.ReadWebPDimensions(bytes)
	if err != nil {
		return executor.Preview{}, err
	}

	// poppler answers a page it cannot rasterize with a tiny placeholder rather than an error.
	if abs(size.Width-render.Width) > 1 || abs(size.Height-render.Height) > 1 {
		return executor.Preview{}, protocol.Terminal(protocol.FailureSourceCorrupt, "PDF page one rendered at the wrong size")
	}

	return executor.Preview{Bytes: bytes, Width: size.Width, Height: size.Height}, nil
}

func abs(value int) int {
	if value < 0 {
		return -value
	}

	return value
}

// userPasswordRequired matches poppler's report of a document that needs a user
// password to open, for any cipher.
var userPasswordRequired = regexp.MustCompile(`(?m)^Command Line Error: Incorrect password$`)

func readFirstPage(ctx context.Context, inputPath string, run media.Runner) (media.PDFFirstPage, error) {
	info, err := run(ctx, "pdfinfo", []string{"-f", "1", "-l", "1", "-box", inputPath}, media.Options{Timeout: pdfInfoTimeout})
	if err != nil {
		var failed *media.CommandFailure
		if !errors.As(err, &failed) {
			return media.PDFFirstPage{}, err
		}

		// An owner password alone only restricts permissions and opens normally; this is the user password.
		if failed.ExitCode == 1 && userPasswordRequired.MatchString(failed.StderrTail) {
			return media.PDFFirstPage{}, protocol.Terminal(protocol.FailurePDFPasswordProtected, "PDF requires a password to open")
		}

		return media.PDFFirstPage{}, protocol.Terminal(protocol.FailureSourceCorrupt, "PDF metadata is invalid")
	}

	page, usable := media.ParsePDFInfo(info)
	if !usable {
		return media.PDFFirstPage{}, protocol.Terminal(protocol.FailureSourceCorrupt, "PDF has no usable first page")
	}

	return page, nil
}

// Processor is the PDF Executor's Processor.
type Processor struct {
	Run media.Runner
}

// Kind is the kind of job this Processor claims.
func (Processor) Kind() protocol.PreviewKind { return protocol.KindPDF }

// Process renders one claimed PDF.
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
