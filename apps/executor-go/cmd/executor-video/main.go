// Command executor-video is the Shutter video Executor.
package main

import (
	"os"

	"shutter/executor/internal/executor"
	"shutter/executor/internal/media"
	"shutter/executor/internal/video"
)

func main() {
	os.Exit(executor.Main(video.Processor{Run: media.Run}))
}
