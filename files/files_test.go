package files

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func writeTestFile(t *testing.T, path string, mode os.FileMode, chmod bool) {
	t.Helper()
	meta := &MetaData{Size: 5, Mode: mode, Time: 1700000000}
	if err := WriteFile(path, meta, chmod, strings.NewReader("hello"), nil); err != nil {
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != mode {
		t.Errorf("mode %v, want %v", info.Mode(), mode)
	}
	if info.ModTime().Unix() != 1700000000 {
		t.Errorf("mtime %v not set", info.ModTime())
	}
}

func TestWriteFileModes(t *testing.T) {
	defer unix.Umask(unix.Umask(0))
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f")

	writeTestFile(t, p, os.ModeSetuid|0750, false)
	checkFile(t, p, os.ModeSetuid|0750)

	writeTestFile(t, p, os.ModeSetuid|0750, false)
	checkFile(t, p, os.ModeSetuid|0750)

	writeTestFile(t, p, 0750, true)
	checkFile(t, p, 0750)

	writeTestFile(t, p, 0600, false)
	checkFile(t, p, 0750)

	writeTestFile(t, p, 0600, true)
	checkFile(t, p, 0600)

	os.Chmod(p, 0400)
	writeTestFile(t, p, 0640, false)
	checkFile(t, p, 0640)
}

func TestWriteDir(t *testing.T) {
	defer unix.Umask(unix.Umask(0))
	dir := t.TempDir()
	d := filepath.Join(dir, "a", "b")
	if err := writeDir(d, 0700); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(d); info.Mode().Perm() != 0700 {
		t.Errorf("new dir mode %v", info.Mode())
	}
	if err := writeDir(d, 0750); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(d); info.Mode().Perm() != 0750 {
		t.Errorf("chmod dir mode %v", info.Mode())
	}
	l := filepath.Join(dir, "l")
	os.Symlink(d, l)
	if writeDir(l, 0755) == nil {
		t.Error("expected error for symlink in place of a directory")
	}
}

func TestMetaFromStatMatchesLstat(t *testing.T) {
	defer unix.Umask(unix.Umask(0))
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("abc"), 0644)
	os.Chmod(filepath.Join(dir, "f"), os.ModeSetgid|0755)
	os.Mkdir(filepath.Join(dir, "d"), 0700)
	os.Chmod(filepath.Join(dir, "d"), os.ModeSticky|0777)
	os.Symlink("f", filepath.Join(dir, "l"))
	unix.Mkfifo(filepath.Join(dir, "p"), 0644)

	for _, name := range []string{"f", "d", "l"} {
		path := filepath.Join(dir, name)
		info, _ := os.Lstat(path)
		m, err := lstatAt(unix.AT_FDCWD, path, path)
		if err != nil {
			t.Fatal(err)
		}
		if m.Mode != info.Mode() || !m.IsDir() && m.Size != info.Size() || m.Time != info.ModTime().Unix() {
			t.Errorf("%s: got %+v, want mode %v size %d", name, m, info.Mode(), info.Size())
		}
	}
	m, _ := lstatAt(unix.AT_FDCWD, filepath.Join(dir, "p"), filepath.Join(dir, "p"))
	if transferable(m.Mode) {
		t.Errorf("fifo reported as transferable: %v", m.Mode)
	}
}

func TestLoadIgnore(t *testing.T) {
	dir := t.TempDir()
	got, err := LoadIgnore(dir, []string{"cli"})
	if err != nil || !reflect.DeepEqual(got, []string{"cli"}) {
		t.Fatalf("without ignore file: %v, %v", got, err)
	}
	os.WriteFile(filepath.Join(dir, IgnoreFile), []byte("# build output\nbuild/\n\n  *.o  \n"), 0644)
	got, err = LoadIgnore(dir, []string{"cli"})
	if want := []string{"cli", "build/", "*.o"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v, want %v", got, err, want)
	}
	if got, err := LoadIgnore(filepath.Join(dir, IgnoreFile), nil); err != nil || got != nil {
		t.Fatalf("file root: %v, %v", got, err)
	}
}
