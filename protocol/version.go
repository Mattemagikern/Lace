package protocol

import "fmt"

const Version = 1

func (c *Connection) sendHello(build string) error {
	if err := c.SendMessage(TypeHello, &HelloPayload{Protocol: Version, Build: build}); err != nil {
		return fmt.Errorf("send version: %w", err)
	}
	return nil
}

func checkHello(payload any, build string) error {
	remote := payload.(*HelloPayload)
	if remote.Protocol != Version {
		return fmt.Errorf("protocol mismatch: local %d (build %q), remote %d (build %q), reinstall the older side",
			Version, build, remote.Protocol, remote.Build)
	}
	return nil
}

func (c *Connection) Handshake(build string) error {
	if err := c.sendHello(build); err != nil {
		return err
	}
	ty, payload, err := c.ReadMessage()
	if err != nil {
		return fmt.Errorf("no reply from the remote lace, check that it is installed and on the remote PATH: %w", err)
	}
	if ty != TypeHello {
		return fmt.Errorf("expected version reply, got message type %d", ty)
	}
	return checkHello(payload, build)
}

func (c *Connection) AcceptHandshake(build string) error {
	ty, payload, err := c.ReadMessage()
	if err != nil {
		return err
	}
	if ty != TypeHello {
		return fmt.Errorf("client sent message type %d before its version, it is likely older than this server (%s)", ty, build)
	}
	if err := c.sendHello(build); err != nil {
		return err
	}
	return checkHello(payload, build)
}
