package pdf

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shutter/executor/internal/media"
	"shutter/executor/internal/protocol"
)

func pdfinfoReport(encrypted string, size string, rot string, mediaBox string) string {
	return strings.Join([]string{
		"Producer:        shutter fixture",
		"Custom Metadata: no",
		"Metadata Stream: no",
		"Tagged:          no",
		"UserProperties:  no",
		"Suspects:        no",
		"Form:            none",
		"JavaScript:      no",
		"Pages:           1",
		"Encrypted:       " + encrypted,
		"Page    1 size:  " + size,
		"Page    1 rot:   " + rot,
		"Page    1 MediaBox:  " + mediaBox,
		"File size:       529 bytes",
		"Optimized:       no",
		"PDF version:     1.7",
		"",
	}, "\n")
}

const a4Box = "    0.00     0.00   595.28   841.89"

// Real poppler 25.03 results for fixtures built with qpdf 12.2 from one A4 page:
// `--encrypt --owner-password=owner [--user-password=user] --bits=256` (AES-256)
// and `--bits=128 --use-aes=n` (RC4).
var (
	plain       = pdfinfoReport("no", "595.28 x 841.89 pts (A4)", "0", a4Box)
	ownerAES256 = pdfinfoReport("yes (print:yes copy:yes change:yes addNotes:yes algorithm:AES-256)", "595.28 x 841.89 pts (A4)", "0", a4Box)
	ownerRC4    = pdfinfoReport("yes (print:yes copy:yes change:yes addNotes:yes algorithm:RC4)", "595.28 x 841.89 pts (A4)", "0", a4Box)
	rotated     = pdfinfoReport("no", "300 x 300 pts", "90", "    0.00     0.00   600.00   300.00")
	a0          = pdfinfoReport("no", "2383.94 x 3370.39 pts (A0)", "0", "    0.00     0.00  2383.94  3370.39")
	hugePage    = pdfinfoReport("no", "14400 x 14400 pts", "0", "    0.00     0.00 14400.00 14400.00")

	userPassword = &media.CommandFailure{Command: "pdfinfo", ExitCode: 1, StderrTail: "Command Line Error: Incorrect password\n"}
	truncated    = &media.CommandFailure{
		Command:    "pdfinfo",
		ExitCode:   1,
		StderrTail: "Syntax Error: End of file inside dictionary\nSyntax Error: Couldn't find trailer dictionary\nSyntax Error: Couldn't read xref table\n",
	}
	noPages = &media.CommandFailure{
		Command:    "pdfinfo",
		ExitCode:   99,
		StderrTail: "Syntax Error: Invalid page count 0\nCommand Line Error: Wrong page range given: the first page (1) can not be after the last page (0).\n",
	}
)

// webpHeader is the header libwebp writes for a lossy frame of this size; the processor reads nothing else.
func webpHeader(width int, height int) []byte {
	header := make([]byte, 30)
	copy(header, "RIFF")
	binary.LittleEndian.PutUint32(header[4:], 22)
	copy(header[8:], "WEBPVP8 ")
	binary.LittleEndian.PutUint32(header[16:], 10)
	copy(header[23:], []byte{0x9d, 0x01, 0x2a})
	binary.LittleEndian.PutUint16(header[26:], uint16(width))
	binary.LittleEndian.PutUint16(header[28:], uint16(height))

	return header
}

type size struct{ width, height int }

type ran struct {
	name      string
	args      []string
	stdinFrom *media.Command
}

// tools is a fake poppler and ffmpeg: pdfinfo answers with info or failure; the
// render pipe writes a frame of the rendered size, or fails when there is none.
type tools struct {
	info     string
	failure  *media.CommandFailure
	rendered *size
	commands []ran
}

