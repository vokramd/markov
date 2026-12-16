package executor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHEnvelope(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for bootstrap test")
	}
	p := map[string]any{"interpreter": "sh", "content": "cat; exit 255"}
	valid, err := scriptEnvelope(t.Context(), p, nil, nil, "a\nb", 2)
	if err != nil {
		t.Fatal(err)
	}
	run := func(b []byte) (string, int, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), py, "-I", "-c", sshBootstrap)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		cmd.Stdin = bytes.NewReader(b)
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		code, err := readFrames(bytes.NewReader(data), &out, io.Discard)
		return out.String(), code, err
	}
	if out, code, err := run(valid); err != nil || code != 255 || out != "a\nb" {
		t.Fatalf("round trip: %d %v", code, err)
	}
	// Keep the channel open beyond the child budget to exercise the
	// bootstrap timer independently of the client's earlier disconnect.
	timed, err := scriptEnvelope(t.Context(), map[string]any{"interpreter": "sh", "content": "exec sleep 3"}, nil, nil, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = run(timed); err == nil || !strings.Contains(err.Error(), "child timeout") {
		t.Fatalf("remote timer: %v", err)
	}
	bad := [][]byte{valid[:2], valid[:len(valid)-1], append(bytes.Clone(valid), 0), append([]byte("MKV2"), valid[4:]...)}
	for _, offset := range []int{4, 8, 12} {
		b := bytes.Clone(valid)
		binary.BigEndian.PutUint32(b[offset:], 0xffffffff)
		bad = append(bad, b)
	}
	for i, b := range bad {
		if _, _, err := run(b); err == nil || !strings.Contains(err.Error(), "invalid envelope") {
			t.Errorf("bad envelope %d accepted", i)
		}
	}
	for _, s := range []string{"", "O\x00\x00\x00\x01x", "X\x00\x00\x00\x04\x00\x00\x00\x00!", "D\xff\xff\xff\xff", "E\x00\x00\x00\x01x"} {
		if _, err := readFrames(strings.NewReader(s), io.Discard, io.Discard); !errors.Is(err, errFrames) {
			t.Fatal("accepted invalid response")
		}
	}
}

func TestSSHScriptBoundsAndContainment(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("pass"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	ctx := WithSSHScriptDir(t.Context(), dir)
	for _, p := range []map[string]any{
		{"path": "link"}, {"path": target}, {"path": "../outside"}, {"content": strings.Repeat("x", maxPayload+1)},
	} {
		if _, err := scriptEnvelope(ctx, p, nil, nil, "", 40); err == nil {
			t.Fatal("unsafe source accepted")
		}
	}
	p := map[string]any{"content": "pass"}
	if _, err := scriptEnvelope(ctx, p, []string{strings.Repeat("x", 65536)}, nil, "", 40); err == nil {
		t.Fatal("metadata overflow")
	}
	if _, err := scriptEnvelope(ctx, p, nil, nil, strings.Repeat("x", maxPayload+1), 40); err == nil {
		t.Fatal("stdin overflow")
	}
}

func TestSSHLocalCompatibility(t *testing.T) {
	// Even if a workflow has SSH-related params, local steps use their own path.
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "missing"))
	for _, e := range []Executor{NewShellExec(), NewScriptExec()} {
		res, err := e.Execute(t.Context(), map[string]any{"command": "printf local", "interpreter": "sh", "content": "printf local", "host": "example.invalid"})
		if err != nil || res.Output["stdout"] != "local" {
			t.Fatalf("local: %v", err)
		}
	}
}
