package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/vokramd/markov/pkg/internal/sshstep"
	"github.com/vokramd/markov/pkg/outputlimit"
	"golang.org/x/crypto/ssh"
)

type SSHExec struct {
	base string
	// ConfigFile is an operator-supplied OpenSSH config. Empty uses SSH defaults.
	ConfigFile string
}

func NewSSHShellExec() *SSHExec  { return &SSHExec{base: sshstep.Shell} }
func NewSSHScriptExec() *SSHExec { return &SSHExec{base: sshstep.Script} }

func seconds(p map[string]any, k string, def int) int {
	if n, ok := p[k].(int); ok {
		return n
	}
	return def
}

func (e *SSHExec) Execute(ctx context.Context, p map[string]any) (*Result, error) {
	if err := sshstep.Validate(e.base, p, true); err != nil {
		return nil, err
	}
	script := e.base == sshstep.Script
	args, _ := stringSliceParam(p, "args")
	env, _ := stringMapParam(p["env"])
	stdin := ""
	if p["stdin"] != nil {
		var err error
		stdin, err = stdinText(p["stdin"])
		if err != nil {
			return nil, errors.New("invalid SSH stdin")
		}
	}
	timeout := seconds(p, "command_timeout_seconds", 40)
	var command string
	var input io.Reader
	if script {
		data, err := scriptEnvelope(ctx, p, args, env, stdin, timeout)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(data)
		command = "python3 -I -c " + quoteSSH(sshBootstrap)
	} else {
		input = bytes.NewBufferString(stdin)
		command = shellCommand(p, args)
	}
	dest := endpoint{host: p["host"].(string)}
	dest.user, _ = p["user"].(string)
	if port, ok := p["port"].(int); ok {
		dest.port = strconv.Itoa(port)
	}
	setup, cancel := context.WithTimeout(ctx, time.Duration(seconds(p, "connect_timeout_seconds", 8))*time.Second)
	defer cancel()
	var r route
	defer r.close()
	client, err := e.connect(setup, &r, dest, 0)
	if setup.Err() != nil {
		return nil, fmt.Errorf("SSH connect: %w", setup.Err())
	}
	if err != nil {
		return nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		if setup.Err() != nil {
			return nil, fmt.Errorf("SSH session: %w", setup.Err())
		}
		return nil, errors.New("SSH session unavailable")
	}
	if !script {
		for k, v := range env {
			if session.Setenv(k, v) != nil {
				if setup.Err() != nil {
					return nil, fmt.Errorf("SSH environment: %w", setup.Err())
				}
				return nil, errors.New("SSH environment request rejected")
			}
		}
	}
	run, stop := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer stop()
	if !r.stop() || setup.Err() != nil {
		return nil, errors.New("SSH setup deadline exceeded")
	}
	cancel()
	r.stop = context.AfterFunc(run, func() { r.socket.Close() })
	session.Stdin = input
	live, _ := p["live_output"].(bool)
	// Input and environment may be sensitive even without a secret declaration.
	live = live && p["stdin"] == nil && len(env) == 0
	counter := outputlimit.NewCounter(outputlimit.Limit(ctx))
	var stdout, stderr bytes.Buffer
	abort := func() { r.socket.Close() }
	var out, diag io.Writer = counter.Writer(&stdout, "stdout", abort), counter.Writer(&stderr, "stderr", abort)
	if live {
		a, b := newProgressLines(ctx, "stdout"), newProgressLines(ctx, "stderr")
		defer a.Flush()
		defer b.Flush()
		out = io.MultiWriter(out, a)
		diag = io.MultiWriter(diag, b)
	}
	var frames io.Reader
	diagnostics := outputlimit.NewCounter(64 << 10)
	if script {
		frames, err = session.StdoutPipe()
		if err != nil {
			return nil, errors.New("SSH stdout unavailable")
		}
		session.Stderr = diagnostics.Writer(io.Discard, "bootstrap diagnostics", abort)
	} else {
		session.Stdout = out
		session.Stderr = diag
	}
	if run.Err() != nil {
		return nil, run.Err()
	}
	if err = session.Start(command); err != nil {
		if run.Err() != nil {
			return nil, fmt.Errorf("SSH submission: outcome unknown: %w", run.Err())
		}
		return nil, errors.New("SSH submission failed; outcome unknown")
	}
	code := 0
	var protocolErr error
	if script {
		code, protocolErr = readFrames(frames, out, diag)
		if errors.Is(protocolErr, errFrames) {
			abort()
		}
	}
	err = session.Wait()
	if lim := counter.Err(); lim != nil {
		return nil, fmt.Errorf("%s: outcome unknown: %w", e.base, lim)
	}
	if run.Err() != nil {
		return nil, fmt.Errorf("SSH command: outcome unknown: %w", run.Err())
	}
	if diagnostics.Err() != nil {
		return nil, errors.New("SSH bootstrap diagnostic limit exceeded; outcome unknown")
	}
	if err != nil {
		var exit *ssh.ExitError
		if !errors.As(err, &exit) || exit.Signal() != "" {
			return nil, errors.New("SSH channel lost; outcome unknown")
		}
		if script {
			if exit.ExitStatus() == 127 {
				return nil, errors.New("SSH bootstrap requires python3")
			}
			return nil, errors.New("SSH bootstrap failed; outcome unknown")
		}
		code = exit.ExitStatus()
	}
	if errors.Is(protocolErr, errFrames) {
		return nil, errors.New("SSH protocol failure; outcome unknown")
	}
	if protocolErr != nil {
		return nil, protocolErr
	}
	result := &Result{Output: map[string]any{"stdout": stdout.String(), "stderr": stderr.String(), "exit_code": code}}
	if code != 0 {
		return result, fmt.Errorf("%s: remote exit %d", e.base, code)
	}
	return result, nil
}
