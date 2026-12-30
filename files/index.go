package files

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/vmihailenco/msgpack/v5"
	"golang.org/x/sys/unix"
)

type MetaData struct {
	Size int64
	Mode os.FileMode
	Time int64
	Link string
}

func (m MetaData) IsDir() bool     { return m.Mode.IsDir() }
func (m MetaData) IsSymlink() bool { return m.Mode&os.ModeSymlink != 0 }

type Entry struct {
	Path string
	Meta MetaData
}

type FileIndex []Entry

func (idx FileIndex) Root() MetaData {
	if len(idx) == 0 {
		return MetaData{}
	}
	return idx[0].Meta
}

func comparePaths(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == ".":
		return -1
	case b == ".":
		return 1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		switch {
		case a[i] == b[i]:
		case a[i] == '/':
			return -1
		case b[i] == '/':
			return 1
		default:
			return cmp.Compare(a[i], b[i])
		}
	}
	return cmp.Compare(len(a), len(b))
}

var modeBits = []struct {
	os   os.FileMode
	wire uint64
}{
	{os.ModeSticky, unix.S_ISVTX},
	{os.ModeSetgid, unix.S_ISGID},
	{os.ModeSetuid, unix.S_ISUID},
	{os.ModeDir, 1 << 12},
	{os.ModeSymlink, 1 << 13},
}

func unixPerm(m os.FileMode) uint32 {
	return uint32(packMode(m) & 0o7777)
}

func metaFromStat(st *unix.Stat_t) MetaData {
	v := uint64(st.Mode & 0o7777)
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		v |= 1 << 12
	case unix.S_IFLNK:
		v |= 1 << 13
	}
	m := MetaData{Size: int64(st.Size), Mode: unpackMode(v), Time: int64(st.Mtim.Sec)}
	if t := st.Mode & unix.S_IFMT; t != unix.S_IFREG && t != unix.S_IFDIR && t != unix.S_IFLNK {
		m.Mode |= os.ModeIrregular
	}
	return m
}

func lstatAt(dirfd int, name, path string) (MetaData, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return MetaData{}, &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	m := metaFromStat(&st)
	if m.IsSymlink() {
		var err error
		if m.Link, err = os.Readlink(path); err != nil {
			return m, err
		}
	}
	return m, nil
}

func packMode(m os.FileMode) uint64 {
	v := uint64(m.Perm())
	for _, b := range modeBits {
		if m&b.os != 0 {
			v |= b.wire
		}
	}
	return v
}

func unpackMode(v uint64) os.FileMode {
	m := os.FileMode(v) & os.ModePerm
	for _, b := range modeBits {
		if v&b.wire != 0 {
			m |= b.os
		}
	}
	return m
}

func sharedPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func (idx FileIndex) EncodeMsgpack(enc *msgpack.Encoder) error {
	if err := enc.EncodeArrayLen(len(idx)); err != nil {
		return err
	}
	prev, prevTime := "", int64(0)
	for _, e := range idx {
		p, m := e.Path, e.Meta
		n := sharedPrefix(prev, p)
		err := errors.Join(
			enc.EncodeUint(uint64(n)),
			enc.EncodeString(p[n:]),
			enc.EncodeUint(packMode(m.Mode)),
			enc.EncodeInt(m.Time-prevTime),
		)
		switch {
		case m.IsSymlink():
			err = errors.Join(err, enc.EncodeString(m.Link))
		case !m.IsDir():
			err = errors.Join(err, enc.EncodeInt(m.Size))
		}
		if err != nil {
			return err
		}
		prev, prevTime = p, m.Time
	}
	return nil
}

func (idx *FileIndex) DecodeMsgpack(dec *msgpack.Decoder) error {
	n, err := dec.DecodeArrayLen()
	if err != nil {
		return err
	}
	out := make(FileIndex, 0, max(n, 0))
	prev, prevTime := "", int64(0)
	for range n {
		shared, err := dec.DecodeUint64()
		if err != nil {
			return err
		}
		if shared > uint64(len(prev)) {
			return fmt.Errorf("corrupt index: prefix %d longer than %q", shared, prev)
		}
		suffix, err := dec.DecodeString()
		if err != nil {
			return err
		}
		mode, err := dec.DecodeUint64()
		if err != nil {
			return err
		}
		dt, err := dec.DecodeInt64()
		if err != nil {
			return err
		}
		m := MetaData{Mode: unpackMode(mode), Time: prevTime + dt}
		switch {
		case m.IsSymlink():
			m.Link, err = dec.DecodeString()
		case !m.IsDir():
			m.Size, err = dec.DecodeInt64()
		}
		if err != nil {
			return err
		}
		prev, prevTime = prev[:shared]+suffix, m.Time
		out = append(out, Entry{prev, m})
	}
	*idx = out
	return nil
}

func (idx FileIndex) Sub(name string) FileIndex {
	var out FileIndex
	prefix := name + "/"
	for _, e := range idx {
		switch {
		case e.Path == name:
			out = append(out, Entry{".", e.Meta})
		case strings.HasPrefix(e.Path, prefix):
			out = append(out, Entry{e.Path[len(prefix):], e.Meta})
		}
	}
	return out
}

