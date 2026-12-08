package control

import (
	"bytes"
	"net/http"
	"testing"
)

func TestFaviconsAreServedWithoutCredentials(t *testing.T) {
	server := startServer(t, newTestRouter(&recordingLogger{}))

	vector := exchange(t, server, bare("GET", "/favicon.svg"))
	if vector.status != http.StatusOK || vector.header.Get("Content-Type") != "image/svg+xml" || vector.body != string(faviconSVG) {
		t.Errorf("SVG: status %d, type %q, %d bytes", vector.status, vector.header.Get("Content-Type"), len(vector.body))
	}
	if !bytes.Contains(faviconSVG, []byte("<svg")) {
		t.Error("the embedded SVG is not an SVG document")
	}

	fallback := exchange(t, server, bare("GET", "/favicon.ico"))
	if fallback.status != http.StatusOK || fallback.header.Get("Content-Type") != "image/x-icon" || fallback.body != string(faviconICO) {
		t.Errorf("ICO: status %d, type %q, %d bytes", fallback.status, fallback.header.Get("Content-Type"), len(fallback.body))
	}
	// An ICO directory with three images, as the canonical file holds.
	if !bytes.Equal(faviconICO[:6], []byte{0, 0, 1, 0, 3, 0}) {
		t.Errorf("the embedded ICO starts with % x", faviconICO[:6])
	}

	head := exchange(t, server, bare("HEAD", "/favicon.svg"))
	if head.status != http.StatusOK || head.body != "" {
		t.Errorf("HEAD: status %d, body %q", head.status, head.body)
	}
}
