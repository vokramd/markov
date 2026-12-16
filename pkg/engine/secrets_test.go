package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vokramd/markov/pkg/callback"
	"github.com/vokramd/markov/pkg/executor"
	"github.com/vokramd/markov/pkg/parser"
	"github.com/vokramd/markov/pkg/state"
)

const (
	adminToken  = "ghp_admin_secret_value"
	githubToken = "ghp_bot_secret_value_1"
	mintedToken = "ghp_minted_secret_value"
)

// echoExec returns its rendered params as its output, so a test can see what a step was given.
type echoExec struct{ fail *bool }

func (e echoExec) Execute(ctx context.Context, params map[string]any) (*executor.Result, error) {
	if e.fail != nil && *e.fail {
		return &executor.Result{Output: params}, errors.New("request to " + params["url"].(string) + " failed")
	}
	return &executor.Result{Output: params}, nil
}

const secretsWorkflow = `
entrypoint: main
secrets: [ADMIN]
vars:
  ADMIN: ` + adminToken + `
  GITHUB_TOKEN: ` + githubToken + `
  GITHUB_USER: markov-bot
workflows:
  - name: main
    steps:
      - name: mint
        type: http_request
        register: mint
        secret: [token]
      - name: facts
        type: set_fact
        secret: true
        vars:
          auth_header: "token {{ GITHUB_TOKEN }}"
      - name: use
        type: shell_exec
        params:
          url: "https://github.local/user?t={{ mint.token }}&admin={{ ADMIN }}&user={{ GITHUB_USER }}"
`

