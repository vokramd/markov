package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/vokramd/markov/pkg/executor"
	"github.com/vokramd/markov/pkg/parser"
	"github.com/vokramd/markov/pkg/state"
)

func TestSSHRenderedValidation(t *testing.T) {
	for _, p := range []map[string]any{
		{"args": "{{ obj }}"}, {"args": []any{"{{ token }}"}}, {"env": map[string]any{"LANG": "{{ obj }}"}}, {"args": []any{"{{ obj }}"}}, {"host": "{{ alias }}"},
	} {
		if _, ok := p["host"]; !ok {
			p["host"] = "test"
		}
		p["command"] = "printf"
		wf := &parser.WorkflowFile{Entrypoint: "main", Vars: map[string]any{"alias": "test", "obj": map[string]any{"key": "v"}, "token": "argument-canary"}, Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{{Name: "probe", Type: "ssh_shell_exec", Params: p}}}}}
		capture := &captureExec{}
		eng, _ := newTestEngine(t, wf, map[string]executor.Executor{"ssh_shell_exec": capture})
		if _, err := eng.Run(t.Context(), "main", nil); err == nil || capture.params != nil {
			t.Fatal("invalid rendered value dispatched")
		}
	}
}

func TestSSHShortSecretsNeverDispatched(t *testing.T) {
	for _, base := range []string{"ssh_shell_exec", "ssh_script_exec"} {
		for _, arg := range []string{"{{ token }}", "--value={{ code }}", "{{ nested.value }}", "{{ pin }}"} {
			p := map[string]any{"host": "example.invalid", "args": []any{arg}}
			if base == "ssh_shell_exec" {
				p["command"] = "printf"
			} else {
				p["interpreter"] = "sh"
				p["content"] = "true"
			}
			wf := &parser.WorkflowFile{
				Entrypoint: "main", Secrets: []string{"code", "nested", "pin"},
				Vars:      map[string]any{"token": "abc123", "code": "Z", "nested": map[string]any{"value": "xyz"}, "pin": 456},
				Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{{Name: "probe", Type: base, Params: p}}}},
			}
			capture := &captureExec{}
			eng, _ := newTestEngine(t, wf, map[string]executor.Executor{base: capture})
			if _, err := eng.Run(t.Context(), "main", nil); err == nil || !strings.Contains(err.Error(), "secret in SSH argument") || capture.params != nil {
				t.Fatalf("%s dispatched a short secret", base)
			}
		}
	}
}

func TestSSHUnknownCannotBeOverridden(t *testing.T) {
	for _, mode := range []string{"failed_when", "ignore", "both", "child", "foreach", "repeat"} {
		t.Run(mode, func(t *testing.T) {
			step := parser.Step{Name: "probe", Type: "ssh_shell_exec", Params: map[string]any{"host": "test", "command": "true"}, IgnoreErrors: mode != "failed_when"}
			if mode != "ignore" {
				step.FailedWhen = "result.exit_code == 0"
			}
			wf := &parser.WorkflowFile{Entrypoint: "main", Vars: map[string]any{"items": []any{"a"}}, Workflows: []parser.Workflow{{Name: "main", Steps: []parser.Step{step}}}}
			if mode == "child" || mode == "foreach" || mode == "repeat" {
				wf.Workflows = append(wf.Workflows, parser.Workflow{Name: "child", Steps: []parser.Step{step}})
				call := parser.Step{Name: "call", Workflow: "child", IgnoreErrors: true}
				if mode == "foreach" {
					call.ForEach = "items"
					call.As = "item"
				}
				if mode == "repeat" {
					call.Repeat = &parser.Repeat{Max: 1, Until: "true"}
				}
				wf.Workflows[0].Steps = []parser.Step{call}
			}
			eng, _ := newTestEngine(t, wf, map[string]executor.Executor{step.Type: &mockExec{err: executor.ErrSSHOutcomeUnknown}})
			run, err := eng.Run(t.Context(), "main", nil)
			if !errors.Is(err, executor.ErrSSHOutcomeUnknown) {
				t.Fatalf("unknown outcome lost: %v", err)
			}
			if len(wf.Workflows) == 1 {
				row, err := eng.store.GetStep(t.Context(), run, "main", "probe")
				if err != nil || row == nil || row.Status != state.StepFailed {
					t.Fatal("step did not fail")
				}
			}
		})
	}
}
