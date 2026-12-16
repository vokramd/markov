package engine

import (
	"bytes"
	"context"
	"encoding/json"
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
	daemon(command("ssh-agent", "-D", "-a", l.socket), func() bool { _, err := os.Stat(l.socket); return err == nil })
	run("ssh-add", l.dir+"/client")
	l.write(t, "dispatch", fmt.Sprintf(`#!/bin/sh
cd '%s' || exit 99
echo start >> starts
test -z "$SSH_AUTH_SOCK$MARKOV_LOCAL_ONLY" || exit 98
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
AllowAgentForwarding no
X11Forwarding no
PermitTTY no
AcceptEnv LANG MARKOV_TEST
SetEnv HOME=%s
ForceCommand %s/dispatch
`, port, l.dir, name, l.dir, name, l.dir, l.dir, l.dir)
		if name == "jump" {
			cfg += fmt.Sprintf("AllowTcpForwarding local\nPermitOpen 127.0.0.1:%d\n", l.port)
		} else {
			cfg += "AllowTcpForwarding no\n"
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
	l.write(t, "no-python", "")
	ok(l.shell, map[string]any{"host": "direct", "command": "printf shell-only"}, "shell-only")
	fail(l.script, script, "python3")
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
						if id == "id05" {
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
 id05) sleep 0.4 ;;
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
			Register: "reports", IgnoreErrors: true,
		},
		{Name: "capture", Type: "capture", Params: map[string]any{"got": "{{ reports }}"}},
	}}}}
	capture := &captureExec{}
	eng, _ := newTestEngine(t, wf, map[string]executor.Executor{"ssh_shell_exec": l.shell, "capture": capture})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	start := time.Now()
	run, err := eng.Run(ctx, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	rows, err := eng.store.GetSteps(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]string{}
	for _, row := range rows {
		byKey[row.StepName] = row.OutputJSON
	}
	ids := strings.Fields(l.read("ids"))
	sort.Strings(ids)
	outputs := registeredValues(t, capture.params["got"], "reports")
	if len(ids) != 12 || len(outputs) != 12 || strings.Count(l.read("starts"), "start") != 12 {
		t.Fatal("expected exactly twelve starts and results")
	}
	var times []time.Duration
	for i, out := range outputs {
		id := fmt.Sprintf("id%02d", i)
		if ids[i] != id {
			t.Fatal("duplicate or missing start")
		}
		data := out.(map[string]any)
		stored := byKey["inspect["+id+"]"]
		if i == 5 {
			if data["failed"] != true || !strings.Contains(stored, "outcome unknown") {
				t.Fatalf("drop was not recorded: %v", data)
			}
		} else if data["stdout"] != id || !strings.Contains(stored, id) {
			t.Fatalf("mixed output for %s", id)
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