func transferable(mode os.FileMode) bool {
	return mode.IsDir() || mode.IsRegular() || mode&os.ModeSymlink != 0
}

type dirBatch struct {
	dir     string
	entries []Entry
}

type walkState struct {
	root     string
	ig       *Matcher
	out      chan<- dirBatch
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

	fd, err := openRaw(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		s.fail(err)
		return
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		s.fail(err)
		return
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })

	batch := make([]Entry, 0, len(entries))
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		rel := s.rel(path)
		if s.ig.Match(filepath.ToSlash(rel), e.IsDir()) {
			continue
		}
		meta, err := lstatAt(int(fd), e.Name(), path)
		if err != nil {
			s.fail(err)
			continue
		}
		if !transferable(meta.Mode) {
			slog.Default().Info("skipping special file", "path", path, "mode", meta.Mode)
			continue
		}
		batch = append(batch, Entry{rel, meta})
		if meta.IsDir() {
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
		s.out <- dirBatch{s.rel(dir), batch}
	}
}

func MakeIndex(root string, ig *Matcher) (FileIndex, error) {
	root = filepath.Clean(root)

	meta, err := lstatAt(unix.AT_FDCWD, root, root)
	if err != nil {
		return nil, err
	}
	if !transferable(meta.Mode) {
		return nil, fmt.Errorf("%s: unsupported file type %v", root, meta.Mode.Type())
	}
	rootEntry := Entry{".", meta}
	if !meta.IsDir() {
		return FileIndex{rootEntry}, nil
	}

	out := make(chan dirBatch, 256)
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

	batches := make(map[string][]Entry)
	n := 1
	for b := range out {
		batches[b.dir] = b.entries
		n += len(b.entries)
	}

	idx := make(FileIndex, 0, n)
	idx = append(idx, rootEntry)
	var emit func(dir string)
	emit = func(dir string) {
		for _, e := range batches[dir] {
			idx = append(idx, e)
			if e.Meta.IsDir() {
				emit(e.Path)
			}
		}
	}
	emit(".")
	return idx, s.firstErr
}

func Missing(idx FileIndex, err error) bool {
	return idx == nil && errors.Is(err, fs.ErrNotExist)
}

func (idx FileIndex) Validate() error {
	link := ""
	for i, e := range idx {
		switch {
		case i == 0 && e.Path != ".":
			return fmt.Errorf("index does not start at its root: %q", e.Path)
		case i > 0 && (e.Path == "." || !filepath.IsLocal(e.Path)):
			return fmt.Errorf("unsafe path in index: %q", e.Path)
		case i > 0 && comparePaths(idx[i-1].Path, e.Path) >= 0:
			return fmt.Errorf("index out of order at %q", e.Path)
		case link != "" && strings.HasPrefix(e.Path, link):
			return fmt.Errorf("path %q lies under symlink %q", e.Path, strings.TrimSuffix(link, "/"))
		}
		if e.Meta.IsSymlink() {
			link = e.Path + "/"
		}
	}
	return nil
}

type Change struct {
	Entry
	Old *MetaData
}

type Diff struct {
	Changed  []Change
	Replaced []string
	Removed  []string
	Deleted  int
}

func differs(s, d MetaData) bool {
	if s.IsSymlink() {
		return s.Link != d.Link
	}
	return s.Mode != d.Mode || !s.IsDir() && (s.Size != d.Size || s.Time != d.Time)
}

type CompareOpts struct {
	Update   bool
	NoDelete bool
}

func Compare(src, dst FileIndex, opt CompareOpts) Diff {
	var d Diff
	gone := ""
	for i, j := 0, 0; i < len(src) || j < len(dst); {
		c := -1
		switch {
		case i == len(src):
			c = 1
		case j < len(dst):
			c = comparePaths(src[i].Path, dst[j].Path)
		}
		switch {
		case c < 0:
			d.Changed = append(d.Changed, Change{Entry: src[i]})
			i++
		case c > 0:
			p := dst[j].Path
			switch {
			case gone != "" && strings.HasPrefix(p, gone):
				d.Deleted++
			case !opt.NoDelete:
				d.Deleted++
				d.Removed = append(d.Removed, p)
				gone = p + "/"
			}
			j++
		case src[i].Meta.Mode.Type() != dst[j].Meta.Mode.Type():
			d.Deleted++
			d.Replaced = append(d.Replaced, src[i].Path)
			gone = src[i].Path + "/"
			d.Changed = append(d.Changed, Change{src[i], &dst[j].Meta})
			i, j = i+1, j+1
		default:
			s, old := src[i].Meta, dst[j].Meta
			dstNewer := opt.Update && s.Mode.IsRegular() && old.Time > s.Time
			if differs(s, old) && !dstNewer {
				d.Changed = append(d.Changed, Change{src[i], &dst[j].Meta})
			}
			i, j = i+1, j+1
		}
	}
	return d
}
