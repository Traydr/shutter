//go:build linux

// Package pagecache gives back the page cache an Executor's media tools leave
// behind. ffmpeg and poppler load a few hundred shared libraries; once they
// exit, those pages stay charged to the container, which is billed for them for
// as long as it stays up. Advising the kernel that the files are no longer
// needed releases the pages no running process still maps.
package pagecache

import (
	"io/fs"
	"path/filepath"
	"syscall"
)

const fadviseDontNeed = 4

// Release advises the kernel to drop the cached pages of every regular file
// under roots and returns how many files it advised. It never fails: a file it
// cannot open is skipped, since releasing memory is only ever an optimization.
func Release(roots []string) int {
	advised := 0
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return nil
			}

			descriptor, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return nil
			}

			_, _, errno := syscall.Syscall6(syscall.SYS_FADVISE64, uintptr(descriptor), 0, 0, fadviseDontNeed, 0, 0)
			_ = syscall.Close(descriptor)
			if errno == 0 {
				advised++
			}

			return nil
		})
	}

	return advised
}
