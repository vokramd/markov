package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	pinlookup "github.com/skeema/knownhosts"
	"github.com/vokramd/markov/pkg/internal/sshstep"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type endpoint struct {
	host, user, port string
}

// Use OpenSSH only as the operator's config resolver. Native channels give us
// replies to env requests and an exit-status independent of client errors.
func (e *SSHExec) config(ctx context.Context, d endpoint) (map[string]string, error) {
	args := []string{"-G", "-T", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oForwardAgent=no", "-oForwardX11=no", "-oClearAllForwardings=yes"}
	if e.ConfigFile != "" {
		args = append(args, "-F", e.ConfigFile)
	}
	if d.user != "" {
		args = append(args, "-l", d.user)
	}
	if d.port != "" {
		args = append(args, "-p", d.port)
	}
	cmd := exec.CommandContext(ctx, "ssh", append(args, "--", d.host)...)
	var out bytes.Buffer
	cmd.Stdout = &boundedConfig{buf: &out}
	if cmd.Run() != nil {
		return nil, errors.New("cannot resolve trusted SSH configuration")
	}
	cfg := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(line, " ")
		if k == "identityfile" && cfg[k] != "" {
			v = cfg[k] + "\n" + v
		}
		cfg[k] = v
	}
	port, err := strconv.Atoi(cfg["port"])
	if err != nil || port < 1 || port > 65535 || !sshstep.ValidHost(cfg["hostname"]) || cfg["user"] == "" || cfg["proxycommand"] != "" || cfg["knownhostscommand"] != "" {
		return nil, errors.New("invalid or unsupported SSH endpoint configuration")
	}
	return cfg, nil
}

type boundedConfig struct{ buf *bytes.Buffer }

func (w *boundedConfig) Write(b []byte) (int, error) {
	if w.buf.Len()+len(b) > 256<<10 {
		return 0, errors.New("SSH configuration too large")
	}
	return w.buf.Write(b)
}

func sshPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

func pins(ctx context.Context, cfg map[string]string) (ssh.HostKeyCallback, []string, error) {
	var files []string
	for _, path := range strings.Fields(cfg["userknownhostsfile"] + " " + cfg["globalknownhostsfile"]) {
		if path == "none" {
			continue
		}
		path = sshPath(path)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		}
		files = append(files, path)
	}
	check, err := knownhosts.New(files...)
	if err != nil || len(files) == 0 {
		return nil, nil, errors.New("SSH known_hosts unavailable")
	}
	host := cfg["hostname"]
	if alias := cfg["hostkeyalias"]; alias != "" {
		host = alias
	}
	addr := net.JoinHostPort(host, cfg["port"])
	// Use the same strict lookup for negotiation and verification, including
	// hashed names. Keep configured certificate algorithms for CA pins.
	preferred := pinlookup.HostKeyAlgorithms(check, addr)
	if len(preferred) == 0 {
		return nil, nil, errors.New("SSH host key unknown")
	}
	var algos []string
	for _, algo := range strings.Split(cfg["hostkeyalgorithms"], ",") {
		if slices.Contains(preferred, algo) || strings.HasSuffix(algo, "-cert-v01@openssh.com") {
			algos = append(algos, algo)
		}
	}
	if len(algos) == 0 {
		return nil, nil, errors.New("SSH host key unknown or no permitted algorithm")
	}
	return func(_ string, remote net.Addr, key ssh.PublicKey) error {
		if check(addr, remote, key) != nil {
			return errors.New("SSH host key unknown or changed")
		}
		if file := cfg["revokedhostkeys"]; file != "" && file != "none" {
			return checkRevocation(ctx, sshPath(file), key)
		}
		return nil
	}, algos, nil
}

// RevokedHostKeys may be a plain public key list or an OpenSSH KRL. Fail
// closed on unreadable files, invalid data or a failed KRL query.
func checkRevocation(ctx context.Context, path string, key ssh.PublicKey) error {
	invalid := errors.New("SSH host key revoked or revocation check failed")
	f, err := os.Open(path)
	if err != nil {
		return invalid
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	if header, _ := reader.Peek(8); string(header) == "SSHKRL\n\x00" {
		cmd := exec.CommandContext(ctx, "ssh-keygen", "-Q", "-f", path, "/dev/stdin")
		cmd.Stdin = bytes.NewReader(ssh.MarshalAuthorizedKey(key))
		if cmd.Run() != nil {
			return invalid
		}
		return nil
	}
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		revoked, _, _, _, err := ssh.ParseAuthorizedKey(line)
		if err != nil || bytes.Equal(revoked.Marshal(), key.Marshal()) {
			return invalid
		}
		if cert, ok := key.(*ssh.Certificate); ok && (bytes.Equal(revoked.Marshal(), cert.Key.Marshal()) || bytes.Equal(revoked.Marshal(), cert.SignatureKey.Marshal())) {
			return invalid
		}
	}
	if scanner.Err() != nil {
		return invalid
	}
	return nil
}

