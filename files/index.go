package files

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"

	"github.com/vmihailenco/msgpack/v5"
)

type MetaData struct {
	Size int64
	Mode os.FileMode
	Time int64
	Link string
}

func (m MetaData) IsDir() bool     { return m.Mode.IsDir() }
func (m MetaData) IsSymlink() bool { return m.Mode&os.ModeSymlink != 0 }

type FileIndex map[string]MetaData

func (idx FileIndex) EncodeMsgpack(enc *msgpack.Encoder) error {
	if err := enc.EncodeMapLen(len(idx)); err != nil {
		return err
	}
	paths := make([]string, 0, len(idx))
	for path := range idx {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		m := idx[path]
		if err := enc.EncodeString(path); err != nil {
			return err
		}
		if err := enc.EncodeArrayLen(4); err != nil {
			return err
		}
		if err := enc.EncodeInt(m.Size); err != nil {
			return err
		}
		if err := enc.EncodeUint(uint64(m.Mode)); err != nil {
			return err
		}
		if err := enc.EncodeInt(m.Time); err != nil {
			return err
		}
		if err := enc.EncodeString(m.Link); err != nil {
			return err
		}
	}
	return nil
}

func (idx *FileIndex) DecodeMsgpack(dec *msgpack.Decoder) error {
	n, err := dec.DecodeMapLen()
	if err != nil {
		return err
	}
	out := make(FileIndex, n)
	for range n {
		path, err := dec.DecodeString()
		if err != nil {
			return err
		}
		if _, err := dec.DecodeArrayLen(); err != nil {
			return err
		}
		size, err := dec.DecodeInt64()
		if err != nil {
			return err
		}
		mode, err := dec.DecodeUint32()
		if err != nil {
			return err
		}
		t, err := dec.DecodeInt64()
		if err != nil {
			return err
		}
		link, err := dec.DecodeString()
		if err != nil {
			return err
		}
		out[path] = MetaData{Size: size, Mode: os.FileMode(mode), Time: t, Link: link}
	}
	*idx = out
	return nil
}

func transferable(mode os.FileMode) bool {
	return mode.IsDir() || mode.IsRegular() || mode&os.ModeSymlink != 0
}

func metaFromInfo(path string, info fs.FileInfo) MetaData {
	m := MetaData{Size: info.Size(), Mode: info.Mode(), Time: info.ModTime().Unix()}
	if m.IsSymlink() {
		m.Link, _ = os.Readlink(path)
	}
	return m
}

type entry struct {
	path string
	meta MetaData
}

type walkState struct {
	root     string
	ig       *Matcher
	out      chan<- []entry
	sem      chan struct{}
	wg       sync.WaitGroup
	errMu    sync.Mutex
	firstErr error
}

func (s *walkState) rel(path string) string {
	n := len(s.root)
	if len(path) > n+1 && path[:n] == s.root && os.IsPathSeparator(path[n]) {
		return path[n+1:]
	}
	rel, _ := filepath.Rel(s.root, path)
	return rel
}

func (s *walkState) fail(err error) {
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	s.errMu.Lock()
	if s.firstErr == nil {
		s.firstErr = err
	}
	s.errMu.Unlock()
}

func (s *walkState) walk(dir string) {
	defer s.wg.Done()

	entries, err := os.ReadDir(dir)
	if err != nil {
		s.fail(err)
		return
	}

	batch := make([]entry, 0, len(entries))
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		rel := s.rel(path)
		if s.ig.Match(filepath.ToSlash(rel), e.IsDir()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			s.fail(err)
			continue
		}
		if !transferable(info.Mode()) {
			slog.Default().Info("skipping special file", "path", path, "mode", info.Mode())
			continue
		}
		batch = append(batch, entry{rel, metaFromInfo(path, info)})
		if e.IsDir() {
			s.wg.Add(1)
			select {
			case s.sem <- struct{}{}:
				go func(sub string) {
					defer func() { <-s.sem }()
					s.walk(sub)
				}(path)
			default:
				s.walk(path)
			}
		}
	}
	if len(batch) > 0 {
		s.out <- batch
	}
}

func MakeIndex(root string, ig *Matcher) (FileIndex, error) {
	root = filepath.Clean(root)

	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !transferable(info.Mode()) {
		return nil, fmt.Errorf("%s: unsupported file type %v", root, info.Mode().Type())
	}
	if !info.IsDir() {
		idx := make(FileIndex)
		if !ig.Match(".", false) {
			idx["."] = metaFromInfo(root, info)
		}
		return idx, nil
	}

	idx := make(FileIndex, 4096)
	idx["."] = metaFromInfo(root, info)

	out := make(chan []entry, 256)
	s := &walkState{
		root: root,
		ig:   ig,
		out:  out,
		sem:  make(chan struct{}, runtime.NumCPU()),
	}

	s.wg.Add(1)
	go s.walk(root)

	go func() {
		s.wg.Wait()
		close(out)
	}()

	for batch := range out {
		for _, e := range batch {
			idx[e.path] = e.meta
		}
	}

	return idx, s.firstErr
}

func Missing(idx FileIndex, err error) bool {
	return idx == nil && errors.Is(err, fs.ErrNotExist)
}

func (idx FileIndex) Validate() error {
	for key := range idx {
		if key != "." && !filepath.IsLocal(key) {
			return fmt.Errorf("unsafe path in index: %q", key)
		}
		for dir := filepath.Dir(key); dir != "." && dir != key; dir = filepath.Dir(dir) {
			if parent, ok := idx[dir]; ok && parent.IsSymlink() {
				return fmt.Errorf("path %q lies under symlink %q", key, dir)
			}
		}
	}
	return nil
}

func FilterFiles(src, dst FileIndex) (changed, deleted FileIndex) {
	changed = make(FileIndex)
	deleted = make(FileIndex)

	for path, srcInfo := range src {
		dstInfo, exists := dst[path]
		switch {
		case !exists:
			changed[path] = srcInfo
		case srcInfo.Mode.Type() != dstInfo.Mode.Type():
			changed[path] = srcInfo
			deleted[path] = dstInfo
		case srcInfo.IsSymlink():
			if srcInfo.Link != dstInfo.Link {
				changed[path] = srcInfo
			}
		case srcInfo.Mode != dstInfo.Mode:
			changed[path] = srcInfo
		case !srcInfo.IsDir() && (srcInfo.Size != dstInfo.Size || srcInfo.Time != dstInfo.Time):
			changed[path] = srcInfo
		}
	}
	for path, dstInfo := range dst {
		if _, exists := src[path]; !exists {
			deleted[path] = dstInfo
		}
	}
	return changed, deleted
}
