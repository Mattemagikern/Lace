package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/klauspost/compress/zstd"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/mattemagikern/lace/exec"
	"github.com/mattemagikern/lace/files"
)

var ErrLocalFile = errors.New("local file error")

type MessageType uint16

const (
	TypeIndex      MessageType = 0x01
	TypeWrite      MessageType = 0x02
	TypeRead       MessageType = 0x03
	TypeDelete     MessageType = 0x04
	TypeSync       MessageType = 0x05
	TypeSyncAck    MessageType = 0x06
	TypeFlush      MessageType = 0x07
	TypeHello      MessageType = 0x08
	TypeIndexReply MessageType = 0x09
)

const maxPayloadSize = 1 << 30

type WritePayload struct {
	Path string
	Meta files.MetaData
	Err  string
}

type DeletePayload struct {
	Paths []string
}

type ReadPayload struct {
	Path string
}

type IndexRequest struct {
	Root   string
	Ignore []string
}

type IndexReply struct {
	Root    string
	Index   files.FileIndex
	Err     string
	Missing bool
}

type FlushPayload struct{}

type HelloPayload struct {
	Version string
}

type SyncPayload struct{}

type SyncAckPayload struct {
	Failures int64
}

type Connection struct {
	enc *zstd.Encoder
	dec *zstd.Decoder

	sendBuf bytes.Buffer
	readBuf []byte
	msgEnc  *msgpack.Encoder
}

func NewConnection(pipe exec.Pipe) *Connection {
	enc, _ := zstd.NewWriter(pipe,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1))
	dec, _ := zstd.NewReader(pipe, zstd.WithDecoderConcurrency(1))
	return &Connection{
		enc:    enc,
		dec:    dec,
		msgEnc: msgpack.NewEncoder(nil),
	}
}

func (c *Connection) Write(p []byte) (int, error) { return c.enc.Write(p) }
func (c *Connection) Read(p []byte) (int, error)  { return c.dec.Read(p) }

func (c *Connection) Flush() error { return c.enc.Flush() }

func (c *Connection) readMessage() (MessageType, []byte, error) {
	var header [6]byte
	if _, err := io.ReadFull(c.dec, header[:]); err != nil {
		return 0, nil, err
	}
	msgType := MessageType(binary.LittleEndian.Uint16(header[:2]))
	length := binary.LittleEndian.Uint32(header[2:6])

	if length == 0 {
		return msgType, nil, nil
	}
	if length > maxPayloadSize {
		return 0, nil, fmt.Errorf("payload too large: %d", length)
	}

	if cap(c.readBuf) < int(length) {
		c.readBuf = make([]byte, length)
	} else {
		c.readBuf = c.readBuf[:length]
	}
	if _, err := io.ReadFull(c.dec, c.readBuf); err != nil {
		return 0, nil, err
	}
	return msgType, c.readBuf, nil
}

func (c *Connection) SendMessageNoFlush(msgType MessageType, payload interface{}) error {
	c.sendBuf.Reset()
	var header [6]byte
	c.sendBuf.Write(header[:])

	c.msgEnc.Reset(&c.sendBuf)
	if err := c.msgEnc.Encode(payload); err != nil {
		return fmt.Errorf("encode payload: %w", err)
	}

	data := c.sendBuf.Bytes()
	binary.LittleEndian.PutUint16(data[0:2], uint16(msgType))
	binary.LittleEndian.PutUint32(data[2:6], uint32(len(data)-6))

	_, err := c.enc.Write(data)
	return err
}

func (c *Connection) SendMessage(msgType MessageType, payload interface{}) error {
	if err := c.SendMessageNoFlush(msgType, payload); err != nil {
		return err
	}
	return c.enc.Flush()
}

var payloadFactories = map[MessageType]func() any{
	TypeWrite:      func() any { return &WritePayload{} },
	TypeDelete:     func() any { return &DeletePayload{} },
	TypeRead:       func() any { return &ReadPayload{} },
	TypeIndex:      func() any { return &IndexRequest{} },
	TypeIndexReply: func() any { return &IndexReply{} },
	TypeSync:       func() any { return &SyncPayload{} },
	TypeSyncAck:    func() any { return &SyncAckPayload{} },
	TypeFlush:      func() any { return &FlushPayload{} },
	TypeHello:      func() any { return &HelloPayload{} },
}

func (c *Connection) ReadMessage() (MessageType, interface{}, error) {
	msgType, raw, err := c.readMessage()
	if err != nil {
		return 0, nil, err
	}
	factory, ok := payloadFactories[msgType]
	if !ok {
		return 0, nil, fmt.Errorf("unknown message type: %d", msgType)
	}
	p := factory()
	if err := msgpack.Unmarshal(raw, p); err != nil {
		return 0, nil, err
	}
	return msgType, p, nil
}

func (c *Connection) SendMeta(path string, meta files.MetaData) error {
	return c.SendMessageNoFlush(TypeWrite, &WritePayload{Path: path, Meta: meta})
}

func (c *Connection) SendError(path string, err error) error {
	return c.SendMessageNoFlush(TypeWrite, &WritePayload{Path: path, Err: err.Error()})
}

func (c *Connection) SendFile(localPath, remotePath string, progress io.Writer) error {
	f, err := os.OpenFile(localPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("%w: open %s: %w", ErrLocalFile, localPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: stat %s: %w", ErrLocalFile, localPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrLocalFile, localPath)
	}
	meta := files.MetaData{Size: info.Size(), Mode: info.Mode(), Time: info.ModTime().Unix()}
	if err := c.SendMessageNoFlush(TypeWrite, &WritePayload{Path: remotePath, Meta: meta}); err != nil {
		return err
	}

	dst := io.Writer(c)
	if progress != nil {
		dst = io.MultiWriter(c, progress)
	}
	return files.StreamExact(dst, f, meta.Size)
}

func (c *Connection) Sync() (int64, error) {
	if err := c.SendMessage(TypeSync, &SyncPayload{}); err != nil {
		return 0, err
	}

	ty, payload, err := c.ReadMessage()
	if err != nil {
		return 0, err
	}

	if ty != TypeSyncAck {
		return 0, fmt.Errorf("expected SYNC ACK, got %v", ty)
	}

	return payload.(*SyncAckPayload).Failures, nil
}

func (c *Connection) Close() error {
	c.enc.Close()
	c.dec.Close()
	return nil
}
