package media

import (
	"encoding/binary"

	"shutter/executor/internal/protocol"
)

// Dimensions is an image's pixel size.
type Dimensions struct {
	Width  int
	Height int
}

func uint24(bytes []byte) int {
	return int(bytes[0]) | int(bytes[1])<<8 | int(bytes[2])<<16
}

// ReadWebPDimensions reads a WebP's canvas size from its RIFF header (the simple
// lossy "VP8 ", lossless "VP8L", and extended "VP8X" layouts) instead of
// spawning ffprobe.
func ReadWebPDimensions(bytes []byte) (Dimensions, error) {
	if len(bytes) >= 30 && string(bytes[0:4]) == "RIFF" && string(bytes[8:12]) == "WEBP" {
		switch string(bytes[12:16]) {
		case "VP8 ":
			// Frame tag (3 bytes), then the 9d 01 2a start code, then 14-bit width and height.
			if bytes[23] == 0x9d && bytes[24] == 0x01 && bytes[25] == 0x2a {
				return Dimensions{
					Width:  int(binary.LittleEndian.Uint16(bytes[26:]) & 0x3fff),
					Height: int(binary.LittleEndian.Uint16(bytes[28:]) & 0x3fff),
				}, nil
			}
		case "VP8L":
			// Signature 0x2f, then width-1 and height-1 as consecutive 14-bit fields.
			if bytes[20] == 0x2f {
				bits := binary.LittleEndian.Uint32(bytes[21:])

				return Dimensions{Width: int(bits&0x3fff) + 1, Height: int(bits>>14&0x3fff) + 1}, nil
			}
		case "VP8X":
			return Dimensions{Width: uint24(bytes[24:]) + 1, Height: uint24(bytes[27:]) + 1}, nil
		}
	}

	return Dimensions{}, protocol.Terminal(protocol.FailureSourceCorrupt, "preview is not a WebP image")
}

// ScaleFilter is the ffmpeg filter that fits a Master Preview in a square box:
// the longest edge is at most MasterPreviewMaxDimension, the aspect ratio is
// kept, and a smaller frame is never enlarged.
const ScaleFilter = "scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease"

// EncoderOptions are the ffmpeg output options for every Master Preview:
// quality-90 WebP at libwebp's compression level 4.
var EncoderOptions = []string{"-c:v", "libwebp", "-quality", "90", "-compression_level", "4"}