func (fake *tools) run(_ context.Context, name string, args []string, options media.Options) (string, error) {
	fake.commands = append(fake.commands, ran{name, args, options.StdinFrom})
	if name == "pdfinfo" {
		if fake.failure != nil {
			return "", fake.failure
		}

		return fake.info, nil
	}
	if fake.rendered == nil {
		return "", &media.CommandFailure{Command: "pdftoppm", ExitCode: 1}
	}

	return "", os.WriteFile(args[len(args)-1], webpHeader(fake.rendered.width, fake.rendered.height), 0o600)
}

func (fake *tools) names() []string {
	var names []string
	for _, command := range fake.commands {
		names = append(names, command.name)
	}

	return names
}

// origin serves content as the PDF and returns the request and dependencies that read it.
func origin(t *testing.T, content []byte, run media.Runner) (Request, Dependencies) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write(content)
	}))
	t.Cleanup(server.Close)
	directory := t.TempDir()

	return Request{
		Locator:    server.URL + "/file.pdf",
		InputPath:  filepath.Join(directory, "source.pdf"),
		OutputPath: filepath.Join(directory, "preview.webp"),
	}, Dependencies{
		Sources:              server.Client(),
		Run:                  run,
		AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: server.URL}},
	}
}

func wantFailure(t *testing.T, err error, code protocol.FailureCode) {
	t.Helper()
	var failure *protocol.ProcessingFailure
	if !errors.As(err, &failure) || failure.Code != code || failure.Retryable {
		t.Fatalf("got %v, want terminal %s", err, code)
	}
}

func TestPlanPageRender(t *testing.T) {
	for name, vector := range map[string]struct {
		page media.PDFFirstPage
		want PageRender
	}{
		"A4 at 150 DPI":                    {media.PDFFirstPage{Width: 595.28, Height: 841.89}, PageRender{1754, 1241, 1754}},
		"US Letter at 150 DPI":             {media.PDFFirstPage{Width: 612, Height: 792}, PageRender{1650, 1275, 1650}},
		"A0 inside the box":                {media.PDFFirstPage{Width: 2383.94, Height: 3370.39}, PageRender{1920, 1359, 1920}},
		"a 200-inch page inside the box":   {media.PDFFirstPage{Width: 14400, Height: 14400}, PageRender{1920, 1920, 1920}},
		"a landscape sheet inside the box": {media.PDFFirstPage{Width: 3370.39, Height: 2383.94}, PageRender{1920, 1920, 1359}},
		"a page turned a quarter":          {media.PDFFirstPage{Width: 600, Height: 300, Rotation: 90}, PageRender{1250, 625, 1250}},
		"a sliver":                         {media.PDFFirstPage{Width: 14400, Height: 3}, PageRender{1920, 1920, 1}},
	} {
		vector.page.Pages = 1
		if got := PlanPageRender(vector.page); got != vector.want {
			t.Errorf("%s: got %+v, want %+v", name, got, vector.want)
		}
	}
}

func TestProcessPreviewRendersPageOneThroughAPPMPipeWithoutPNGOrFFprobe(t *testing.T) {
	fake := &tools{info: plain, rendered: &size{1241, 1754}}
	request, dependencies := origin(t, []byte("%PDF"), fake.run)

	preview, err := ProcessPreview(context.Background(), request, dependencies)
	if err != nil || preview.Width != 1241 || preview.Height != 1754 {
		t.Fatalf("got %dx%d, %v", preview.Width, preview.Height, err)
	}
	if downloaded, _ := os.ReadFile(request.InputPath); string(downloaded) != "%PDF" {
		t.Fatalf("downloaded %q", downloaded)
	}

	want := []ran{
		{name: "pdfinfo", args: []string{"-f", "1", "-l", "1", "-box", request.InputPath}},
		{
			name: "ffmpeg",
			args: []string{
				"-hide_banner", "-loglevel", "error",
				"-protocol_whitelist", "pipe",
				"-f", "ppm_pipe", "-i", "pipe:0",
				"-vf", "scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease",
				"-c:v", "libwebp", "-quality", "90", "-compression_level", "4",
				"-y", request.OutputPath,
			},
			stdinFrom: &media.Command{
				Name: "pdftoppm",
				Args: []string{"-f", "1", "-l", "1", "-singlefile", "-scale-to", "1754", request.InputPath},
			},
		},
	}
	if fmt.Sprintf("%+v", describe(fake.commands)) != fmt.Sprintf("%+v", describe(want)) {
		t.Fatalf("ran\n%+v\nwant\n%+v", describe(fake.commands), describe(want))
	}
}

