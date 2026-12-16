// Package sshstep defines the SSH parameter contract shared by parsing and dispatch.
package sshstep

import (
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	Shell  = "ssh_shell_exec"
	Script = "ssh_script_exec"
)

func IsSSH(base string) bool { return base == Shell || base == Script }

var (
	hostName   = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
	userName   = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*[$]?$`)
	executable = regexp.MustCompile(`^[a-zA-Z0-9_./+][a-zA-Z0-9_./+-]*$`)
	envName    = regexp.MustCompile(`^(LANG|LC_[A-Z_]+|MARKOV_[A-Z0-9_]+)$`)
)

func ValidHost(s string) bool { return hostName.MatchString(s) || net.ParseIP(s) != nil }

func template(s string) bool { return strings.Contains(s, "{{") || strings.Contains(s, "{%") }

func validText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

func validInput(v any) bool {
	switch x := v.(type) {
	case string:
		return validText(x)
	case []any:
		for _, y := range x {
			if !validInput(y) {
				return false
			}
		}
	case map[string]any:
		for k, y := range x {
			if !validText(k) || !validInput(y) {
				return false
			}
		}
	case []string:
		for _, s := range x {
			if !validText(s) {
				return false
			}
		}
	case map[string]string:
		for k, s := range x {
			if !validText(k) || !validText(s) {
				return false
			}
		}
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
	default:
		return false
	}
	return true
}

// Validate runs before template rendering and again on the exact values to send.
// Only data fields may be templated. Never turn item data into code or routing.
func Validate(base string, params map[string]any, rendered bool) error {
	bad := func(k string) error { return fmt.Errorf("%s: invalid or missing %s", base, k) }
	if _, ok := params["host"]; !ok {
		return bad("host")
	}
	_, hasArgs := params["args"]
	if base == Shell {
		if _, ok := params["command"]; !ok {
			return bad("command")
		}
	} else {
		if _, ok := params["interpreter"]; !ok {
			return bad("interpreter")
		}
		_, c := params["content"]
		_, f := params["path"]
		if c == f {
			return fmt.Errorf("%s: exactly one of content or path is required", base)
		}
	}
	for k, v := range params {
		s, isString := v.(string)
		if isString && !validText(s) {
			return bad(k)
		}
		switch k {
		case "host":
			if !ValidHost(s) {
				return bad(k)
			}
		case "user":
			if !userName.MatchString(s) {
				return bad(k)
			}
		case "port", "connect_timeout_seconds", "command_timeout_seconds":
			n, ok := v.(int)
			if !ok || n < 1 || n > map[string]int{"port": 65535, "connect_timeout_seconds": 30, "command_timeout_seconds": 300}[k] {
				return bad(k)
			}
		case "chdir":
			if !strings.HasPrefix(s, "/") || template(s) {
				return bad(k)
			}
		case "command":
			if base != Shell || strings.TrimSpace(s) == "" || template(s) || hasArgs && !executable.MatchString(s) {
				return bad(k)
			}
		case "interpreter":
			if base != Script || !executable.MatchString(s) {
				return bad(k)
			}
		case "path":
			if base != Script || !filepath.IsLocal(s) || template(s) {
				return bad(k)
			}
		case "content":
			if base != Script || !isString || template(s) {
				return bad(k)
			}
		case "live_output":
			if _, ok := v.(bool); !ok {
				return bad(k)
			}
		case "env":
			switch m := v.(type) {
			case map[string]any:
				for name, val := range m {
					str, ok := val.(string)
					if !ok || !envName.MatchString(name) || !validText(str) {
						return bad(k)
					}
				}
			case map[string]string:
				for name, str := range m {
					if !envName.MatchString(name) || !validText(str) {
						return bad(k)
					}
				}
			default:
				return bad(k)
			}
		case "args":
			if !rendered && template(s) {
				continue
			}
			switch a := v.(type) {
			case []any:
				for _, arg := range a {
					switch arg.(type) {
					case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
					default:
						return bad(k)
					}
				}
			case []string:
			default:
				return bad(k)
			}
			if !validInput(v) {
				return bad(k)
			}
		case "stdin":
			if !validInput(v) {
				return bad(k)
			}
		case "identity_file", "known_hosts":
			return fmt.Errorf("%s: %s override is not permitted by caller policy", base, k)
		default:
			return fmt.Errorf("%s: unsupported parameter", base)
		}
	}
	return nil
}
