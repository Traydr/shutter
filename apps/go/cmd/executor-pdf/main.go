// Command executor-pdf is the Shutter pdf Executor.
package main

import (
	"os"

	"shutter/internal/executor"
	"shutter/internal/media"
	"shutter/internal/pdf"
)

func main() {
	os.Exit(executor.Main(pdf.Processor{Run: media.Run}))
}
