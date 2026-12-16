package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vokramd/markov/pkg/executor"
	"github.com/vokramd/markov/pkg/outputlimit"
	"github.com/vokramd/markov/pkg/parser"
	"github.com/vokramd/markov/pkg/state"
)

type sshLab struct {
	dir, login, socket string
	port               int
	shell, script      *executor.SSHExec
}

func (l *sshLab) write(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(data), 0700); err != nil {
		t.Fatal(err)
	}
}
func (l *sshLab) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(l.dir, name))
	return string(b)
}

func listener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func startLab(t *testing.T) *sshLab {
	t.Helper()
	if os.Getenv("MARKOV_TEST_SSH") != "1" {
		t.Skip("set MARKOV_TEST_SSH=1 for disposable OpenSSH fixtures")
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	l := &sshLab{dir: t.TempDir(), login: me.Username, shell: executor.NewSSHShellExec(), script: executor.NewSSHScriptExec()}
	l.socket = l.dir + "/agent"
	t.Setenv("HOME", l.dir)
	t.Setenv("SSH_AUTH_SOCK", l.socket)
	t.Setenv("SSH_AGENT_PID", "")
	t.Setenv("MARKOV_LOCAL_ONLY", "local-canary")
	command := func(bin string, args ...string) *exec.Cmd {
		c := exec.Command(bin, args...)
		c.Dir = l.dir
		c.Env = []string{"HOME=" + l.dir, "PATH=/usr/bin:/usr/sbin:/bin", "SSH_AUTH_SOCK=" + l.socket}
		return c
	}
	run := func(bin string, args ...string) {
		if err := command(bin, args...).Run(); err != nil {
			t.Fatalf("%s: %v", bin, err)
		}
	}
	daemon := func(c *exec.Cmd, ready func() bool) {
		var diag bytes.Buffer
		c.Stderr = &diag
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		for range 200 {
			if ready() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		c.Process.Kill()
		c.Wait()
		t.Fatalf("fixture did not start: %s", diag.String())
	}
	for _, key := range []string{"client", "target", "jump"} {
		run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	}
	run("ssh-keygen", "-q", "-t", "ecdsa", "-N", "", "-f", "other")
	run("ssh-keygen", "-q", "-k", "-f", "revoked.krl", "target.pub")
	daemon(command("ssh-agent", "-D", "-a", l.socket), func() bool { _, err := os.Stat(l.socket); return err == nil })
	run("ssh-add", l.dir+"/client")
	l.write(t, "dispatch", fmt.Sprintf(`#!/bin/sh
cd '%s' || exit 99
echo start >> starts
if test -S "$SSH_AUTH_SOCK"; then echo agent >> canaries; fi
if test -n "$MARKOV_LOCAL_ONLY"; then echo env >> canaries; fi
if test -f diagnostics; then cat diagnostics >&2; fi
case "$SSH_ORIGINAL_COMMAND" in
 *env-canary*|*input-canary*|*source-canary*) exit 97 ;;
 python3*) echo bootstrap >> requests ;;
 *) printf '%%s\n' "$SSH_ORIGINAL_COMMAND" >> requests ;;
esac
if test -f no-python; then PATH=/nonexistent; export PATH; fi
exec /bin/sh -c "$SSH_ORIGINAL_COMMAND"
`, l.dir))
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Fatal(err)
	}
	server := func(name string) int {
		ln := listener(t)
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		cfg := fmt.Sprintf(`ListenAddress 127.0.0.1
Port %d
HostKey %s/%s
PidFile %s/%s.pid
AuthorizedKeysFile %s/client.pub
StrictModes no
AuthenticationMethods publickey
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
PermitUserRC no
AllowAgentForwarding yes
X11Forwarding no
PermitTTY no
AcceptEnv LANG MARKOV_TEST MARKOV_LOCAL_ONLY
SetEnv HOME=%s
ForceCommand %s/dispatch
`, port, l.dir, name, l.dir, name, l.dir, l.dir, l.dir)
		if name == "jump" {
			cfg += fmt.Sprintf("AllowTcpForwarding local\nPermitOpen 127.0.0.1:%d\n", l.port)
		} else {
			cfg += "AllowTcpForwarding no\nHostKey " + l.dir + "/other\n"
		}
		l.write(t, name+".conf", cfg)
		daemon(command(sshd, "-D", "-e", "-f", l.dir+"/"+name+".conf"), func() bool {
			c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
			if err != nil {
				return false
			}
			c.Close()
			return true
		})
		return port
	}
	l.port = server("target")
	jump := server("jump")
	l.write(t, "pins", fmt.Sprintf("[127.0.0.1]:%d %s[127.0.0.1]:%d %s", l.port, l.read("target.pub"), jump, l.read("jump.pub")))
	l.write(t, "config", fmt.Sprintf(`Host via
 ProxyJump relay
Host relay
 Port %d
Host *
 HostName 127.0.0.1
 Port %d
 User %s
 IdentityFile %s/client.pub
 IdentitiesOnly yes
 UserKnownHostsFile %s/pins
 GlobalKnownHostsFile none
`, jump, l.port, l.login, l.dir, l.dir))
	l.shell.ConfigFile = l.dir + "/config"
	l.script.ConfigFile = l.shell.ConfigFile
	return l
}

func TestSSHLoopback(t *testing.T) {
	l := startLab(t)
	ctx := t.Context()
	shell := map[string]any{"host": "via", "command": "printf", "args": []any{"%s", "two words", "'$(false); *", "-n"}}
	script := map[string]any{"host": "via", "interpreter": "python3", "content": "import os, sys\nassert 'SSH_AUTH_SOCK' not in os.environ\nprint(sys.stdin.read(), os.environ['MARKOV_TEST'],sys.argv[1])", "args": []any{"a ' b"}, "env": map[string]any{"MARKOV_TEST": "ok"}, "stdin": map[string]any{"format": "short"}}
	fail := func(e *executor.SSHExec, p map[string]any, reason string) {
		t.Helper()
		res, err := e.Execute(ctx, p)
		if res != nil || err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %s, got %v", reason, err)
		}
	}
	ok := func(e *executor.SSHExec, p map[string]any, want string) {
		t.Helper()
		res, err := e.Execute(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if res.Output["stdout"] != want {
			t.Fatal("unexpected remote output")
		}
	}
	pins := l.read("pins")
	for _, key := range []string{"target.pub", "jump.pub"} {
		l.write(t, "pins", strings.ReplaceAll(pins, l.read(key), l.read("client.pub")))
		fail(l.shell, shell, "host key")
		fail(l.script, script, "host key")
	}
	l.write(t, "pins", strings.SplitN(pins, "\n", 2)[1])
	fail(l.script, script, "host key")
	l.write(t, "pins", pins)
	t.Setenv("SSH_AUTH_SOCK", l.dir+"/missing")
	fail(l.shell, shell, "identity")
	fail(l.script, script, "identity")
	t.Setenv("SSH_AUTH_SOCK", l.socket)
	fail(l.shell, map[string]any{"host": "direct", "command": "true", "env": map[string]any{"MARKOV_REJECT": "x"}}, "environment")
	if l.read("starts") != "" {
		t.Fatal("preflight failure started a command")
	}
	ok(l.shell, shell, "two words'$(false); *-n")
	if strings.Contains(l.read("requests"), "python") || !strings.Contains(l.read("requests"), "printf") {
		t.Fatal("unexpected direct exec request")
	}
	ok(l.script, script, "{\"format\":\"short\"} ok a ' b\n")
	ok(l.shell, map[string]any{"host": "127.0.0.1", "user": l.login, "port": l.port, "command": `printf %s "$MARKOV_TEST"; cat`, "env": map[string]string{"MARKOV_TEST": "ok"}, "stdin": "payload"}, "okpayload")
	dir := l.dir + "/two ' words"
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ok(l.shell, map[string]any{"host": "direct", "chdir": dir, "command": "pwd"}, dir+"\n")
	ok(l.script, map[string]any{"host": "direct", "chdir": dir, "interpreter": "sh", "content": "pwd"}, dir+"\n")
	res, err := l.shell.Execute(ctx, map[string]any{"host": "direct", "chdir": l.dir + "/missing '", "command": "echo bad; echo worse"})
	if err == nil || res == nil || res.Output["stdout"] != "" {
		t.Fatal("cwd failure did not prevent command")
	}
	for _, e := range []*executor.SSHExec{l.shell, l.script} {
		for _, code := range []int{0, 7, 255} {
			body := fmt.Sprintf("printf 'a\\n'; printf b >&2; printf c; exit %d", code)
			p := map[string]any{"host": "direct", "live_output": true}
			if e == l.shell {
				p["command"] = body
			} else {
				p["interpreter"] = "sh"
				p["content"] = body
			}
			var mu sync.Mutex
			count := 0
			progress := executor.WithProgress(ctx, func(_ string, _ map[string]any) { mu.Lock(); count++; mu.Unlock() })
			res, err := e.Execute(outputlimit.WithLimit(progress, 4), p)
			if (err == nil) != (code == 0) || res == nil || res.Output["exit_code"] != code || res.Output["stdout"] != "a\nc" || res.Output["stderr"] != "b" || count != 3 {
				t.Fatalf("exit %d: %v, progress %d", code, err, count)
			}
			res, err = e.Execute(outputlimit.WithLimit(ctx, 3), p)
			if _, over := outputlimit.As(err); !over || res != nil {
				t.Fatalf("cap: %v", err)
			}
		}
	}
	fail(l.script, map[string]any{"host": "direct", "interpreter": "missing-interpreter", "content": "pass"}, "interpreter")
	fail(l.script, map[string]any{"host": "direct", "chdir": l.dir + "/missing", "interpreter": "sh", "content": "echo bad > " + l.dir + "/ran"}, "directory")
	if l.read("ran") != "" {
		t.Fatal("script ran despite missing chdir")
	}
	l.write(t, "no-python", "")
	ok(l.shell, map[string]any{"host": "direct", "command": "printf shell-only"}, "shell-only")
	res, err = l.script.Execute(ctx, script)
	if err == nil || !strings.Contains(err.Error(), "python3") || res == nil || !strings.Contains(res.Output["stderr"].(string), "python3") {
		t.Fatalf("missing Python diagnostics: %v", err)
	}
}

// Relay raw TCP to the target. Each server-side script records its peer port,
// letting the test break exactly one channel after the exec request.
func TestSSHKeyedFanout(t *testing.T) {
	l := startLab(t)
	ln := listener(t)
	port := ln.Addr().(*net.TCPAddr).Port
	l.write(t, "pins", l.read("pins")+fmt.Sprintf("[127.0.0.1]:%d %s", port, l.read("target.pub")))
	samples := make(chan time.Duration, 12)
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				start := time.Now()
				defer client.Close()
				server, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", l.port))
				if err != nil {
					return
				}
				defer server.Close()
				go io.Copy(client, server)
				closed := make(chan struct{})
				go func() { defer close(closed); io.Copy(server, client) }()
				file := fmt.Sprintf("peer-%d", server.LocalAddr().(*net.TCPAddr).Port)
				for time.Since(start) < 5*time.Second {
					if id := strings.TrimSpace(l.read(file)); id != "" {
						samples <- time.Since(start)
						if id == "id11" {
							return
						}
						// Wait for the SSH client to close after receiving the status.
						<-closed
						return
					}
					time.Sleep(time.Millisecond)
				}
			}()
		}
	}()
	l.write(t, "report", `#!/bin/sh
id="$1"
set -- $SSH_CONNECTION
echo "$id" >> ids
echo "$id" > "peer-$2"
case "$id" in
 id00) sleep 0.2 ;;
 id11) sleep 0.4 ;;
esac
printf %s "$id"
`)
	var items []any
	for i := range 12 {
		items = append(items, map[string]any{"id": fmt.Sprintf("id%02d", i)})
	}
	wf := &parser.WorkflowFile{Entrypoint: "main", Vars: map[string]any{"items": items}, Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{
		{
			Name: "inspect", Type: "ssh_shell_exec",
			Params:  map[string]any{"host": "direct", "port": port, "command": l.dir + "/report", "args": []any{"{{ item.id }}"}},
			ForEach: "items", ForEachKey: "id", As: "item", Concurrency: 2,
			Register: "reports", IgnoreErrors: true, FailedWhen: "result.exit_code == 0 and result.stdout == 'unexpected'",
		},
	}, Always: []parser.Step{
		{Name: "capture", Type: "capture", Params: map[string]any{"got": "{{ reports }}"}},
	}}}}
	capture := &captureExec{}
	eng, _ := newTestEngine(t, wf, map[string]executor.Executor{"ssh_shell_exec": l.shell, "capture": capture})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	start := time.Now()
	run, err := eng.Run(ctx, "main", nil)
	if !errors.Is(err, executor.ErrSSHOutcomeUnknown) {
		t.Fatalf("lost unknown fan-out error: %v", err)
	}
	elapsed := time.Since(start)
	rows, err := eng.store.GetSteps(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]string{}
	for _, row := range rows {
		if row.StepName == "inspect[id11]" {
			if row.Status != state.StepFailed || !strings.Contains(row.Error, "outcome unknown") || row.OutputJSON != "" {
				t.Fatal("drop not recorded as failure")
			}
		}
		byKey[row.StepName] = row.OutputJSON
	}
	ids := strings.Fields(l.read("ids"))
	sort.Strings(ids)
	outputs := registeredValues(t, capture.params["got"], "reports")
	if _, ok := byKey["inspect[id11]"]; !ok || len(ids) != 12 || len(outputs) != 11 || len(byKey) != 13 || strings.Count(l.read("starts"), "start") != 12 {
		t.Fatal("expected twelve starts and one failed result")
	}
	var times []time.Duration
	for i := range 12 {
		id := fmt.Sprintf("id%02d", i)
		if ids[i] != id {
			t.Fatal("duplicate or missing start")
		}
		if i != 11 {
			data := outputs[i].(map[string]any)
			if data["stdout"] != id || !strings.Contains(byKey["inspect["+id+"]"], id) {
				t.Fatalf("mixed output for %s", id)
			}
		}
		select {
		case d := <-samples:
			times = append(times, d)
		case <-ctx.Done():
			t.Fatal("missing start sample")
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	t.Logf("12 fresh connections, concurrency 2, TCP accept to remote start (includes shell and polling): median %v, max %v, total %v", (times[5]+times[6])/2, times[11], elapsed)
}

func TestSSHDeadlines(t *testing.T) {
	l := startLab(t)
	for _, drop := range []bool{true, false} {
		ln := listener(t)
		l.write(t, "pins", l.read("pins")+fmt.Sprintf("[127.0.0.1]:%d %s", ln.Addr().(*net.TCPAddr).Port, l.read("target.pub")))
		go func() {
			c, err := ln.Accept()
			if err == nil {
				if !drop {
					time.Sleep(1500 * time.Millisecond)
				}
				c.Close()
			}
		}()
		before := time.Now()
		res, err := l.shell.Execute(t.Context(), map[string]any{"host": "direct", "port": ln.Addr().(*net.TCPAddr).Port, "connect_timeout_seconds": 1, "command": "true"})
		if err == nil || res != nil || l.read("starts") != "" || time.Since(before) > 1400*time.Millisecond {
			t.Fatalf("pre-start drop=%v: %v", drop, err)
		}
		if !drop && !strings.Contains(err.Error(), "deadline") {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	res, err := l.shell.Execute(ctx, map[string]any{"host": "direct", "command": "sleep 2", "command_timeout_seconds": 5})
	if res != nil || err == nil || !strings.Contains(err.Error(), "outcome unknown") || l.read("starts") != "start\n" {
		t.Fatalf("parent cancellation: %v", err)
	}
	res, err = l.script.Execute(t.Context(), map[string]any{"host": "direct", "command_timeout_seconds": 1, "interpreter": "sh", "content": `echo "$0" > temp-path
(sleep 1.5; touch survived) &
wait`})
	if res != nil || err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("child deadline: %v", err)
	}
	time.Sleep(850 * time.Millisecond)
	path := strings.TrimSpace(l.read("temp-path"))
	if _, err := os.Stat(path); path == "" || !os.IsNotExist(err) {
		t.Fatal("temporary script not cleaned up")
	}
	if _, err := os.Stat(l.dir + "/survived"); !os.IsNotExist(err) {
		t.Fatal("child group survived")
	}
	if l.read("starts") != "start\nstart\n" {
		t.Fatal("unexpected replay")
	}
}

func TestSSHFileExposure(t *testing.T) {
	l := startLab(t)
	l.write(t, "check.py", `import os, sys
# source-canary
assert sys.stdin.read() == "input-canary"
assert os.environ["MARKOV_TEST"] == "env-canary"
assert "MARKOV_LOCAL_ONLY" not in os.environ
assert os.stat(__file__).st_mode & 0o777 == 0o600
assert os.stat(os.path.dirname(__file__)).st_mode & 0o777 == 0o700
print("clean")
`)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	for _, mode := range []string{"path", "content"} {
		p := map[string]any{"host": "direct", "interpreter": "python3", "stdin": "input-canary", "env": map[string]any{"MARKOV_TEST": "env-canary"}, "live_output": true, mode: "check.py"}
		if mode == "content" {
			p[mode] = l.read("check.py")
		}
		wf := &parser.WorkflowFile{ScriptDir: l.dir, Entrypoint: "main", Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{{Name: "probe", Type: "ssh_script_exec", Params: p, Register: "report"}, {Name: "verify", Type: "assert", That: []string{"report.exit_code == 0"}}}}}}
		eng, cb := newTestEngine(t, wf, map[string]executor.Executor{"ssh_script_exec": l.script})
		eng.Verbose = true
		run, err := eng.Run(t.Context(), "main", nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := eng.store.GetSteps(t.Context(), run)
		if err != nil {
			t.Fatal(err)
		}
		state, err := eng.store.GetRun(t.Context(), run)
		if err != nil {
			t.Fatal(err)
		}
		cb.mu.Lock()
		data, err := json.Marshal([]any{cb.all, rows, state, logs.String()})
		cb.mu.Unlock()
		if err != nil || bytes.Contains(data, []byte("canary")) || bytes.Contains(data, []byte("step_progress")) {
			t.Fatal("sensitive input or progress in events, logs or state")
		}
	}
}

func TestSSHNoForwarding(t *testing.T) {
	l := startLab(t)
	ctx := t.Context()
	for _, e := range []*executor.SSHExec{l.shell, l.script} {
		p := map[string]any{"host": "direct"}
		if e == l.shell {
			p["command"] = "true"
		} else {
			p["interpreter"] = "sh"
			p["content"] = "true"
		}
		if _, err := e.Execute(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if l.read("canaries") != "" {
		t.Fatal("forwarded agent or local environment")
	}
	// Positive control: the target permits both requests, and the recorder
	// must detect them when an isolated client explicitly sends them.
	c := exec.CommandContext(ctx, "ssh", "-F", l.shell.ConfigFile, "-T", "-A", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oSendEnv=MARKOV_LOCAL_ONLY", "direct", "true")
	c.Env = []string{"HOME=" + l.dir, "SSH_AUTH_SOCK=" + l.socket, "MARKOV_LOCAL_ONLY=control", "PATH=/usr/bin:/bin"}
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if l.read("canaries") != "agent\nenv\n" {
		t.Fatal("fixture failed to detect positive control")
	}
}

func TestSSHHostPolicy(t *testing.T) {
	l := startLab(t)
	cfg := l.read("config")
	pins := l.read("pins")
	// Force selection of the second server key and a nonstandard alias port.
	l.write(t, "config", "Host direct\n HostKeyAlias pinned\n"+cfg)
	l.write(t, "pins", fmt.Sprintf("[pinned]:%d %s", l.port, l.read("other.pub")))
	p := map[string]any{"host": "direct", "command": "true"}
	if _, err := l.shell.Execute(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	l.write(t, "pins", "pinned "+l.read("other.pub"))
	if _, err := l.shell.Execute(t.Context(), p); err == nil {
		t.Fatal("default-port pin accepted")
	}
	l.write(t, "pins", pins)
	p["host"] = "via"
	for _, file := range []string{"target.pub", "jump.pub", "revoked.krl", "missing"} {
		l.write(t, "config", "RevokedHostKeys "+l.dir+"/"+file+"\n"+cfg)
		if _, err := l.shell.Execute(t.Context(), p); err == nil || !strings.Contains(err.Error(), "revocation") {
			t.Fatalf("revocation %s: %v", file, err)
		}
	}
	if l.read("starts") != "start\n" {
		t.Fatal("unexpected command start")
	}
	l.write(t, "config", "RevokedHostKeys "+l.dir+"/other.pub\n"+cfg)
	if _, err := l.shell.Execute(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

func TestSSHInputAndDiagnostics(t *testing.T) {
	l := startLab(t)
	// More than the channel window, so the writer cannot finish before exit.
	for _, code := range []int{0, 7} {
		res, err := l.shell.Execute(t.Context(), map[string]any{"host": "direct", "command": fmt.Sprintf("printf done; exit %d", code), "stdin": strings.Repeat("x", 8<<20)})
		if (err == nil) != (code == 0) || res == nil || res.Output["exit_code"] != code || res.Output["stdout"] != "done" {
			t.Fatalf("early stdin close with status %d: %v", code, err)
		}
	}
	p := map[string]any{"host": "direct", "interpreter": "sh", "content": "printf a; printf b >&2"}
	l.write(t, "diagnostics", "diag")
	res, err := l.script.Execute(outputlimit.WithLimit(t.Context(), 6), p)
	if err != nil || res.Output["stderr"] != "bdiag" {
		t.Fatalf("bootstrap stderr: %v", err)
	}
	if _, err = l.script.Execute(outputlimit.WithLimit(t.Context(), 5), p); !errors.Is(err, executor.ErrSSHOutcomeUnknown) {
		t.Fatalf("combined cap: %v", err)
	}
	l.write(t, "diagnostics", strings.Repeat("x", 65537))
	if _, err = l.script.Execute(t.Context(), p); err == nil || !strings.Contains(err.Error(), "diagnostic limit") {
		t.Fatalf("diagnostic cap: %v", err)
	}
}

func TestSSHScriptDisconnect(t *testing.T) {
	l := startLab(t)
	ln := listener(t)
	port := ln.Addr().(*net.TCPAddr).Port
	l.write(t, "pins", fmt.Sprintf("[127.0.0.1]:%d %s", port, l.read("target.pub")))
	go func() {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		server, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", l.port))
		if err != nil {
			return
		}
		defer server.Close()
		go io.Copy(server, client)
		go io.Copy(client, server)
		for range 3000 {
			if l.read("script-start") != "" {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	p := map[string]any{"host": "direct", "port": port, "interpreter": "sh", "content": "printf partial; echo started >> script-start; sleep 1"}
	wf := &parser.WorkflowFile{Entrypoint: "main", Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{{
		Name: "probe", Type: "ssh_script_exec", Params: p, FailedWhen: "result.exit_code == 0", IgnoreErrors: true,
	}}}}}
	eng, _ := newTestEngine(t, wf, map[string]executor.Executor{"ssh_script_exec": l.script})
	run, err := eng.Run(t.Context(), "main", nil)
	if !errors.Is(err, executor.ErrSSHOutcomeUnknown) || l.read("script-start") != "started\n" || l.read("starts") != "start\n" {
		t.Fatalf("script disconnect: %v", err)
	}
	row, err := eng.store.GetStep(t.Context(), run, "main", "probe")
	if err != nil || row == nil || row.Status != state.StepFailed || row.OutputJSON != "" {
		t.Fatal("lost script reported as completed or partial")
	}
}
