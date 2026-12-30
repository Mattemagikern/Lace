package protocol

import (
	"io"
	"testing"
)

type duplex struct {
	io.Reader
	io.WriteCloser
}

func (duplex) Open() error { return nil }

func connPair() (*Connection, *Connection) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return NewConnection(duplex{ar, aw}), NewConnection(duplex{br, bw})
}

func TestHandshake(t *testing.T) {
	client, server := connPair()
	res := make(chan error, 1)
	go func() { res <- server.AcceptHandshake("new-build") }()
	if err := client.Handshake("old-build"); err != nil {
		t.Fatal(err)
	}
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

func TestHandshakeProtocolMismatch(t *testing.T) {
	client, server := connPair()
	go func() {
		server.ReadMessage()
		server.SendMessage(TypeHello, &HelloPayload{Protocol: Version + 1})
	}()
	if err := client.Handshake("build"); err == nil {
		t.Fatal("expected protocol mismatch")
	}
}
