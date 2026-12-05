package files

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveAllReadOnlyDirWithSymlink(t *testing.T) {
	d := filepath.Join(t.TempDir(), "d")
	os.MkdirAll(filepath.Join(d, "x"), 0755)
	os.WriteFile(filepath.Join(d, "x", "f"), nil, 0644)
	os.Symlink("x", filepath.Join(d, "link"))
	os.Chmod(filepath.Join(d, "x"), 0555)
	os.Chmod(d, 0555)

	if err := removeAll(d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(d); !os.IsNotExist(err) {
		t.Fatalf("%s still exists: %v", d, err)
	}
}