func TestSecretsAreMaskedInEventsAndLogs(t *testing.T) {
	file, err := parser.Parse([]byte(secretsWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	eng, cb := newTestEngine(t, file, map[string]executor.Executor{
		"http_request": &mockExec{output: map[string]any{"token": mintedToken, "login": "markov-bot"}},
		"shell_exec":   echoExec{},
	})
	eng.Verbose = true
	var logs bytes.Buffer
	log.SetOutput(eng.Secrets().Writer(&logs))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	runID, err := eng.Run(context.Background(), "main", nil)
	if err != nil {
		t.Fatal(err)
	}

	events := eventsJSON(t, cb)
	for _, s := range []string{adminToken, githubToken, mintedToken} {
		if strings.Contains(events, s) {
			t.Errorf("events contain %q", s)
		}
		if strings.Contains(logs.String(), s) {
			t.Errorf("log contains %q", s)
		}
	}
	for _, want := range []string{"<secret:ADMIN>", "<secret:GITHUB_TOKEN>", "<secret:mint.token>", "markov-bot"} {
		if !strings.Contains(events, want) {
			t.Errorf("events have no %s", want)
		}
	}

	// The steps were given the real values; only what was written out is masked.
	steps, err := eng.store.GetSteps(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		var out map[string]any
		json.Unmarshal([]byte(s.OutputJSON), &out)
		if s.StepName == "use" && !strings.Contains(fmt.Sprint(out["url"]), "t="+mintedToken+"&admin="+adminToken) {
			t.Errorf("use step got %s", s.OutputJSON)
		}
	}
}

func TestSecretsStayMaskedOnResume(t *testing.T) {
	file, err := parser.Parse([]byte(secretsWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fail := true
	execs := map[string]executor.Executor{
		"http_request": &mockExec{output: map[string]any{"token": mintedToken}},
		"shell_exec":   echoExec{fail: &fail},
	}

	first := New(file, store, execs)
	firstCB := &mockCallback{}
	first.SetCallbacks([]callback.Callback{firstCB})
	runID, err := first.Run(context.Background(), "main", nil)
	if err == nil {
		t.Fatal("the use step should fail")
	}
	if events := eventsJSON(t, firstCB); strings.Contains(events, mintedToken) || !strings.Contains(events, "request to https://github.local/user?t=<secret:mint.token>") {
		t.Errorf("failure not masked: %s", events)
	}

	// A new process: it has never seen the minted token, which comes back from the store.
	fail = false
	second := New(file, store, execs)
	secondCB := &mockCallback{}
	second.SetCallbacks([]callback.Callback{secondCB})
	if err := second.Resume(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	events := eventsJSON(t, secondCB)
	if strings.Contains(events, mintedToken) || strings.Contains(events, adminToken) {
		t.Errorf("resumed run's events contain a secret: %s", events)
	}
	if !strings.Contains(events, "<secret:mint.token>") {
		t.Errorf("resumed run's events have no masked token: %s", events)
	}
}

func TestSecretLoadedArtifactIsMasked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(mintedToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := parser.Parse([]byte(`
entrypoint: main
workflows:
  - name: main
    steps:
      - name: saved
        type: load_artifact
        secret: true
        artifacts:
          token: {path: "` + path + `", source: local}
      - name: use
        type: shell_exec
        params:
          url: "https://github.local/user?t={{ saved.artifacts.token | trim }}"
`))
	if err != nil {
		t.Fatal(err)
	}
	eng, cb := newTestEngine(t, file, map[string]executor.Executor{
		"load_artifact": &mockExec{},
		"shell_exec":    echoExec{},
	})
	if _, err := eng.Run(context.Background(), "main", nil); err != nil {
		t.Fatal(err)
	}
	events := eventsJSON(t, cb)
	if strings.Contains(events, mintedToken) || !strings.Contains(events, "t=<secret:saved>") {
		t.Errorf("loaded token not masked: %s", events)
	}
}

func eventsJSON(t *testing.T, cb *mockCallback) string {
	t.Helper()
	cb.mu.Lock()
	defer cb.mu.Unlock()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cb.all); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestSecretsAreMaskedInStoredSubRunVars(t *testing.T) {
	file, err := parser.Parse([]byte(`
entrypoint: main
secrets: [ADMIN]
vars:
  ADMIN: ` + adminToken + `
  items: [a, b]
workflows:
  - name: main
    steps:
      - name: mint
        type: http_request
        register: mint
        secret: [token]
      - name: once
        workflow: use
        vars:
          relay_api_key: "{{ mint.token }}"
      - name: each
        for_each: items
        as: item
        workflow: use
        vars:
          relay_api_key: "{{ mint.token }}"
  - name: use
    vars:
      relay_api_key: null
    steps:
      - name: call
        type: shell_exec
        params:
          url: "https://github.local/user?t={{ relay_api_key }}&admin={{ ADMIN }}"
`))
	if err != nil {
		t.Fatal(err)
	}
	eng, _ := newTestEngine(t, file, map[string]executor.Executor{
		"http_request": &mockExec{output: map[string]any{"token": mintedToken}},
		"shell_exec":   echoExec{},
	})
	if _, err := eng.Run(context.Background(), "main", nil); err != nil {
		t.Fatal(err)
	}
	runs, err := eng.store.ListRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	subRuns := 0
	for _, run := range runs {
		if run.ParentRunID == "" {
			continue
		}
		subRuns++
		if strings.Contains(run.VarsJSON, mintedToken) || strings.Contains(run.VarsJSON, adminToken) {
			t.Errorf("sub-run %s stored a secret in its vars: %s", run.RunID, run.VarsJSON)
		}
		if !strings.Contains(run.VarsJSON, "<secret:mint.token>") {
			t.Errorf("sub-run %s vars have no masked token: %s", run.RunID, run.VarsJSON)
		}
		// The sub-workflow was still given the real value.
		steps, err := eng.store.GetSteps(context.Background(), run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if s.StepName == "call" && !strings.Contains(s.OutputJSON, "t="+mintedToken) {
				t.Errorf("sub-run %s call step got %s", run.RunID, s.OutputJSON)
			}
		}
	}
	if subRuns != 3 {
		t.Errorf("got %d sub-runs, want 3", subRuns)
	}
}

func TestRestoredSubWorkflowSecretStaysMaskedOnResume(t *testing.T) {
	file, err := parser.Parse([]byte(`
entrypoint: main
workflows:
  - name: main
    steps:
      - name: child
        workflow: use
  - name: use
    steps:
      - name: mint
        type: http_request
        register: mint
        secret: [token]
      - name: call
        type: shell_exec
        params:
          url: "https://github.local/user?t={{ mint.token }}"
`))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fail := true
	execs := map[string]executor.Executor{
		"http_request": &mockExec{output: map[string]any{"token": mintedToken}},
		"shell_exec":   echoExec{fail: &fail},
	}
	first := New(file, store, execs)
	first.SetCallbacks([]callback.Callback{&mockCallback{}})
	runID, err := first.Run(context.Background(), "main", nil)
	if err == nil {
		t.Fatal("the call step should fail")
	}

	// A new process resumes: mint is skipped and its token restored from the store, and call fails
	// again with the token in its error. The restored output must be masked like a fresh one.
	second := New(file, store, execs)
	cb := &mockCallback{}
	second.SetCallbacks([]callback.Callback{cb})
	if err := second.Resume(context.Background(), runID); err == nil {
		t.Fatal("the call step should fail again")
	}
	events := eventsJSON(t, cb)
	if strings.Contains(events, mintedToken) {
		t.Errorf("resumed sub-workflow leaked its restored secret: %s", events)
	}
	if !strings.Contains(events, "t=<secret:mint.token>") {
		t.Errorf("resumed failure has no masked token: %s", events)
	}
}

func TestSecretWholeOutputSkipsIncidentalScalars(t *testing.T) {
	var eng Engine
	step := parser.Step{Name: "probe", Secret: parser.SecretOutput{All: true}}
	eng.noteStepOutput(&step, map[string]any{
		"exit_code": 0, "changed": false, "stdout": " 0\n",
		"nested": []any{json.Number("12345678"), "ok"},
	})
	const ordinary = "100 false 12345678 ok"
	if eng.secrets.HasSecrets() || eng.secrets.ContainsSecret(ordinary) || eng.secrets.String(ordinary) != ordinary {
		t.Fatal("whole-output metadata affected later arguments or redaction")
	}

	eng.noteStepOutput(&step, map[string]any{"exit_code": 0, "stdout": mintedToken})
	if eng.secrets.ContainsSecret("100") || !eng.secrets.ContainsSecret(mintedToken) ||
		eng.secrets.String("100 "+mintedToken) != "100 <secret:probe>" {
		t.Fatal("whole-output masking did not isolate the secret string")
	}

	step.Secret = parser.SecretOutput{Paths: []string{"token"}}
	eng.noteStepOutput(&step, map[string]any{"token": "abc123"})
	if !eng.secrets.ContainsSecret("abc123") {
		t.Fatal("explicitly marked short secret was allowed in argv")
	}
}
