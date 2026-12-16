package executor

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

//go:embed ssh_bootstrap.py
var sshBootstrap string

type sshScriptDir struct{}

// WithSSHScriptDir binds the workflow's trusted scripts directory outside YAML.
func WithSSHScriptDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, sshScriptDir{}, dir)
}

func quoteSSH(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func shellCommand(params map[string]any, args []string) string {
	cmd := params["command"].(string)
	if _, ok := params["args"]; ok {
		// exec forces external executable lookup even for names like eval.
		var b strings.Builder
		b.WriteString("exec ")
		b.WriteString(quoteSSH(cmd))
		for _, arg := range args {
			b.WriteByte(' ')
			b.WriteString(quoteSSH(arg))
		}
		cmd = b.String()
	}
	if dir, ok := params["chdir"].(string); ok {
		cmd = "cd " + quoteSSH(dir) + " || exit 1\n" + cmd
	}
	return cmd
}

const maxPayload = 1 << 20

func scriptEnvelope(ctx context.Context, params map[string]any, args []string, env map[string]string, stdin string, timeout int) ([]byte, error) {
	if args == nil {
		args = []string{}
	}
	if env == nil {
		env = map[string]string{}
	}
	meta, err := json.Marshal(map[string]any{"interpreter": params["interpreter"], "args": args, "env": env, "cwd": params["chdir"], "timeout": timeout})
	if err != nil || len(meta) > 65536 || len(stdin) > maxPayload {
		return nil, errors.New("SSH script metadata or stdin too large")
	}
	source, _ := params["content"].(string)
	if path, ok := params["path"].(string); ok {
		file, err := resolveScriptPath(path, map[string]any{"_script_dir": ctx.Value(sshScriptDir{})})
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("SSH script must be a regular file")
		}
		f, err := os.Open(file)
		if err != nil {
			return nil, errors.New("cannot open SSH script")
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxPayload+1))
		if err != nil {
			return nil, errors.New("cannot read SSH script")
		}
		source = string(data)
	}
	if len(source) > maxPayload || strings.ContainsRune(source, 0) {
		return nil, errors.New("invalid or oversized SSH script")
	}
	b := []byte("MKV1")
	for _, n := range []int{len(meta), len(source), len(stdin)} {
		b = binary.BigEndian.AppendUint32(b, uint32(n))
	}
	b = append(b, meta...)
	b = append(b, source...)
	return append(b, stdin...), nil
}

var errFrames = errors.New("invalid or incomplete SSH script response")

// A final frame is mandatory and must be followed by EOF and a clean SSH exit.
// Bound even the overhead of many tiny frames independently of max_output.
func readFrames(r io.Reader, out, diag io.Writer) (int, error) {
	var header [5]byte
	var data [32768]byte
	for overhead := 0; overhead < 1<<20; overhead += 5 {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return -1, errFrames
		}
		n := binary.BigEndian.Uint32(header[1:])
		if n == 0 || n > 32768 {
			return -1, errFrames
		}
		b := data[:n]
		if _, err := io.ReadFull(r, b); err != nil {
			return -1, errFrames
		}
		w := out
		switch header[0] {
		case 'D':
			w = diag
		case 'O':
		case 'X', 'E':
			var extra [1]byte
			if _, err := io.ReadFull(r, extra[:]); err != io.EOF {
				return -1, errFrames
			}
			if header[0] == 'E' {
				for _, msg := range []string{"invalid envelope", "child timeout", "interpreter or directory unavailable", "bootstrap failed"} {
					if bytes.Equal(b, []byte(msg)) {
						return -1, errors.New("SSH script: " + msg)
					}
				}
				return -1, errFrames
			}
			if n != 4 {
				return -1, errFrames
			}
			code := int(int32(binary.BigEndian.Uint32(b)))
			if code < -127 || code > 255 {
				return -1, errFrames
			}
			return code, nil
		default:
			return -1, errFrames
		}
		if _, err := w.Write(b); err != nil {
			return -1, err
		}
	}
	return -1, errFrames
}
