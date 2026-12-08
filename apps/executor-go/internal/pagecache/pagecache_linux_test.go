//go:build linux

package pagecache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseAdvisesEveryRegularFileAndSkipsWhatItCannotOpen(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "lib", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lib/a.so", "lib/nested/b.so", "c.conf"} {
		if err := os.WriteFile(filepath.Join(root, name), make([]byte, 64*1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "c.conf"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	if advised := Release([]string{root, filepath.Join(root, "missing")}); advised != 3 {
		t.Fatalf("advised %d files, want the 3 regular ones", advised)
	}
}
