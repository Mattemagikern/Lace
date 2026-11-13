package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
)

type Applier struct {
	DryRun   bool
	mkdir    MkdirCache
	failures atomic.Int64
}

func (a *Applier) Fail(format string, args ...any) {
	slog.Default().Error(fmt.Sprintf(format, args...))
	a.failures.Add(1)
}

func (a *Applier) AddFailures(n int64) {
	a.failures.Add(n)
}

func (a *Applier) Failures() int64 {
	return a.failures.Load()
}

func (a *Applier) Write(path string, meta *MetaData, body io.Reader) {
	slog.Default().Info("Write", "path", path, "size", meta.Size, "mode", meta.Mode)
	if err := WriteFile(path, meta, body, &a.mkdir, a.DryRun); err != nil {
		a.Fail("write %s: %v", path, err)
	}
}

func (a *Applier) Delete(paths []string) {
	logger := slog.Default()
	if logger.Enabled(context.Background(), slog.LevelInfo) {
		for _, p := range paths {
			logger.Info("Delete", "path", p)
		}
	}
	if a.DryRun {
		return
	}
	for _, p := range paths {
		if err := removeAll(p); err != nil {
			a.Fail("delete %s: %v", p, err)
		}
	}
}

func removeAll(path string) error {
	err := os.RemoveAll(path)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	parent := filepath.Dir(path)
	if info, serr := os.Stat(parent); serr == nil && info.Mode().Perm()&0200 == 0 {
		if os.Chmod(parent, info.Mode().Perm()|0200) == nil {
			defer os.Chmod(parent, info.Mode().Perm())
		}
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
