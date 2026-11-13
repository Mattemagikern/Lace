package ssh

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mattemagikern/lace/cfg"
	"github.com/mattemagikern/lace/exec"
	"golang.org/x/crypto/ssh"
)

type sharedConn struct {
	ready  chan struct{}
	client *ssh.Client
	err    error
}

var (
	clientsMu sync.Mutex
	clients   = map[string]*sharedConn{}
	connSeq   atomic.Uint64
)

const maxConnShards = 4

func connShards() int {
	n := cfg.Jobs
	if n > maxConnShards {
		n = maxConnShards
	}
	if n < 1 {
		n = 1
	}
	return n
}

func sharedClient(remote string, cfg *ssh.ClientConfig, chain []hop, shard int) (*ssh.Client, error) {
	key := clientKey(remote, chain, shard)
	clientsMu.Lock()
	sc, ok := clients[key]
	if !ok {
		sc = &sharedConn{ready: make(chan struct{})}
		clients[key] = sc
	}
	clientsMu.Unlock()
	if !ok {
		sc.client, sc.err = dialChain(remote, cfg, chain)
		if sc.err != nil {
			clientsMu.Lock()
			delete(clients, key)
			clientsMu.Unlock()
		}
		close(sc.ready)
	}
	<-sc.ready
	return sc.client, sc.err
}

func clientKey(remote string, chain []hop, shard int) string {
	key := strconv.Itoa(shard) + "|" + remote
	for _, h := range chain {
		key = h.remote + "|" + key
	}
	return key
}

func dialChain(remote string, cfg *ssh.ClientConfig, chain []hop) (*ssh.Client, error) {
	if len(chain) == 0 {
		return ssh.Dial("tcp", remote, cfg)
	}

	client, err := ssh.Dial("tcp", chain[0].remote, chain[0].cfg)
	if err != nil {
		return nil, err
	}

	hops := make([]hop, 0, len(chain))
	hops = append(hops, chain[1:]...)
	hops = append(hops, hop{remote: remote, cfg: cfg})
	for _, h := range hops {
		conn, err := client.Dial("tcp", h.remote)
		if err != nil {
			return nil, err
		}
		ncc, chans, reqs, err := ssh.NewClientConn(conn, h.remote, h.cfg)
		if err != nil {
			conn.Close()
			return nil, err
		}
		client = ssh.NewClient(ncc, chans, reqs)
	}
	return client, nil
}

type SSH struct {
	remote  string
	command string
	ssh_cfg *ssh.ClientConfig
	chain   []hop
	err     error

	session *ssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
}

func ParseDestination(input string) (string, string) {
	idx := strings.LastIndex(input, ":")
	if idx == -1 {
		return input, ""
	}
	remote := input[:idx]
	path := input[idx+1:]
	return remote, path
}

func parseSSHAddr(input string) (user, host, port string) {
	if i := strings.Index(input, "@"); i != -1 {
		user = input[:i]
		input = input[i+1:]
	}

	parts := strings.Split(input, ":")
	switch len(parts) {
	case 1:
		host = parts[0]
	case 2:
		host = parts[0]
		port = parts[1]
	default:
		host = parts[0]
		port = parts[1]
	}

	return
}

func NewPipe(target string, command string) exec.Pipe {
	user, hostAddress, port := parseSSHAddr(target)
	remote := expandHostAddress(hostAddress, port)
	cfg, err := MakeSSHConfig(hostAddress, remote)
	if err == nil && user != "" {
		cfg.User = user
	}

	chain, chainErr := proxyChain(hostAddress)
	return &SSH{
		ssh_cfg: cfg,
		remote:  remote,
		command: command,
		chain:   chain,
		err:     errors.Join(err, chainErr),
	}
}

func (peer *SSH) Open() error {
	if peer.err != nil {
		return peer.err
	}
	shard := int(connSeq.Add(1)-1) % connShards()
	client, err := sharedClient(peer.remote, peer.ssh_cfg, peer.chain, shard)
	if err != nil {
		return err
	}

	session, err := client.NewSession()
	if err != nil {
		return err
	}

	// Get pipes to remote stdin/stdout/stderr
	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return err
	}

	peer.session = session
	peer.stdin = stdin
	peer.stdout = stdout

	if cfg.Verbose {
		stderr, err := session.StderrPipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to get stderr pipe:", err)
			return err
		}
		go func() {
			io.Copy(os.Stderr, stderr)
		}()
	}

	return session.Start(peer.command)
}

func (peer *SSH) Close() error {
	peer.stdin.Close()
	peer.session.Wait()
	return nil
}

func (peer *SSH) Read(p []byte) (n int, err error) {
	return peer.stdout.Read(p)
}

func (peer *SSH) Write(p []byte) (n int, err error) {
	return peer.stdin.Write(p)
}
