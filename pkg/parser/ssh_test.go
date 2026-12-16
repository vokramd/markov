package parser

import (
	"fmt"
	"testing"
)

func TestSSHValidation(t *testing.T) {
	parse := func(base, params string) error {
		_, err := Parse([]byte(fmt.Sprintf(`entrypoint: main
workflows:
  - name: main
    steps:
      - name: remote
        type: %s
        params: {%s}
`, base, params)))
		return err
	}
	for _, params := range []string{"host: cache, command: trueish", "host: '::1', command: printf, args: [false, 1, 'two words']", "host: a.b, user: builder, port: 65535, command: date"} {
		if err := parse("ssh_shell_exec", params); err != nil {
			t.Fatal(err)
		}
	}
	for _, params := range []string{"command: date", "host: cache", "host: cache, command: ' '", "host: cache, command: 'echo unsafe', args: []", "host: cache, command: '{{ item }}'"} {
		if parse("ssh_shell_exec", params) == nil {
			t.Errorf("accepted %s", params)
		}
	}
	for _, host := range []string{"''", "'-oProxyCommand=x'", "'user@host'", "'host:22'", "'ssh://host'", "'two words'", "'x;id'", "'{{ item.host }}'", "'x|sh'", "'x$y'", "\"x\\ny\""} {
		if parse("ssh_shell_exec", "command: date, host: "+host) == nil {
			t.Errorf("accepted host %s", host)
		}
	}
	for _, bad := range []string{"destination: {}", "profile: x", "connection: ssh", "pwd: /", "password: x", "proxy_command: x", "proxy_jump: x", "ssh_options: []", "forward_agent: true", "agent_socket: x", "strict_host_key_checking: false", "known_hosts: /tmp/pins", "identity_file: /tmp/key", "_script_dir: /", "user: -o", "user: foo@bar", "user: '{{ item }}'", "port: 0", "port: 65536", "port: '22'", "port: 22.0", "connect_timeout_seconds: 31", "command_timeout_seconds: 301", "command_timeout_seconds: -1", "args: [null]", "args: [{}]", "args: text", "args: [\"a\\0b\"]", "stdin: {x: \"a\\0b\"}", "env: {LANG: 1}", "env: {PATH: x}", "env: {SSH_AUTH_SOCK: x}", "env: {LD_PRELOAD: x}", "env: {PYTHONPATH: x}", "env: {A-B: x}", "chdir: relative", "live_output: 'true'", "interpreter: sh", "content: test"} {
		if parse("ssh_shell_exec", "host: test, command: printf, "+bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, bad := range []string{"content: x", "interpreter: sh", "interpreter: sh, content: x, path: x", "interpreter: 'sh -c', content: x", "interpreter: sh, path: ../escape", "interpreter: sh, path: /tmp/x", "interpreter: sh, content: '{{ item }}'", "interpreter: sh, content: x, command: x"} {
		if parse("ssh_script_exec", "host: test, "+bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