func describe(commands []ran) []string {
	var out []string
	for _, command := range commands {
		line := fmt.Sprintf("%s %q", command.name, command.args)
		if command.stdinFrom != nil {
			line += fmt.Sprintf(" < %s %q", command.stdinFrom.Name, command.stdinFrom.Args)
		}
		out = append(out, line)
	}

	return out
}

func TestProcessPreviewFitsLargeAndRotatedPagesWithinTheBox(t *testing.T) {
	for name, vector := range map[string]struct {
		info     string
		longEdge string
		rendered size
	}{
		"an A0 sheet":     {a0, "1920", size{1359, 1920}},
		"a 200-inch page": {hugePage, "1920", size{1920, 1920}},
		"a rotated page":  {rotated, "1250", size{625, 1250}},
	} {
		fake := &tools{info: vector.info, rendered: &vector.rendered}
		request, dependencies := origin(t, []byte("%PDF"), fake.run)
		preview, err := ProcessPreview(context.Background(), request, dependencies)
		if err != nil || preview.Width != vector.rendered.width || preview.Height != vector.rendered.height {
			t.Fatalf("%s: got %dx%d, %v", name, preview.Width, preview.Height, err)
		}
		if !slices.Contains(fake.commands[1].stdinFrom.Args, vector.longEdge) {
			t.Fatalf("%s: pdftoppm ran with %q", name, fake.commands[1].stdinFrom.Args)
		}
	}
}

func TestProcessPreviewRendersAPDFThatHasOnlyAnOwnerPassword(t *testing.T) {
	for cipher, info := range map[string]string{"AES-256": ownerAES256, "RC4": ownerRC4} {
		fake := &tools{info: info, rendered: &size{1241, 1754}}
		request, dependencies := origin(t, []byte("%PDF"), fake.run)
		if preview, err := ProcessPreview(context.Background(), request, dependencies); err != nil || preview.Width != 1241 {
			t.Fatalf("%s: %v", cipher, err)
		}
	}
}

func TestProcessPreviewReturnsTheStableFailureForAPDFThatNeedsAUserPassword(t *testing.T) {
	// poppler reports AES-256 and RC4 user passwords identically.
	fake := &tools{failure: userPassword, rendered: &size{1241, 1754}}
	request, dependencies := origin(t, []byte("%PDF"), fake.run)
	_, err := ProcessPreview(context.Background(), request, dependencies)
	wantFailure(t, err, protocol.FailurePDFPasswordProtected)
	if !slices.Equal(fake.names(), []string{"pdfinfo"}) {
		t.Fatalf("ran %v", fake.names())
	}
}

func TestProcessPreviewFailsUnreadableDocumentsAsCorrupt(t *testing.T) {
	for name, fake := range map[string]*tools{
		"a truncated file":                     {failure: truncated},
		"a document with no pages":             {failure: noPages},
		"metadata without page one":            {info: "Pages:           1\nEncrypted:       no\n"},
		"a password message from another exit": {failure: &media.CommandFailure{Command: "pdfinfo", ExitCode: 99, StderrTail: "Command Line Error: Incorrect password\n"}},
	} {
		fake.rendered = &size{1241, 1754}
		request, dependencies := origin(t, []byte("%PDF"), fake.run)
		_, err := ProcessPreview(context.Background(), request, dependencies)
		wantFailure(t, err, protocol.FailureSourceCorrupt)
		if !slices.Equal(fake.names(), []string{"pdfinfo"}) {
			t.Fatalf("%s: ran %v", name, fake.names())
		}
	}
}

