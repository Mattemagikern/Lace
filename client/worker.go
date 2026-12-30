package client

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"sync"

	"github.com/schollz/progressbar/v3"

	"github.com/mattemagikern/lace/cfg"
	"github.com/mattemagikern/lace/exec"
	"github.com/mattemagikern/lace/files"
	"github.com/mattemagikern/lace/protocol"
)

const readWindow = 32
const remoteDeleteBatch = 1000
const localDeleteBatch = 64

type workerCtx struct {
	ws             *WorkSet
	c              *protocol.Connection
	pending        chan pendingResp
	remoteFailures int64
}

func (w *workerCtx) addRemoteFailures(total int64) {
	w.ws.applier.AddFailures(total - w.remoteFailures)
	w.remoteFailures = total
}

func (w *workerCtx) flush() error {
	if err := w.c.SendMessageNoFlush(protocol.TypeFlush, &protocol.FlushPayload{}); err != nil {
		return err
	}
	return w.c.Flush()
}

type Op interface {
	Execute(w *workerCtx) error
}

type writeOp struct {
	path  string
	meta  files.MetaData
	chmod bool
}

func (o *writeOp) Execute(w *workerCtx) error {
	local, remote := w.ws.localPath(o.path), w.ws.remotePath(o.path)
	var err error
	if o.meta.IsDir() || o.meta.IsSymlink() {
		err = w.c.SendMeta(remote, o.meta)
	} else {
		err = w.c.SendFile(local, remote, o.chmod, w.ws.progressWriter())
	}
	if errors.Is(err, protocol.ErrLocalFile) {
		w.ws.applier.Fail("send %s: %v", local, err)
		w.ws.addProgress(o.meta)
		return nil
	}
	if err != nil {
		return fmt.Errorf("send %s: %w", local, err)
	}
	slog.Default().Info("Sent", "path", local, "size", o.meta.Size, "mode", o.meta.Mode)
	return nil
}

type readOp struct {
	path  string
	meta  files.MetaData
	chmod bool
}

func (o *readOp) Execute(w *workerCtx) error {
	if err := w.c.SendMessageNoFlush(protocol.TypeRead, &protocol.ReadPayload{Path: w.ws.remotePath(o.path)}); err != nil {
		return fmt.Errorf("send read req: %w", err)
	}
	if len(w.pending)+1 >= cap(w.pending) {
		if err := w.flush(); err != nil {
			return fmt.Errorf("flush read req: %w", err)
		}
	}
	w.pending <- pendingResp{path: o.path, meta: o.meta, chmod: o.chmod}
	return nil
}

type localOp struct {
	path string
	meta files.MetaData
}

func (o *localOp) Execute(w *workerCtx) error {
	w.ws.applier.Write(w.ws.localPath(o.path), &o.meta, false, nil)
	return nil
}

type deleteOp struct {
	paths  []string
	remote bool
}

func (o *deleteOp) Execute(w *workerCtx) error {
	paths := make([]string, len(o.paths))
	for i, p := range o.paths {
		if o.remote {
			paths[i] = w.ws.remotePath(p)
		} else {
			paths[i] = w.ws.localPath(p)
		}
	}
	if !o.remote {
		w.ws.applier.Delete(paths)
		return nil
	}
	if err := w.c.SendMessageNoFlush(protocol.TypeDelete, &protocol.DeletePayload{Paths: paths}); err != nil {
		return fmt.Errorf("send delete: %w", err)
	}
	return nil
}

type barrier struct {
	remaining int
	done      chan struct{}
}

func (b *barrier) released() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

func (b *barrier) countDownLocked() {
	b.remaining--
	if b.remaining == 0 {
		close(b.done)
	}
}

type barrierOp struct {
	b *barrier
}

func (o *barrierOp) Execute(w *workerCtx) error {
	if o.b.released() {
		return nil
	}
	if err := w.flush(); err != nil {
		return fmt.Errorf("flush barrier: %w", err)
	}
	ack := make(chan struct{})
	w.pending <- pendingResp{ack: ack}
	<-ack
	remote, err := w.c.Sync()
	if err != nil {
		return fmt.Errorf("barrier sync: %w", err)
	}
	w.addRemoteFailures(remote)
	w.ws.arrive(o.b)
	return nil
}

type indexOp struct {
	ignore []string
	res    chan *protocol.IndexReply
}

