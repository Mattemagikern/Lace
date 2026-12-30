package ssh

import (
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

const (
	minConnShards      = 4
	maxSessionsPerConn = 10
)

func connShards() int {
	return max(1, min(cfg.Jobs, minConnShards), (cfg.Jobs+maxSessionsPerConn-1)/maxSessionsPerConn)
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
	*endpoint
	command string

	session *ssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
}

func IsRemote(arg string) bool {
	host, _, ok := strings.Cut(arg, ":")
	return ok && !strings.Contains(host, "/")
}

func ParseDestination(input string) (remote, path string) {
	host, rest, _ := strings.Cut(input, ":")
	port, path, ok := strings.Cut(rest, ":")
	if ok && port != "" && strings.Trim(port, "0123456789") == "" {
		return host + ":" + port, path
	}
	return host, rest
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
	return &SSH{endpoint: resolve(target), command: command}
}

func (peer *SSH) Open() error {
	if peer.err != nil {
		return peer.err
	}
	shard := int(connSeq.Add(1)-1) % connShards()
	client, err := sharedClient(peer.remote, peer.cfg, peer.chain, shard)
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

	session.Stderr = os.Stderr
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
