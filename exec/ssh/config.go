package ssh

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"golang.org/x/term"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"io/fs"

	"github.com/mattemagikern/lace/files"
	"golang.org/x/crypto/ssh"
)

type SSHConfig struct {
	HostName     string
	User         string
	Port         string
	IdentityFile []string
	ProxyJump    string
}

func parseIdentityFiles(identities []string) []ssh.AuthMethod {
	var authMethods []ssh.AuthMethod
	for _, file := range identities {
		keyPath := files.ExpandPath(file)
		key, err := os.ReadFile(keyPath)
		if err != nil {
			continue
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			continue
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}
	return authMethods
}

func defaultKeys() []ssh.AuthMethod {
	var keys []string
	_ = filepath.WalkDir(filepath.Join(os.Getenv("HOME"), ".ssh"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), "id_") && !strings.HasSuffix(d.Name(), ".pub") {
			keys = append(keys, path)
		}
		return nil
	})
	return parseIdentityFiles(keys)
}

func parseSSHConfig(sshconfig []byte) (map[string]*SSHConfig, error) {
	configs := make(map[string]*SSHConfig)
	scanner := bufio.NewScanner(bytes.NewReader(sshconfig))
	var current *SSHConfig

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(fields[0])
		value := strings.Join(fields[1:], " ")

		switch key {
		case "host":
			current = &SSHConfig{}
			for _, h := range strings.Fields(value) {
				configs[h] = current
			}
		default:
			if current == nil {
				continue
			}
			switch key {
			case "hostname":
				current.HostName = value
			case "user":
				current.User = value
			case "port":
				current.Port = value
			case "identityfile":
				current.IdentityFile = append(current.IdentityFile, files.ExpandPath(value))
			case "proxyjump":
				current.ProxyJump = value
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return configs, nil
}

func readSSHConfigFile() ([]byte, error) {
	file, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return file, nil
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

func getConfigs() (map[string]*SSHConfig, error) {
	data, err := readSSHConfigFile()
	if err != nil {
		return nil, err
	}
	configs, err := parseSSHConfig(data)
	if err != nil {
		return nil, err
	}
	return configs, nil
}

func expandHostAddress(hostAddress, port string) string {
	cfgs, err := getConfigs()
	if err != nil {
		return hostAddress
	}
	if conf, ok := cfgs[hostAddress]; ok {
		if conf.HostName != "" {
			hostAddress = conf.HostName
		}
		if port == "" {
			port = conf.Port
		}
	}
	if port == "" {
		port = "22"
	}
	return fmt.Sprintf("%s:%s", hostAddress, port)
}

type hop struct {
	remote string
	cfg    *ssh.ClientConfig
}

func proxyChain(hostAddress string) ([]hop, error) {
	configs, err := getConfigs()
	if err != nil {
		return nil, nil
	}
	conf, ok := configs[hostAddress]
	if !ok || conf.ProxyJump == "" || strings.EqualFold(conf.ProxyJump, "none") {
		return nil, nil
	}

	var hops []hop
	for _, entry := range strings.Split(conf.ProxyJump, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		user, host, port := parseSSHAddr(entry)
		remote := expandHostAddress(host, port)
		cfg, err := MakeSSHConfig(host, remote)
		if err != nil {
			return nil, err
		}
		if user != "" {
			cfg.User = user
		}
		hops = append(hops, hop{remote: remote, cfg: cfg})
	}
	return hops, nil
}

var (
	fastCiphers = []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM, ssh.CipherChaCha20Poly1305}
	fastMacs    = []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM}
)

func MakeSSHConfig(hostAddress, remote string) (*ssh.ClientConfig, error) {
	configs, err := getConfigs()
	if err != nil {
		return nil, err
	}
	algorithms := ssh.SupportedAlgorithms()
	hostKeyCB, err := verifyingHostKeyCallback()
	if err != nil {
		return nil, fmt.Errorf("host key verification setup failed: %w", err)
	}
	hostKeyAlgos := hostKeyAlgorithms(remote, algorithms.HostKeys)
	if conf, ok := configs[hostAddress]; ok {
		sshConfig := &ssh.ClientConfig{
			HostKeyAlgorithms: hostKeyAlgos,
			Config: ssh.Config{
				KeyExchanges: algorithms.KeyExchanges,
				Ciphers:      fastCiphers,
				MACs:         fastMacs,
			},
		}
		if conf.User != "" {
			sshConfig.User = conf.User
		} else {
			sshConfig.User = os.Getenv("USER")
		}

		if len(conf.IdentityFile) == 0 {
			sshConfig.Auth = defaultKeys()
		} else {
			sshConfig.Auth = parseIdentityFiles(conf.IdentityFile)
		}

		sshConfig.HostKeyCallback = hostKeyCB
		return sshConfig, nil
	}
	sshConfig := &ssh.ClientConfig{
		HostKeyCallback:   hostKeyCB,
		User:              os.Getenv("USER"),
		HostKeyAlgorithms: hostKeyAlgos,
		Config: ssh.Config{
			KeyExchanges: algorithms.KeyExchanges,
			Ciphers:      fastCiphers,
			MACs:         fastMacs,
		},
	}
	sshConfig.Auth = append(defaultKeys(), passwordAuth(sshConfig, remote))
	return sshConfig, nil
}