// Prefer matching agent keys, including encrypted files whose public half is
// available. IdentitiesOnly excludes any other agent signers.
func signers(ctx context.Context, cfg map[string]string) ([]ssh.Signer, func()) {
	var pool, selected []ssh.Signer
	closeAgent := func() {}
	socket := cfg["identityagent"]
	if socket == "" || socket == "SSH_AUTH_SOCK" {
		socket = os.Getenv("SSH_AUTH_SOCK")
	}
	if socket != "" && socket != "none" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sshPath(socket))
		if err == nil {
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			closeAgent = func() { stop(); conn.Close() }
			pool, _ = agent.NewClient(conn).Signers()
		}
	}
	for _, file := range strings.Split(cfg["identityfile"], "\n") {
		if file == "none" || file == "" {
			continue
		}
		path := sshPath(file)
		data, _ := os.ReadFile(path + ".pub")
		pub, _, _, _, _ := ssh.ParseAuthorizedKey(data)
		var local ssh.Signer
		if pub == nil || len(pool) == 0 {
			local, pub = readIdentity(path)
		}
		if pub == nil {
			continue
		}
		var match ssh.Signer
		for i, s := range pool {
			if bytes.Equal(s.PublicKey().Marshal(), pub.Marshal()) {
				match = s
				pool = append(pool[:i], pool[i+1:]...)
				break
			}
		}
		if match == nil {
			if local == nil {
				local, _ = readIdentity(path)
			}
			match = local
		}
		if match != nil {
			selected = append(selected, match)
		}
	}
	if cfg["identitiesonly"] != "yes" {
		selected = append(selected, pool...)
	}
	return selected, closeAgent
}

func readIdentity(path string) (ssh.Signer, ssh.PublicKey) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
		return nil, pub
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0077 != 0 {
		return nil, nil
	}
	s, err := ssh.ParsePrivateKey(data)
	if err == nil {
		return s, s.PublicKey()
	}
	var encrypted *ssh.PassphraseMissingError
	if errors.As(err, &encrypted) {
		return nil, encrypted.PublicKey
	}
	return nil, nil
}

// Keep the underlying socket so a deadline can interrupt even a blocked
// handshake or channel write inside the jump connection.
type route struct {
	socket net.Conn
	stop   func() bool
}

func (r *route) close() {
	if r.socket != nil {
		r.stop()
		r.socket.Close()
	}
}

func (e *SSHExec) connect(ctx context.Context, r *route, d endpoint, depth int) (*ssh.Client, error) {
	if depth > 4 {
		return nil, errors.New("SSH jump chain too deep")
	}
	cfg, err := e.config(ctx, d)
	if err != nil {
		return nil, err
	}
	check, algorithms, err := pins(ctx, cfg)
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(cfg["hostname"], cfg["port"])
	var conn net.Conn
	if jump := cfg["proxyjump"]; jump != "" && jump != "none" {
		u, err := url.Parse("ssh://" + jump)
		if err != nil || !sshstep.ValidHost(u.Hostname()) || u.Path != "" || strings.Contains(jump, ",") {
			return nil, errors.New("unsupported ProxyJump route")
		}
		relay, err := e.connect(ctx, r, endpoint{u.Hostname(), u.User.Username(), u.Port()}, depth+1)
		if err != nil {
			return nil, fmt.Errorf("SSH jump: %w", err)
		}
		conn, err = relay.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, errors.New("SSH jump relay failed")
		}
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, errors.New("SSH connection failed")
		}
		r.socket = conn
		r.stop = context.AfterFunc(ctx, func() { conn.Close() })
	}
	keys, done := signers(ctx, cfg)
	defer done()
	if len(keys) == 0 {
		return nil, errors.New("SSH authentication: no usable identity")
	}
	var pinErr error
	cc := &ssh.ClientConfig{HostKeyAlgorithms: algorithms, User: cfg["user"], Auth: []ssh.AuthMethod{ssh.PublicKeys(keys...)}, HostKeyCallback: func(a string, b net.Addr, k ssh.PublicKey) error {
		pinErr = check(a, b, k)
		return pinErr
	}}
	c, ch, req, err := ssh.NewClientConn(conn, addr, cc)
	if err != nil {
		if pinErr != nil {
			return nil, pinErr
		}
		return nil, errors.New("SSH handshake or public key authentication failed")
	}
	return ssh.NewClient(c, ch, req), nil
}
