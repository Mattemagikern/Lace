package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/mattemagikern/lace/files"
	"github.com/mattemagikern/lace/protocol"
)

type side struct {
	index   files.FileIndex
	err     error
	missing bool
}

type Client struct {
	ws     *WorkSet
	st     *Status
	local  side
	remote side
}

func NewClient(localRoot, remoteRoot string, ws *WorkSet, ignore []string, st *Status) (*Client, error) {
	ig, err := files.NewMatcher(ignore)
	if err != nil {
		return nil, err
	}
	ws.localRoot, ws.remoteRoot = localRoot, remoteRoot
	c := &Client{ws: ws, st: st}

	st.Set("Indexing...")

	res := make(chan *protocol.IndexReply, 1)
	go func() {
		if err := ws.submit(&indexOp{ignore: ignore, res: res}); err != nil {
			res <- nil
		}
	}()

	c.local.index, c.local.err = files.MakeIndex(localRoot, ig)
	c.local.missing = files.Missing(c.local.index, c.local.err)

	var reply *protocol.IndexReply
	select {
	case reply = <-res:
	case <-ws.done:
		select {
		case reply = <-res:
		default:
		}
	}
	if reply == nil {
		return nil, fmt.Errorf("Failed to get remote index")
	}
	if err := reply.Index.Validate(); err != nil {
		return nil, fmt.Errorf("remote index rejected: %w", err)
	}
	ws.remoteRoot = reply.Root
	c.remote = side{index: reply.Index, missing: reply.Missing}
	if reply.Err != "" {
		c.remote.err = errors.New(reply.Err)
	}
	return c, nil
}

func sortedKeys(idx files.FileIndex) []string {
	keys := make([]string, 0, len(idx))
	for k := range idx {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

const createDirPerm = 0755

type entry struct {
	path string
	meta files.MetaData
}

func splitPhases(changed, dst files.FileIndex) (entries, links, chmods []entry) {
	implied := make(map[string]bool)
	for p, m := range changed {
		if d := filepath.Dir(p); d != p && !m.IsSymlink() {
			implied[d] = true
		}
	}
	var dirs []entry
	for _, p := range sortedKeys(changed) {
		m := changed[p]
		switch {
		case m.IsSymlink():
			links = append(links, entry{p, m})
		case m.IsDir():
			d, inDst := dst[p]
			inDst = inDst && d.IsDir()
			create := !inDst && !implied[p] || inDst && d.Mode.Perm()&0200 == 0
			if perm := m.Mode.Perm(); perm != 0 && (perm != createDirPerm || inDst && !create) {
				chmods = append(chmods, entry{p, m})
			}
			if create {
				m.Mode = m.Mode&^os.ModePerm | createDirPerm
				dirs = append(dirs, entry{p, m})
			}
		default:
			entries = append(entries, entry{p, m})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].meta.Size > entries[j].meta.Size })
	return append(entries, dirs...), links, chmods
}

func coveredBy(idx files.FileIndex, p string) bool {
	for d := filepath.Dir(p); d != "." && d != p; d = filepath.Dir(d) {
		if _, ok := idx[d]; ok {
			return true
		}
	}
	return false
}

func (c *Client) submit(e entry, push bool) error {
	switch {
	case push:
		return c.ws.submit(&writeOp{path: e.path, meta: e.meta})
	case e.meta.IsDir() || e.meta.IsSymlink():
		return c.ws.submit(&localOp{path: e.path, meta: e.meta})
	}
	return c.ws.submit(&readOp{path: e.path, meta: e.meta})
}

func (c *Client) transfer(src, dst files.FileIndex, push bool) error {
	c.st.Set("Comparing...")
	changed, deleted := files.FilterFiles(src, dst)
	c.st.Clear()
	fmt.Printf("Changed files: %d, Deleted files: %d \n", len(changed), len(deleted))
	if (len(changed) + len(deleted)) == 0 {
		return nil
	}

	needBarrier := false
	var del []string
	for _, p := range sortedKeys(deleted) {
		if !coveredBy(deleted, p) {
			del = append(del, p)
		}
	}
	if len(del) > 0 {
		c.st.Set("Deleting...")
		err := c.ws.deleteFiles(del, push)
		c.st.Clear()
		if err != nil {
			return err
		}
		needBarrier = true
	}

	entries, links, chmods := splitPhases(changed, dst)
	var byteCount int64
	for _, e := range entries {
		if e.meta.Mode.IsRegular() {
			byteCount += e.meta.Size
		}
	}
	label := "Download progress:"
	if push {
		label = "Upload progress:"
	}

	for _, phase := range [][]entry{entries, links, chmods} {
		if len(phase) == 0 {
			continue
		}
		if needBarrier {
			if err := c.ws.Barrier(); err != nil {
				return err
			}
		}
		needBarrier = true
		if c.ws.progress == nil && byteCount > 0 {
			c.ws.progress = newProgressBar(byteCount, label)
		}
		for _, e := range phase {
			if err := c.submit(e, push); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Client) Push() error {
	return c.sync(&c.local, &c.remote, c.ws.localRoot, true)
}

func (c *Client) Pull() error {
	return c.sync(&c.remote, &c.local, c.ws.remoteRoot, false)
}

func (c *Client) sync(src, dst *side, srcRoot string, push bool) error {
	if src.missing {
		return fmt.Errorf("source path does not exist: %s", srcRoot)
	}
	if src.err != nil {
		return fmt.Errorf("source index incomplete, refusing to sync: %w", src.err)
	}
	if dst.err != nil && !dst.missing {
		fmt.Fprintf(os.Stderr, "warning: destination index incomplete: %v\n", dst.err)
	}
	return c.transfer(src.index, dst.index, push)
}
