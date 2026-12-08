package media

import (
	"math"
	"regexp"
	"strconv"
)

// PDFFirstPage is the part of `pdfinfo -f 1 -l 1 -box` output the PDF Executor
// reads: page one's size in points and its rotation.
type PDFFirstPage struct {
	Pages    int
	Rotation int
	Width    float64
	Height   float64
}

var (
	pagesLine    = regexp.MustCompile(`(?m)^Pages:\s+(\S+)\s*$`)
	rotationLine = regexp.MustCompile(`(?m)^Page\s+1 rot:\s+(\S+)\s*$`)
	mediaBoxLine = regexp.MustCompile(`(?m)^Page\s+1 MediaBox:\s+(\S+)\s+(\S+)\s+(\S+)\s+(\S+)\s*$`)
)

// lastCaptures returns the captures of the last line matching pattern. pdfinfo
// prints the document's own strings (Title, Author, ...) before its counts and
// page boxes, so the last match is pdfinfo's, even when a string embeds a line
// that looks like one.
func lastCaptures(text string, pattern *regexp.Regexp) []string {
	matches := pattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}

	return matches[len(matches)-1][1:]
}

func finiteNumber(text string) (float64, bool) {
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}

	return number, true
}

// ParsePDFInfo reads page one's MediaBox and rotation from pdfinfo output; ok is
// false when they are absent or unusable.
func ParsePDFInfo(info string) (page PDFFirstPage, ok bool) {
	pages := lastCaptures(info, pagesLine)
	rotation := lastCaptures(info, rotationLine)
	box := lastCaptures(info, mediaBoxLine)
	if pages == nil || rotation == nil || box == nil {
		return PDFFirstPage{}, false
	}

	count, valid := finiteNumber(pages[0])
	if !valid || count != math.Trunc(count) || count <= 0 || count > 1<<53-1 {
		return PDFFirstPage{}, false
	}

	turn, valid := finiteNumber(rotation[0])
	if !valid || turn != 0 && turn != 90 && turn != 180 && turn != 270 {
		return PDFFirstPage{}, false
	}

	var corners [4]float64
	for index, text := range box {
		if corners[index], valid = finiteNumber(text); !valid {
			return PDFFirstPage{}, false
		}
	}

	page = PDFFirstPage{
		Pages:    int(count),
		Rotation: int(turn),
		Width:    math.Abs(corners[2] - corners[0]),
		Height:   math.Abs(corners[3] - corners[1]),
	}

	return page, page.Width > 0 && page.Height > 0
}
