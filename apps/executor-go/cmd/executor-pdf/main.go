// Command executor-pdf is the Shutter pdf Executor.
package main

import (
	"os"

	"shutter/executor/internal/executor"
	"shutter/executor/internal/media"
	"shutter/executor/internal/pdf"
)

func main() {
	os.Exit(executor.Main(pdf.Processor{Run: media.Run}))
}
