// Command executor-video is the Shutter video Executor.
package main

import (
	"os"

	"shutter/internal/executor"
	"shutter/internal/media"
	"shutter/internal/video"
)

func main() {
	os.Exit(executor.Main(video.Processor{Run: media.Run}))
}
