package osexec

import (
	"io"
	"os"
	"os/exec"
	"strings"

	myexec "github.com/mattemagikern/lace/exec"
)

type LocalExec struct {
	command string
	cmd     *exec.Cmd

	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func NewPipe(_, command string) myexec.Pipe {
	return &LocalExec{
		command: command,
	}
}

func (peer *LocalExec) Open() error {
	parts := strings.Fields(peer.command)
	self, err := os.Executable()
	if err != nil {
		self = parts[0]
	}
	peer.cmd = exec.Command(self, parts[1:]...)
	peer.cmd.Stderr = os.Stderr
	peer.stdin, err = peer.cmd.StdinPipe()
	if err != nil {
		return err
	}

	peer.stdout, err = peer.cmd.StdoutPipe()
	if err != nil {
		return err
	}
	return peer.cmd.Start()
}

func (peer *LocalExec) Read(p []byte) (n int, err error) {
	return peer.stdout.Read(p)
}

func (peer *LocalExec) Write(p []byte) (n int, err error) {
	return peer.stdin.Write(p)
}

func (peer *LocalExec) Close() error {
	peer.stdin.Close()
	return peer.cmd.Wait()
}