func (o *indexOp) Execute(w *workerCtx) error {
	req := &protocol.IndexRequest{Root: w.ws.remoteRoot, Ignore: o.ignore}
	if err := w.c.SendMessageNoFlush(protocol.TypeIndex, req); err != nil {
		o.res <- nil
		return fmt.Errorf("send index req: %w", err)
	}
	if err := w.c.Flush(); err != nil {
		o.res <- nil
		return fmt.Errorf("flush index req: %w", err)
	}
	w.pending <- pendingResp{indexRes: o.res}
	return nil
}

type WorkSet struct {
	done chan struct{}
	ops  chan Op

	applier    files.Applier
	localRoot  string
	remoteRoot string
	progress   *progressbar.ProgressBar

	mu         sync.Mutex
	live       int
	running    int
	connecting int
	closed     bool
	cur        *barrier
}

func (ws *WorkSet) localPath(rel string) string  { return filepath.Join(ws.localRoot, rel) }
func (ws *WorkSet) remotePath(rel string) string { return path.Join(ws.remoteRoot, rel) }

func (ws *WorkSet) progressWriter() io.Writer {
	if ws.progress == nil {
		return nil
	}
	return ws.progress
}

func (ws *WorkSet) addProgress(meta files.MetaData) {
	if ws.progress != nil && meta.Mode.IsRegular() {
		ws.progress.Add64(meta.Size)
	}
}

func (ws *WorkSet) Failures() int64 {
	return ws.applier.Failures()
}

func (ws *WorkSet) arrive(b *barrier) {
	ws.mu.Lock()
	b.countDownLocked()
	ws.mu.Unlock()
	<-b.done
}

func (ws *WorkSet) maybeDoneLocked() {
	if ws.running > 0 || !ws.closed && ws.connecting > 0 {
		return
	}
	select {
	case <-ws.done:
	default:
		close(ws.done)
	}
}

func (ws *WorkSet) join(connected bool) bool {
	ws.mu.Lock()
	ws.connecting--
	if !connected || ws.closed {
		ws.maybeDoneLocked()
		ws.mu.Unlock()
		return false
	}
	ws.running++
	ws.live++
	b := ws.cur
	ws.mu.Unlock()
	if b != nil {
		select {
		case <-b.done:
		case <-ws.done:
		}
	}
	return true
}

func (ws *WorkSet) finish() {
	ws.mu.Lock()
	ws.running--
	ws.maybeDoneLocked()
	ws.mu.Unlock()
}

func (ws *WorkSet) run(p exec.Pipe, c *protocol.Connection) {
	defer ws.finish()
	defer p.Close()
	ws.work(c)
}

func (ws *WorkSet) leave() {
	ws.mu.Lock()
	ws.live--
	if ws.cur != nil && !ws.cur.released() {
		ws.cur.countDownLocked()
	}
	ws.mu.Unlock()
}

func (ws *WorkSet) Barrier() error {
	ws.mu.Lock()
	n := ws.live
	if n == 0 {
		ws.mu.Unlock()
		return fmt.Errorf("workset closed")
	}
	b := &barrier{remaining: n, done: make(chan struct{})}
	ws.cur = b
	ws.mu.Unlock()
	for range n {
		if err := ws.submit(&barrierOp{b: b}); err != nil {
			return err
		}
	}
	select {
	case <-b.done:
		return nil
	case <-ws.done:
		return fmt.Errorf("workset closed")
	}
}

func MakeWorkSet(cachesize uint) *WorkSet {
	return &WorkSet{
		done: make(chan struct{}),
		ops:  make(chan Op, cachesize),
	}
}

func (ws *WorkSet) SpawnWorkers(n int, remote, server_command string, pipe func(string, string) exec.Pipe) error {
	logger := slog.Default()
	logger.Info(fmt.Sprintf("spawning %d workers...", n))
	connect := func() (exec.Pipe, *protocol.Connection, error) {
		p := pipe(remote, server_command)
		if err := p.Open(); err != nil {
			return nil, nil, err
		}
		c := protocol.NewConnection(p)
		if err := c.Handshake(cfg.VERSION); err != nil {
			c.Close()
			p.Close()
			return nil, nil, err
		}
		return p, c, nil
	}
	first, fc, err := connect()
	if err != nil {
		return err
	}
	ws.live = 1
	ws.running = 1
	ws.connecting = n - 1
	go ws.run(first, fc)
	for range n - 1 {
		go func() {
			p, c, err := connect()
			if err != nil {
				logger.Error(fmt.Sprintf("failed to open connection: %v", err))
			}
			if !ws.join(err == nil) {
				if err == nil {
					c.Close()
					p.Close()
				}
				return
			}
			ws.run(p, c)
		}()
	}
	return nil
}

