package engine

import (
	"testing"

	"github.com/vokramd/markov/pkg/executor"
	"github.com/vokramd/markov/pkg/parser"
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
