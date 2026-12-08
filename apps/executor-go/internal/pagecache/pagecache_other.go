//go:build !linux

// Package pagecache gives back the page cache an Executor's media tools leave
// behind. Only Linux, where the Executors are deployed, has anything to release.
package pagecache

// Release does nothing on this platform.
func Release([]string) int { return 0 }
