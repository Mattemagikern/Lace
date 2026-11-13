package protocol

import (
	"fmt"
	"regexp"
)

var semver = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:[-+].*)?$`)

func Compatible(a, b string) bool {
	ma, mb := semver.FindStringSubmatch(a), semver.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return a == b
	}
	return ma[1] == mb[1] && ma[2] == mb[2]
}

func (c *Connection) Handshake(version string) error {
	if err := c.SendMessage(TypeHello, &HelloPayload{Version: version}); err != nil {
		return fmt.Errorf("send version: %w", err)
	}
	ty, payload, err := c.ReadMessage()
	if err != nil {
		return fmt.Errorf("no version reply from server, it is likely older than this client (%s): %w", version, err)
	}
	if ty != TypeHello {
		return fmt.Errorf("expected version reply, got message type %d", ty)
	}
	remote := payload.(*HelloPayload).Version
	if !Compatible(version, remote) {
		return fmt.Errorf("version mismatch: client %q, server %q", version, remote)
	}
	return nil
}

func (c *Connection) AcceptHandshake(version string) error {
	ty, payload, err := c.ReadMessage()
	if err != nil {
		return err
	}
	if ty != TypeHello {
		return fmt.Errorf("client sent message type %d before its version, it is likely older than this server (%s)", ty, version)
	}
	remote := payload.(*HelloPayload).Version
	if err := c.SendMessage(TypeHello, &HelloPayload{Version: version}); err != nil {
		return fmt.Errorf("send version: %w", err)
	}
	if !Compatible(version, remote) {
		return fmt.Errorf("version mismatch: server %q, client %q", version, remote)
	}
	return nil
}