func (ws *WorkSet) Wait() {
	<-ws.done
	if ws.progress != nil {
		ws.progress.Clear()
	}
	for {
		select {
		case op, ok := <-ws.ops:
			if !ok {
				return
			}
			if _, isBarrier := op.(*barrierOp); !isBarrier {
				ws.applier.AddFailures(1)
			}
		default:
			return
		}
	}
}

func (ws *WorkSet) submit(op Op) error {
	select {
	case <-ws.done:
		return fmt.Errorf("workset closed")
	case ws.ops <- op:
		return nil
	}
}

func (ws *WorkSet) deleteFiles(paths []string, remote bool) error {
	batch := localDeleteBatch
	if remote {
		batch = remoteDeleteBatch
	}
	for i := 0; i < len(paths); i += batch {
		end := min(i+batch, len(paths))
		if err := ws.submit(&deleteOp{paths: paths[i:end], remote: remote}); err != nil {
			return err
		}
	}
	return nil
}

func (ws *WorkSet) Close() {
	close(ws.ops)
	ws.mu.Lock()
	ws.closed = true
	ws.maybeDoneLocked()
	ws.mu.Unlock()
}

type pendingResp struct {
	path     string
	meta     files.MetaData
	chmod    bool
	indexRes chan *protocol.IndexReply
	ack      chan struct{}
}

func (ws *WorkSet) receive(c *protocol.Connection, p pendingResp) {
	ty, payload, err := c.ReadMessage()
	want := protocol.TypeWrite
	if p.indexRes != nil {
		want = protocol.TypeIndexReply
	}
	switch {
	case err != nil:
		ws.applier.Fail("receiver read err: %v", err)
	case ty != want:
		ws.applier.Fail("expected message type %v, got %v", want, ty)
	case p.indexRes != nil:
		p.indexRes <- payload.(*protocol.IndexReply)
		return
	default:
		ws.applyRead(c, p, payload.(*protocol.WritePayload))
		return
	}
	if p.indexRes != nil {
		p.indexRes <- nil
	} else {
		ws.addProgress(p.meta)
	}
}

func (ws *WorkSet) applyRead(c *protocol.Connection, p pendingResp, wp *protocol.WritePayload) {
	if wp.Err != "" {
		ws.applier.Fail("read %s: %s", wp.Path, wp.Err)
		ws.addProgress(p.meta)
		return
	}
	var src io.Reader = c
	if ws.progress != nil {
		src = io.TeeReader(c, ws.progress)
	}
	ws.applier.Write(ws.localPath(p.path), &wp.Meta, p.chmod, src)
}

func (ws *WorkSet) work(c *protocol.Connection) {
	pending := make(chan pendingResp, readWindow)
	receiverDone := make(chan struct{})
	connBroken := false

	go func() {
		defer close(receiverDone)
		for p := range pending {
			if p.ack != nil {
				close(p.ack)
				continue
			}
			ws.receive(c, p)
		}
	}()

	ctx := &workerCtx{
		ws:      ws,
		c:       c,
		pending: pending,
	}

	defer func() {
		ws.leave()
		if !connBroken {
			if err := ctx.flush(); err != nil {
				ws.applier.Fail("flush error: %v", err)
				connBroken = true
			}
		}
		close(pending)
		<-receiverDone
		if !connBroken {
			remoteFailures, err := c.Sync()
			if err != nil {
				ws.applier.Fail("sync error: %v", err)
			} else {
				ctx.addRemoteFailures(remoteFailures)
			}
		}
		c.Close()
	}()

	for op := range ws.ops {
		if err := op.Execute(ctx); err != nil {
			ws.applier.Fail("op failed: %v", err)
			connBroken = true
			return
		}
		if len(ws.ops) == 0 {
			if err := ctx.flush(); err != nil {
				ws.applier.Fail("flush failed: %v", err)
				connBroken = true
				return
			}
		}
	}
}
