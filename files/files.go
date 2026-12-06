package files

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const copyBufSize = 1 << 20

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyBufSize)
		return &b
	},
}

func getBuf() *[]byte  { return bufPool.Get().(*[]byte) }
func putBuf(p *[]byte) { bufPool.Put(p) }

type rawFile int

func openRaw(path string, flags int, perm uint32) (rawFile, error) {
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC, perm)
	if err != nil {
		return -1, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return rawFile(fd), nil
}

func (f rawFile) Read(p []byte) (int, error) {
	n, err := unix.Read(int(f), p)
	switch {
	case err != nil:
		return 0, err
	case n == 0 && len(p) > 0:
		return 0, io.EOF
	}
	return n, nil
}

func (f rawFile) Write(p []byte) (int, error) {
	n, err := unix.Write(int(f), p)
	return max(n, 0), err
}

func (f rawFile) Close() error { return unix.Close(int(f)) }

func OpenRead(path string) (rawFile, MetaData, error) {
	f, err := openRaw(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return f, MetaData{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f), &st); err != nil {
		f.Close()
		return f, MetaData{}, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return f, metaFromStat(&st), nil
}

type MkdirCache struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func (m *MkdirCache) Ensure(dir string) error {
	m.mu.Lock()
	if _, ok := m.seen[dir]; ok {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	err := os.Mkdir(dir, 0755)
	if errors.Is(err, fs.ErrNotExist) {
		err = os.MkdirAll(dir, 0755)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}

	m.mu.Lock()
	if m.seen == nil {
		m.seen = make(map[string]struct{})
	}
	m.seen[dir] = struct{}{}
	m.mu.Unlock()
	return nil
}

func StreamExact(dst io.Writer, src io.Reader, size int64) error {
	bufp := getBuf()
	defer putBuf(bufp)
	written, err := io.CopyBuffer(dst, io.LimitReader(src, size), *bufp)
	if err != nil {
		return err
	}
	if written < size {
		return fmt.Errorf("short read: %d/%d bytes: %w", written, size, io.ErrUnexpectedEOF)
	}
	return nil
}

func writeDir(path string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(path, mode); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return os.MkdirAll(path, mode)
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("not a directory: %s", path)
	case info.Mode()&^os.ModeType == mode:
		return nil
	}
	return os.Chmod(path, mode)
}

func WriteFile(path string, metadata *MetaData, chmod bool, content io.Reader, mkdir *MkdirCache, dryrun bool) error {
	if metadata.IsDir() {
		if dryrun {
			return nil
		}
		mode := metadata.Mode &^ os.ModeType
		if mode.Perm() == 0 {
			mode = 0755
		}
		return writeDir(path, mode)
	}
	if metadata.IsSymlink() {
		if dryrun {
			return nil
		}
		err := os.Symlink(metadata.Link, path)
		if !os.IsExist(err) {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Symlink(metadata.Link, path)
	}

	body := io.LimitReader(content, metadata.Size)
	bufp := getBuf()
	defer putBuf(bufp)
	buf := *bufp

	if dryrun {
		_, err := io.CopyBuffer(io.Discard, body, buf)
		return err
	}

	dir := filepath.Dir(path)
	var setupErr error
	if mkdir != nil {
		setupErr = mkdir.Ensure(dir)
	} else {
		setupErr = os.MkdirAll(dir, 0755)
	}

	var f rawFile
	if setupErr == nil {
		const flags = unix.O_CREAT | unix.O_WRONLY | unix.O_TRUNC | unix.O_NOFOLLOW
		perm := unixPerm(metadata.Mode)
		var err error
		f, err = openRaw(path, flags, perm)
		if err != nil && os.IsPermission(err) {
			os.Chmod(path, 0644)
			f, err = openRaw(path, flags, perm)
			chmod = true
		}
		if err != nil {
			setupErr = fmt.Errorf("failed to open: %w", err)
		}
	}

	if setupErr != nil {
		if _, err := io.CopyBuffer(io.Discard, body, buf); err != nil {
			return fmt.Errorf("drain after setup error %v: %w", setupErr, err)
		}
		return setupErr
	}

	n, err := io.CopyBuffer(f, body, buf)
	if err != nil {
		f.Close()
		if _, derr := io.CopyBuffer(io.Discard, body, buf); derr != nil {
			return fmt.Errorf("write error %v, drain: %w", err, derr)
		}
		return fmt.Errorf("write error: %w", err)
	}
	if n < metadata.Size {
		f.Close()
		return fmt.Errorf("short write: %d/%d bytes: %w", n, metadata.Size, io.ErrUnexpectedEOF)
	}

	if chmod || metadata.Mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		unix.Fchmod(int(f), unixPerm(metadata.Mode))
	}
	if err := f.Close(); err != nil {
		return err
	}
	mtime := unix.NsecToTimespec(metadata.Time * int64(time.Second))
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{mtime, mtime}, unix.AT_SYMLINK_NOFOLLOW)
}
