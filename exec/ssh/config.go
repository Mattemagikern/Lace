package ssh

import (
	"errors"
	"fmt"
	"net"
	"os"
	osexec "os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mattemagikern/lace/files"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/term"
)

const dialTimeout = 10 * time.Second

var (
	fastCiphers = []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM, ssh.CipherChaCha20Poly1305}
	fastMacs    = []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM}
)

var agentSigners = sync.OnceValue(func() []ssh.Signer {
	conn, err := net.Dial("unix", os.Getenv("SSH_AUTH_SOCK"))
	if err != nil {
		return nil
	}
	signers, _ := agent.NewClient(conn).Signers()
	return signers
})

func publicKeyAuth(identities []string) ssh.AuthMethod {
	var signers []ssh.Signer
	for _, file := range identities {
		key, err := os.ReadFile(files.ExpandPath(file))
		if err != nil {
			continue
		}
		if signer, err := ssh.ParsePrivateKey(key); err == nil {
			signers = append(signers, signer)
		}
	}
	return ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		return slices.Concat(signers, agentSigners()), nil
	})
}

var (
	promptMu  sync.Mutex
	passwords = map[string]string{}
)

func passwordAuth(cfg *ssh.ClientConfig, remote string) ssh.AuthMethod {
	return ssh.PasswordCallback(func() (string, error) {
		promptMu.Lock()
		defer promptMu.Unlock()
		key := cfg.User + "@" + remote
		if pw, ok := passwords[key]; ok {
			return pw, nil
		}
		fmt.Fprintf(os.Stderr, "%s's password: ", key)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if len(b) == 0 {
			return "", errors.New("empty password")
		}
		pw := string(b)
		clear(b)
		passwords[key] = pw
		return pw, nil
	})
}

type options map[string][]string

func (o options) get(key string) string {
	if len(o[key]) == 0 {
		return ""
	}
	return o[key][0]
}

func sshOptions(user, host, port string) (options, error) {
	args := []string{"-G"}
	if port != "" {
		args = append(args, "-p", port)
	}
	if user != "" {
		args = append(args, "-l", user)
	}
	out, err := osexec.Command("ssh", append(args, "--", host)...).Output()
	if err != nil {
		var exit *osexec.ExitError
		if errors.As(err, &exit) {
			err = errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("ssh -G %s: %w", host, err)
	}
	opts := options{}
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			opts[key] = append(opts[key], value)
		}
	}
	return opts, nil
}

type hop struct {
	remote string
	cfg    *ssh.ClientConfig
}

func resolveHop(target string) (hop, options, error) {
	opts, err := sshOptions(parseSSHAddr(target))
	if err != nil {
		return hop{}, nil, err
	}
	hostKeyCB, err := verifyingHostKeyCallback()
	if err != nil {
		return hop{}, nil, fmt.Errorf("host key verification setup failed: %w", err)
	}
	algorithms := ssh.SupportedAlgorithms()
	remote := net.JoinHostPort(opts.get("hostname"), opts.get("port"))
	cfg := &ssh.ClientConfig{
		User:              opts.get("user"),
		Auth:              []ssh.AuthMethod{publicKeyAuth(opts["identityfile"])},
		HostKeyCallback:   hostKeyCB,
		HostKeyAlgorithms: hostKeyAlgorithms(remote, algorithms.HostKeys),
		Timeout:           dialTimeout,
		Config: ssh.Config{
			KeyExchanges: algorithms.KeyExchanges,
			Ciphers:      fastCiphers,
			MACs:         fastMacs,
		},
	}
	if opts.get("passwordauthentication") != "no" && opts.get("batchmode") != "yes" {
		cfg.Auth = append(cfg.Auth, passwordAuth(cfg, remote))
	}
	return hop{remote, cfg}, opts, nil
}

type endpoint struct {
	hop
	chain []hop
	err   error
}

var (
	endpointsMu sync.Mutex
	endpoints   = map[string]*endpoint{}
)

func resolve(target string) *endpoint {
	endpointsMu.Lock()
	defer endpointsMu.Unlock()
	if e, ok := endpoints[target]; ok {
		return e
	}
	e := &endpoint{}
	endpoints[target] = e

	var opts options
	e.hop, opts, e.err = resolveHop(target)
	jump := opts.get("proxyjump")
	if jump == "" || strings.EqualFold(jump, "none") {
		return e
	}
	for _, entry := range strings.Split(jump, ",") {
		h, _, err := resolveHop(strings.TrimSpace(entry))
		if err != nil {
			e.err = err
			break
		}
		e.chain = append(e.chain, h)
	}
	return e
}
