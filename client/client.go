package client

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/mattemagikern/lace/cfg"
	"github.com/mattemagikern/lace/files"
	"github.com/mattemagikern/lace/protocol"
)

type Side struct {
	index   files.FileIndex
	err     error
	missing bool
}

type Client struct {
	Summary string

	ws     *WorkSet
	st     *Status
	local  Side
	remote Side
}

func StartIndex(root string, ig *files.Matcher) <-chan Side {
	ch := make(chan Side, 1)
	go func() {
		idx, err := files.MakeIndex(root, ig)
		ch <- Side{index: idx, err: err, missing: files.Missing(idx, err)}
	}()
	return ch
}

func NewClient(localRoot, remoteRoot string, local <-chan Side, ws *WorkSet, ignore []string, st *Status) (*Client, error) {
	ws.localRoot, ws.remoteRoot = localRoot, remoteRoot
	c := &Client{ws: ws, st: st}

	st.Set("Indexing...")

	res := make(chan *protocol.IndexReply, 1)
	go func() {
		if err := ws.submit(&indexOp{ignore: ignore, res: res}); err != nil {
			res <- nil
		}
	}()

	c.local = <-local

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
	c.remote = Side{index: reply.Index, missing: reply.Missing}
	if reply.Err != "" {
		c.remote.err = errors.New(reply.Err)
	}
	return c, nil
}

const createDirPerm = 0755

func splitPhases(changed []files.Change) (entries, links, chmods []files.Change) {
	implied := make(map[string]bool)
	for _, c := range changed {
		if d := filepath.Dir(c.Path); d != c.Path && !c.Meta.IsSymlink() {
			implied[d] = true
		}
	}
	var dirs []files.Change
	for _, c := range changed {
		switch m := c.Meta; {
		case m.IsSymlink():
			links = append(links, c)
		case m.IsDir():
			inDst := c.Old != nil && c.Old.IsDir()
			create := !inDst && !implied[c.Path] || inDst && c.Old.Mode.Perm()&0200 == 0
			if m.Mode.Perm() != 0 {
				chmods = append(chmods, c)
			}
			if create {
				c.Meta.Mode = m.Mode&^os.ModePerm | createDirPerm
				dirs = append(dirs, c)
			}
		default:
			entries = append(entries, c)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Meta.Size > entries[j].Meta.Size })
	return append(entries, dirs...), links, chmods
}

func (c *Client) submit(e files.Change, push bool) error {
	chmod := e.Old != nil && e.Old.Mode != e.Meta.Mode
	switch {
	case push:
		return c.ws.submit(&writeOp{path: e.Path, meta: e.Meta, chmod: chmod})
	case e.Meta.IsDir() || e.Meta.IsSymlink():
		return c.ws.submit(&localOp{path: e.Path, meta: e.Meta})
	}
	return c.ws.submit(&readOp{path: e.Path, meta: e.Meta, chmod: chmod})
}

func humanBytes(n int64) string {
	const units = "kMGT"
	f, i := float64(n), -1
	for ; f >= 1000 && i < len(units)-1; i++ {
		f /= 1000
	}
	if i < 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %cB", f, units[i])
}

func (c *Client) transfer(src, dst files.FileIndex, push bool) error {
	c.st.Set("Comparing...")
	diff := files.Compare(src, dst, files.CompareOpts{Update: cfg.Update, NoDelete: cfg.NoDelete})
	c.st.Clear()
	if cfg.Dryrun {
		for _, p := range diff.Replaced {
			fmt.Println("delete", p)
		}
		for _, e := range diff.Changed {
			fmt.Println("write ", e.Path)
		}
		for _, p := range diff.Removed {
			fmt.Println("delete", p)
		}
	}
	var byteCount int64
	for _, e := range diff.Changed {
		if e.Meta.Mode.IsRegular() {
			byteCount += e.Meta.Size
		}
	}
	if len(diff.Changed)+diff.Deleted == 0 {
		c.Summary = "up to date"
		return nil
	}
	c.Summary = fmt.Sprintf("%d written, %d deleted, %s", len(diff.Changed), diff.Deleted, humanBytes(byteCount))
	if cfg.Dryrun {
		return nil
	}

	entries, links, chmods := splitPhases(diff.Changed)
	if byteCount > 0 && c.st != nil && c.st.tty {
		label := "Download progress:"
		if push {
			label = "Upload progress:"
		}
		c.ws.progress = newProgressBar(byteCount, label)
	}

	submitAll := func(phase []files.Change) func() error {
		return func() error {
			for _, e := range phase {
				if err := c.submit(e, push); err != nil {
					return err
				}
			}
			return nil
		}
	}
	deleteAll := func(paths []string) func() error {
		return func() error { return c.ws.deleteFiles(paths, push) }
	}
	phases := []struct {
		n   int
		run func() error
	}{
		{len(diff.Replaced), deleteAll(diff.Replaced)},
		{len(entries), submitAll(entries)},
		{len(links), submitAll(links)},
		{len(diff.Removed), deleteAll(diff.Removed)},
		{len(chmods), submitAll(chmods)},
	}

	needBarrier := false
	for _, phase := range phases {
		if phase.n == 0 {
			continue
		}
		if needBarrier {
			if err := c.ws.Barrier(); err != nil {
				return err
			}
		}
		needBarrier = true
		if err := phase.run(); err != nil {
			return err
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

func (c *Client) sync(src, dst *Side, srcRoot string, push bool) error {
	if src.missing {
		return fmt.Errorf("source path does not exist: %s", srcRoot)
	}
	if src.err != nil {
		return fmt.Errorf("source index incomplete, refusing to sync: %w", src.err)
	}
	if dst.err != nil && !dst.missing {
		fmt.Fprintf(os.Stderr, "warning: destination index incomplete: %v\n", dst.err)
	}
	if !src.index.Root().IsDir() && dst.index.Root().IsDir() {
		name := filepath.Base(srcRoot)
		dstRoot := &c.ws.localRoot
		if push {
			dstRoot = &c.ws.remoteRoot
		}
		*dstRoot = path.Join(*dstRoot, name)
		dst.index = dst.index.Sub(name)
		if dst.index.Root().IsDir() {
			return fmt.Errorf("refusing to replace directory %s with a file", *dstRoot)
		}
	}
	return c.transfer(src.index, dst.index, push)
}
