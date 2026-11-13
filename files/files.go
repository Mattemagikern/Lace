package files

import (
	"fmt"
	"io"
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

	if err := os.MkdirAll(dir, 0755); err != nil {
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

func WriteFile(path string, metadata *MetaData, content io.Reader, mkdir *MkdirCache, dryrun bool) error {
	if metadata.IsDir() {
		if dryrun {
			return nil
		}
		mode := metadata.Mode.Perm()
		if mode == 0 {
			mode = 0755
		}
		if err := os.MkdirAll(path, mode); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("not a directory: %s", path)
		}
		return os.Chmod(path, mode)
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

	var f *os.File
	if setupErr == nil {
		const flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC | unix.O_NOFOLLOW
		var err error
		f, err = os.OpenFile(path, flags, metadata.Mode.Perm())
		if err != nil && os.IsPermission(err) {
			os.Chmod(path, 0644)
			f, err = os.OpenFile(path, flags, metadata.Mode.Perm())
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

	if _, err := io.CopyBuffer(f, body, buf); err != nil {
		f.Close()
		if _, derr := io.CopyBuffer(io.Discard, body, buf); derr != nil {
			return fmt.Errorf("write error %v, drain: %w", err, derr)
		}
		return fmt.Errorf("write error: %w", err)
	}

	mtime := unix.NsecToTimeval(time.Unix(metadata.Time, 0).UnixNano())
	unix.Futimes(int(f.Fd()), []unix.Timeval{mtime, mtime})
	f.Chmod(metadata.Mode)
	return f.Close()
}