func TestProcessPreviewFailsAsCorruptWhenTheRenderPipeFails(t *testing.T) {
	fake := &tools{info: plain}
	request, dependencies := origin(t, []byte("%PDF"), fake.run)
	_, err := ProcessPreview(context.Background(), request, dependencies)
	wantFailure(t, err, protocol.FailureSourceCorrupt)
}

func TestProcessPreviewRefusesARenderThatCameBackAtTheWrongSize(t *testing.T) {
	// poppler answers a page it cannot rasterize with a 1x1 placeholder.
	fake := &tools{info: hugePage, rendered: &size{1, 1}}
	request, dependencies := origin(t, []byte("%PDF"), fake.run)
	_, err := ProcessPreview(context.Background(), request, dependencies)
	wantFailure(t, err, protocol.FailureSourceCorrupt)
}

func TestProcessPreviewStopsWithTheAttemptsReason(t *testing.T) {
	ctx, abandon := context.WithCancelCause(context.Background())
	reason := errors.New("deadline")
	request, dependencies := origin(t, []byte("%PDF"), func(ctx context.Context, name string, _ []string, _ media.Options) (string, error) {
		if name == "pdfinfo" {
			return plain, nil
		}
		abandon(reason)

		return "", context.Cause(ctx)
	})

	if _, err := ProcessPreview(ctx, request, dependencies); err != reason {
		t.Fatalf("got %v, want the attempt's reason", err)
	}
}

// document builds a one-page PDF with a valid cross-reference table.
func document(mediaBox string, rotate int) []byte {
	content := "0.2 0.4 0.8 rg 20 20 200 200 re f"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [%s] /Rotate %d /Contents 4 0 R >>", mediaBox, rotate),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n")
	offsets := make([]int, len(objects))
	for index, object := range objects {
		offsets[index] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}

	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)

	return out.Bytes()
}

func requireTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"pdfinfo", "pdftoppm", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("SHUTTER_REQUIRE_MEDIA_TOOLS") != "" {
				t.Fatalf("%s is required but not installed", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
}

func TestRealPopplerAndFFmpegRenderPageOneAtThePlannedSize(t *testing.T) {
	requireTools(t)
	for name, vector := range map[string]struct {
		mediaBox string
		rotate   int
		want     size
	}{
		"A4":                      {"0 0 595.28 841.89", 0, size{1241, 1754}},
		"US Letter":               {"0 0 612 792", 0, size{1275, 1650}},
		"an A0 sheet":             {"0 0 2383.94 3370.39", 0, size{1359, 1920}},
		"a page turned a quarter": {"0 0 600 300", 90, size{625, 1250}},
		"a 200-inch page":         {"0 0 14400 14400", 0, size{1920, 1920}},
	} {
		request, dependencies := origin(t, document(vector.mediaBox, vector.rotate), media.Run)
		preview, err := ProcessPreview(context.Background(), request, dependencies)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if abs(preview.Width-vector.want.width) > 1 || abs(preview.Height-vector.want.height) > 1 {
			t.Errorf("%s: got %dx%d, want %dx%d", name, preview.Width, preview.Height, vector.want.width, vector.want.height)
		}
	}
}

func TestRealPopplerReportsBytesThatAreNotAPDFAsCorrupt(t *testing.T) {
	requireTools(t)
	whole := document("0 0 612 792", 0)
	for name, content := range map[string][]byte{
		"not a PDF":   []byte("this is not a PDF"),
		"a truncated": whole[:len(whole)/3],
	} {
		request, dependencies := origin(t, content, media.Run)
		_, err := ProcessPreview(context.Background(), request, dependencies)
		var failure *protocol.ProcessingFailure
		if !errors.As(err, &failure) || failure.Code != protocol.FailureSourceCorrupt {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestProcessorClaimsPDFJobs(t *testing.T) {
	if (Processor{}).Kind() != protocol.KindPDF {
		t.Fatal("the PDF Processor claims another kind")
	}
}
