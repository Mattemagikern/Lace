package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/mattemagikern/lace/cfg"
	"github.com/mattemagikern/lace/exec"
	"github.com/mattemagikern/lace/files"
	"github.com/mattemagikern/lace/protocol"
)

type handler func(payload interface{}) error

type Server struct {
	c        *protocol.Connection
	applier  files.Applier
	handlers map[protocol.MessageType]handler
}

func NewServer(p exec.Pipe, dry_run bool) *Server {
	s := &Server{
		c: protocol.NewConnection(p),
	}
	s.applier.DryRun = dry_run
	s.handlers = map[protocol.MessageType]handler{
		protocol.TypeIndex:  s.handleIndex,
		protocol.TypeWrite:  s.handleWrite,
		protocol.TypeRead:   s.handleRead,
		protocol.TypeDelete: s.handleDelete,
		protocol.TypeSync:   s.handleSync,
		protocol.TypeFlush:  s.handleFlush,
	}
	return s
}

func (w *Server) Server() error {
	logger := slog.Default()
	defer w.c.Close()
	if err := w.c.AcceptHandshake(cfg.VERSION); err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	for {
		ty, payload, err := w.c.ReadMessage()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				logger.Info("Connection closed")
				return nil
			}
			return err
		}
		h, ok := w.handlers[ty]
		if !ok {
			logger.Warn("Unknown message type", "type", ty)
			continue
		}
		if err := h(payload); err != nil {
			return err
		}
	}
}

func (w *Server) handleIndex(payload interface{}) error {
	logger := slog.Default()
	logger.Info(fmt.Sprintf("Index request received:%v", time.Now()))
	req := payload.(*protocol.IndexRequest)
	reply := &protocol.IndexReply{Root: files.ExpandPath(req.Root)}
	ig, err := files.NewMatcher(req.Ignore)
	if err == nil {
		reply.Index, err = files.MakeIndex(reply.Root, ig)
	}
	if err != nil {
		logger.Error(fmt.Sprintf("index %s: %v", reply.Root, err))
		reply.Err = err.Error()
		reply.Missing = files.Missing(reply.Index, err)
	}
	if err := w.c.SendMessage(protocol.TypeIndexReply, reply); err != nil {
		logger.Error(fmt.Sprintf("send index response: %v", err))
		return err
	}
	return nil
}

func (w *Server) handleWrite(payload interface{}) error {
	wp := payload.(*protocol.WritePayload)
	w.applier.Write(wp.Path, &wp.Meta, wp.Chmod, w.c)
	return nil
}

func (w *Server) handleRead(payload interface{}) error {
	path := payload.(*protocol.ReadPayload).Path
	err := w.c.SendFile(path, path, false, nil)
	if errors.Is(err, protocol.ErrLocalFile) {
		slog.Default().Error(fmt.Sprintf("read %s: %v", path, err))
		return w.c.SendError(path, err)
	}
	return err
}

func (w *Server) handleFlush(payload interface{}) error {
	return w.c.Flush()
}

func (w *Server) handleDelete(payload interface{}) error {
	w.applier.Delete(payload.(*protocol.DeletePayload).Paths)
	return nil
}

func (w *Server) handleSync(payload interface{}) error {
	return w.c.SendMessage(protocol.TypeSyncAck, &protocol.SyncAckPayload{Failures: w.applier.Failures()})
}
