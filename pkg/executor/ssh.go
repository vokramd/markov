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

// ErrSSHOutcomeUnknown means a request may have run without a confirmed
// result. The engine must preserve this error through failure overrides.
var ErrSSHOutcomeUnknown = errors.New("outcome unknown")

type SSHExec struct {
	base string
	// ConfigFile is an operator-supplied OpenSSH config. Empty uses SSH defaults.
	ConfigFile string
}

func NewSSHShellExec() *SSHExec  { return &SSHExec{base: sshstep.Shell} }
func NewSSHScriptExec() *SSHExec { return &SSHExec{base: sshstep.Script} }

func seconds(params map[string]any, k string, def int) int {
	if n, ok := params[k].(int); ok {
		return n
	}
	return def
}

func (e *SSHExec) Execute(ctx context.Context, params map[string]any) (*Result, error) {
	if err := sshstep.Validate(e.base, params, true); err != nil {
		return nil, err
	}
	script := e.base == sshstep.Script
	args, _ := stringSliceParam(params, "args")
	env, _ := stringMapParam(params["env"])
	stdin := ""
	if params["stdin"] != nil {
		var err error
		stdin, err = stdinText(params["stdin"])
		if err != nil {
			return nil, errors.New("invalid SSH stdin")
		}
	}
	timeout := seconds(params, "command_timeout_seconds", 40)
	var command string
	var input io.Reader
	if script {
		data, err := scriptEnvelope(ctx, params, args, env, stdin, timeout)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(data)
		command = "python3 -I -c " + quoteSSH(sshBootstrap)
	} else {
		input = bytes.NewBufferString(stdin)
		command = shellCommand(params, args)
	}
	dest := endpoint{host: params["host"].(string)}
	dest.user, _ = params["user"].(string)
	if port, ok := params["port"].(int); ok {
		dest.port = strconv.Itoa(port)
	}
	setup, cancel := context.WithTimeout(ctx, time.Duration(seconds(params, "connect_timeout_seconds", 8))*time.Second)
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
	// Session.Wait otherwise returns a stdin copy error even after the
	// server sent exit-status 0. A command may legitimately ignore its input.
	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return nil, errors.New("SSH stdin unavailable")
	}
	live, _ := params["live_output"].(bool)
	// Input and environment may be sensitive even without a secret declaration.
	live = live && params["stdin"] == nil && len(env) == 0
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
	var bootstrap bytes.Buffer
	diagnostics := outputlimit.NewCounter(64 << 10)
	if script {
		frames, err = session.StdoutPipe()
		if err != nil {
			return nil, errors.New("SSH stdout unavailable")
		}
		session.Stderr = diagnostics.Writer(counter.Writer(&bootstrap, "stderr", abort), "bootstrap diagnostics", abort)
	} else {
		session.Stdout = out
		session.Stderr = diag
	}
	if run.Err() != nil {
		return nil, run.Err()
	}
	if err = session.Start(command); err != nil {
		if run.Err() != nil {
			return nil, fmt.Errorf("SSH submission: %w: %w", ErrSSHOutcomeUnknown, run.Err())
		}
		return nil, fmt.Errorf("SSH submission failed; %w", ErrSSHOutcomeUnknown)
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		_, _ = io.Copy(stdinPipe, input)
		_ = stdinPipe.Close()
	}()
	code := 0
	var protocolErr error
	if script {
		code, protocolErr = readFrames(frames, out, diag)
		if errors.Is(protocolErr, errFrames) {
			abort()
		}
	}
	err = session.Wait()
	<-sent
	if lim := counter.Err(); lim != nil {
		return nil, fmt.Errorf("%s: %w: %w", e.base, ErrSSHOutcomeUnknown, lim)
	}
	if run.Err() != nil {
		return nil, fmt.Errorf("SSH command: %w: %w", ErrSSHOutcomeUnknown, run.Err())
	}
	if diagnostics.Err() != nil {
		return nil, fmt.Errorf("SSH bootstrap diagnostic limit exceeded; %w: %w", ErrSSHOutcomeUnknown, diagnostics.Err())
	}
	// Bootstrap stderr is outside the framed stream. Keep it separate
	// during concurrent reads and never stream it as child progress.
	var diagnostic *Result
	if bootstrap.Len() != 0 {
		diagnostic = &Result{Output: map[string]any{"stderr": bootstrap.String()}}
		stderr.Write(bootstrap.Bytes())
	}
	if err != nil {
		var exit *ssh.ExitError
		if !errors.As(err, &exit) || exit.Signal() != "" {
			return diagnostic, fmt.Errorf("SSH channel lost; %w", ErrSSHOutcomeUnknown)
		}
		if script {
			if exit.ExitStatus() == 127 {
				return diagnostic, errors.New("SSH bootstrap requires python3")
			}
			return diagnostic, fmt.Errorf("SSH bootstrap failed; %w", ErrSSHOutcomeUnknown)
		}
		code = exit.ExitStatus()
	}
	if errors.Is(protocolErr, errFrames) {
		return diagnostic, fmt.Errorf("SSH protocol failure; %w", ErrSSHOutcomeUnknown)
	}
	if protocolErr != nil {
		return diagnostic, protocolErr
	}
	result := &Result{Output: map[string]any{"stdout": stdout.String(), "stderr": stderr.String(), "exit_code": code}}
	if code != 0 {
		return result, fmt.Errorf("%s: remote exit %d", e.base, code)
	}
	return result, nil
}
