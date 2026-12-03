package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/clitest"
	"github.com/SocialGouv/iterion/internal/gittest"
	"github.com/SocialGouv/iterion/internal/hometest"
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Test fixtures
// ---------------------------------------------------------------------------

const minimalWorkflow = `
prompt sys:
  You are a reviewer.

prompt usr:
  Review the PR: {{input.description}}

schema review_input:
  description: string

schema review_output:
  approved: bool
  summary: string

agent reviewer:
  model: "test-model"
  input: review_input
  output: review_output
  system: sys
  user: usr
  session: fresh

workflow test_workflow:
  vars:
    description: string = "default"

  entry: reviewer

  reviewer -> done when approved
  reviewer -> fail when not approved
`

const humanWorkflow = `
prompt sys:
  You are a reviewer.

prompt usr:
  Review: {{input.description}}

prompt human_instr:
  Please provide your feedback.

schema input_schema:
  description: string

schema output_schema:
  approved: bool
  summary: string

schema human_output:
  feedback: string

agent reviewer:
  model: "test-model"
  input: input_schema
  output: output_schema
  system: sys
  user: usr
  session: fresh

human clarify:
  interaction: human
  input: output_schema
  output: human_output
  instructions: human_instr
  min_answers: 1

workflow test_human_workflow:
  entry: reviewer

  reviewer -> clarify when not approved
  reviewer -> done when approved
  clarify -> done
`

// writeFixture writes content to a temp file and returns its path.
func writeFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// noSandbox is the run-level sandbox override for tests that exercise the run
// plumbing rather than isolation.
//
// RunRun and RunResume are product entry points, so a bot with no `sandbox:`
// block resolves to `auto` and demands a container runtime. A test that leaves
// that implicit passes on a developer's Docker-equipped host and fails wherever
// there is none — including inside a container, which is where iterion's own
// bots run. Observed 2026-08-12 inside `iterion-sandbox-sec`: eight tests in
// this package red on exactly that error, which is what held four dependency
// PRs on `build/tests not green` that no bump had caused.
//
// Prefer this over the environment default: `RunOptions.Sandbox` sits at the
// CLI-flag tier, so it still holds if a fixture later grows its own `sandbox:`
// block, whereas ITERION_SANDBOX_DEFAULT is the lowest tier and would be
// silently outranked by it.
const noSandbox = "none"

// hermeticSandbox is the same intent one tier lower, for the one path where no
// run-level override exists: ResumeOptions has no Sandbox field, so a resumed
// run re-resolves through runtime.ResolveGlobalSandboxDefault and the
// environment is the only lever. Use noSandbox wherever RunOptions is
// reachable, and reach for this only where it is not.
func hermeticSandbox(t *testing.T) {
	t.Helper()
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
}

// ---------------------------------------------------------------------------
// Tests — validate
// ---------------------------------------------------------------------------

func TestValidate_Valid(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", minimalWorkflow)

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunValidate(path, p)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "result: OK") {
		t.Errorf("expected OK in output, got:\n%s", out)
	}
	if !strings.Contains(out, "test_workflow") {
		t.Errorf("expected workflow name in output, got:\n%s", out)
	}
}

func TestValidate_ValidJSON(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", minimalWorkflow)

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunValidate(path, p)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	var result cli.ValidateResult
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatalf("cannot parse JSON output: %v", err)
	}
	if !result.Valid {
		t.Error("expected valid=true")
	}
	if result.WorkflowName != "test_workflow" {
		t.Errorf("expected workflow_name=test_workflow, got %q", result.WorkflowName)
	}
}

func TestValidate_Invalid(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "bad.bot", "this is not valid iterion DSL")

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunValidate(path, p)
	if err == nil {
		t.Fatal("expected error for invalid file")
	}
}

// assertPathNotFoundError checks that err is the clear, actionable
// "workflow file not found" error: a user-input error (exit code 2)
// whose message shows the attempted absolute path and the
// `iterion bots list` hint. Shared by the run / validate / diagram
// missing-file tests.
func assertPathNotFoundError(t *testing.T, err error, missingPath string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !errors.Is(err, cli.ErrUserInput) {
		t.Errorf("expected ErrUserInput (exit code 2), got: %v", err)
	}
	msg := err.Error()
	abs, absErr := filepath.Abs(missingPath)
	if absErr != nil {
		abs = missingPath
	}
	if !strings.Contains(msg, abs) {
		t.Errorf("error should show the absolute path %q, got: %v", abs, msg)
	}
	if !strings.Contains(msg, "iterion bots list") {
		t.Errorf("error should hint `iterion bots list`, got: %v", msg)
	}
}

func TestValidate_FileNotFound(t *testing.T) {
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	const missing = "/nonexistent/file.bot"
	err := cli.RunValidate(missing, p)
	assertPathNotFoundError(t, err, missing)
}

func TestDiagram_FileNotFound(t *testing.T) {
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	const missing = "/nonexistent/file.bot"
	err := cli.RunDiagram(cli.DiagramOptions{File: missing}, p)
	assertPathNotFoundError(t, err, missing)
}

func TestRun_FileNotFound(t *testing.T) {
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	const missing = "/nonexistent/file.bot"
	err := cli.RunRun(context.Background(), cli.RunOptions{File: missing}, p)
	assertPathNotFoundError(t, err, missing)
}

// ---------------------------------------------------------------------------
// Tests — run
// ---------------------------------------------------------------------------

// approveExecutor always returns approved=true.
type approveExecutor struct{}

func (e *approveExecutor) Execute(_ context.Context, node ir.Node, input map[string]any) (map[string]any, error) {
	out := make(map[string]any)
	for k, v := range input {
		out[k] = v
	}
	out["approved"] = true
	out["summary"] = "looks good"
	return out, nil
}

func TestRun_Success(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", minimalWorkflow)
	storeDir := filepath.Join(dir, "store")

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunRun(context.Background(), cli.RunOptions{
		File:     path,
		StoreDir: storeDir,
		RunID:    "test-run-1",
		Executor: &approveExecutor{},
		Sandbox:  noSandbox,
	}, p)

	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "FINISHED") {
		t.Errorf("expected FINISHED in output, got:\n%s", out)
	}

	// Verify run is persisted.
	s, _ := store.New(storeDir)
	r, err := s.LoadRun(context.Background(), "test-run-1")
	if err != nil {
		t.Fatalf("cannot load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}
}

func TestRun_SuccessJSON(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", minimalWorkflow)
	storeDir := filepath.Join(dir, "store")

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunRun(context.Background(), cli.RunOptions{
		File:     path,
		StoreDir: storeDir,
		RunID:    "test-run-json",
		Executor: &approveExecutor{},
		Sandbox:  noSandbox,
	}, p)

	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatalf("cannot parse JSON output: %v", err)
	}
	if result["status"] != "finished" {
		t.Errorf("expected status=finished, got %v", result["status"])
	}
}

func TestRun_WithVars(t *testing.T) {
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", minimalWorkflow)
	storeDir := filepath.Join(dir, "store")

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunRun(context.Background(), cli.RunOptions{
		File:     path,
		StoreDir: storeDir,
		RunID:    "test-run-vars",
		Vars:     map[string]string{"description": "my PR"},
		Executor: &approveExecutor{},
		Sandbox:  noSandbox,
	}, p)

	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	// Verify inputs were persisted.
	s, _ := store.New(storeDir)
	r, err := s.LoadRun(context.Background(), "test-run-vars")
	if err != nil {
		t.Fatal(err)
	}
	if r.Inputs["description"] != "my PR" {
		t.Errorf("expected description=my PR, got %v", r.Inputs["description"])
	}
}

func TestRun_NoFile(t *testing.T) {
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunRun(context.Background(), cli.RunOptions{}, p)
	if err == nil {
		t.Fatal("expected error when no file provided")
	}
}

// ---------------------------------------------------------------------------
// Tests — run with human pause
// ---------------------------------------------------------------------------

// rejectExecutor returns approved=false so the workflow hits a human node.
type rejectExecutor struct{}

func (e *rejectExecutor) Execute(_ context.Context, node ir.Node, input map[string]any) (map[string]any, error) {
	out := make(map[string]any)
	for k, v := range input {
		out[k] = v
	}
	out["approved"] = false
	out["summary"] = "needs work"
	return out, nil
}

func TestRun_HumanPause(t *testing.T) {
	// `iterion run` executes in the operator's cwd, and `worktree: auto` (the
	// IR default) takes its source repository from there — so without this the
	// run registers its worktree in the DEVELOPER's checkout and the
	// registration outlives the t.TempDir() store that held it (#870).
	t.Chdir(gittest.SourceRepo(t))
	dir := t.TempDir()
	path := writeFixture(t, dir, "test.bot", humanWorkflow)
	storeDir := filepath.Join(dir, "store")

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunRun(context.Background(), cli.RunOptions{
		File:     path,
		StoreDir: storeDir,
		RunID:    "test-run-pause",
		Executor: &rejectExecutor{},
		Sandbox:  noSandbox,
	}, p)

	// Should NOT return an error — ErrRunPaused is handled.
	if err != nil {
		t.Fatalf("expected nil error for paused run, got: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "PAUSED") {
		t.Errorf("expected PAUSED in output, got:\n%s", out)
	}

	// Verify run state.
	s, _ := store.New(storeDir)
	r, err := s.LoadRun(context.Background(), "test-run-pause")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected paused_waiting_human, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Tests — inspect
// ---------------------------------------------------------------------------

func TestInspect_ListRuns(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-a", "wf1", nil)
	_, _ = s.CreateRun(context.Background(), "run-b", "wf2", nil)

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir}, p)
	if err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "run-a") || !strings.Contains(out, "run-b") {
		t.Errorf("expected both runs in output, got:\n%s", out)
	}
}

func TestInspect_ListRunsJSON(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-x", "wf1", nil)

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir}, p)
	if err != nil {
		t.Fatal(err)
	}

	var runs []any
	if err := json.Unmarshal(buf.Bytes(), &runs); err != nil {
		t.Fatalf("cannot parse JSON: %v", err)
	}
	if len(runs) != 1 {
		t.Errorf("expected 1 run, got %d", len(runs))
	}
}

func TestInspect_SingleRun(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-1", "my_workflow", map[string]any{"key": "val"})

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir, RunID: "run-1"}, p)
	if err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "my_workflow") {
		t.Errorf("expected workflow name in output, got:\n%s", out)
	}
	if !strings.Contains(out, "running") {
		t.Errorf("expected status in output, got:\n%s", out)
	}
}

func TestInspect_ServedHidesAliasDeclared(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-served", "wf", nil)
	ctx := context.Background()
	if err := s.RecordNodeServed(ctx, "run-served", "campaign", store.NodeServed{
		Backend:       "claude_code",
		Model:         "claude-opus-5",
		DeclaredModel: "anthropic/claude-opus-5",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeServed(ctx, "run-served", "review", store.NodeServed{
		Backend:       "pi",
		Model:         "gpt-5.5-2026",
		DeclaredModel: "openai/gpt-5.5",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeServed(ctx, "run-served", "fallback", store.NodeServed{
		Backend:       "claude_code",
		Model:         "glm-4.6",
		DeclaredModel: "anthropic/claude-opus-5",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeServed(ctx, "run-served", "claw", store.NodeServed{
		Backend:       "claw",
		DeclaredModel: "anthropic/claude-opus-5",
	}); err != nil {
		t.Fatal(err)
	}

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	if err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir, RunID: "run-served"}, p); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "Served") {
		t.Fatalf("expected Served section, got:\n%s", out)
	}
	if !strings.Contains(out, "claude_code claude-opus-5") {
		t.Errorf("campaign missing effective model, got:\n%s", out)
	}
	if strings.Contains(out, "claude_code claude-opus-5 (declared") {
		t.Errorf("provider-prefix alias must not print as declared, got:\n%s", out)
	}
	if !strings.Contains(out, "pi gpt-5.5-2026") {
		t.Errorf("review missing snapshot model, got:\n%s", out)
	}
	if strings.Contains(out, "gpt-5.5-2026 (declared") {
		t.Errorf("snapshot suffix must not print as declared, got:\n%s", out)
	}
	if !strings.Contains(out, "glm-4.6 (declared anthropic/claude-opus-5)") {
		t.Errorf("real rewrite must print declared, got:\n%s", out)
	}
	if !strings.Contains(out, "claw anthropic/claude-opus-5 (declared; backend reported none)") {
		t.Errorf("empty Model must mark declared-only, got:\n%s", out)
	}
	if strings.Contains(out, "claw anthropic/claude-opus-5\n") {
		t.Errorf("empty Model must not print as if it served, got:\n%s", out)
	}
}

func TestInspect_SingleRunJSON(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-json", "wf1", nil)

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir, RunID: "run-json"}, p)
	if err != nil {
		t.Fatal(err)
	}

	var result map[string]any
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatalf("cannot parse JSON: %v", err)
	}
	if _, ok := result["run"]; !ok {
		t.Error("expected 'run' key in JSON output")
	}
}

func TestInspect_WithEvents(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-ev", "wf1", nil)
	_, _ = s.AppendEvent(context.Background(), "run-ev", store.Event{Type: store.EventRunStarted})
	_, _ = s.AppendEvent(context.Background(), "run-ev", store.Event{Type: store.EventNodeStarted, NodeID: "agent1"})

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir, RunID: "run-ev", Events: true}, p)
	if err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "run_started") {
		t.Errorf("expected run_started event in output, got:\n%s", out)
	}
	if !strings.Contains(out, "agent1") {
		t.Errorf("expected node ID in output, got:\n%s", out)
	}
}

func TestInspect_NotFound(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	_, _ = store.New(storeDir)

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunInspect(cli.InspectOptions{StoreDir: storeDir, RunID: "nonexistent"}, p)
	if err == nil {
		t.Fatal("expected error for missing run")
	}
}

// ---------------------------------------------------------------------------
// Tests — inspect (per-node selection)
// ---------------------------------------------------------------------------

// seedSimpleRun creates a run with one node ("agent1") that started
// and finished, plus an llm_prompt + llm_step_finished pair, a
// tool_called, and an artifact. Returns the storeDir path.
func seedSimpleRun(t *testing.T, runID string) (storeDir string, s store.RunStore) {
	t.Helper()
	dir := t.TempDir()
	storeDir = filepath.Join(dir, "store")
	var err error
	s, err = store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(context.Background(), runID, "wf1", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{Type: store.EventRunStarted})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventNodeStarted,
		NodeID: "agent1",
		Data:   map[string]any{"kind": "agent"},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventLLMPrompt,
		NodeID: "agent1",
		Data: map[string]any{
			"system_prompt": "you are a reviewer",
			"user_message":  "review the diff",
		},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventLLMStepFinished,
		NodeID: "agent1",
		Data: map[string]any{
			"response_text": "looks good",
			"input_tokens":  120,
			"output_tokens": 30,
			"finish_reason": "stop",
		},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventToolCalled,
		NodeID: "agent1",
		Data: map[string]any{
			"tool_name":   "Read",
			"input":       "path=/tmp/foo",
			"duration_ms": float64(42),
		},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventArtifactWritten,
		NodeID: "agent1",
		Data:   map[string]any{"version": float64(0)},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventNodeFinished,
		NodeID: "agent1",
		Data: map[string]any{
			"_tokens":   float64(150),
			"_cost_usd": float64(0.0021),
			"output":    map[string]any{"summary": "ok"},
		},
	})
	if err := s.WriteArtifact(context.Background(), &store.Artifact{
		RunID:   runID,
		NodeID:  "agent1",
		Version: 0,
		Data:    map[string]any{"summary": "first"},
	}); err != nil {
		t.Fatal(err)
	}
	return storeDir, s
}

func seedRunningNodeRun(t *testing.T, runID string) string {
	t.Helper()
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(context.Background(), runID, "wf1", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{Type: store.EventRunStarted})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventNodeStarted,
		NodeID: "agent1",
		Data:   map[string]any{"kind": "agent"},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventLLMPrompt,
		NodeID: "agent1",
		Data: map[string]any{
			"system_prompt": "you are live",
			"user_message":  "continue",
		},
	})
	_, _ = s.AppendEvent(context.Background(), runID, store.Event{
		Type:   store.EventToolCalled,
		NodeID: "agent1",
		Data: map[string]any{
			"tool_name": "Read",
			"input":     "file.txt",
		},
	})
	return storeDir
}

func TestInspect_RunningNodeSectionsIncludeLiveEvents(t *testing.T) {
	storeDir := seedRunningNodeRun(t, "run-live")

	assertSection := func(section cli.InspectSection, key string, wantType store.EventType) {
		t.Helper()
		p, buf := clitest.NewTestPrinter(cli.OutputJSON)
		if err := cli.RunInspect(cli.InspectOptions{
			StoreDir: storeDir,
			RunID:    "run-live",
			Node:     "agent1",
			Section:  section,
		}, p); err != nil {
			t.Fatalf("%s: %v", section, err)
		}
		var r map[string]any
		if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
			t.Fatalf("%s decode: %v\n%s", section, err, buf.String())
		}
		if r["status"] != "running" {
			t.Fatalf("%s status = %v, want running", section, r["status"])
		}
		if got := r["last_seq"]; got != float64(3) {
			t.Fatalf("%s last_seq = %v, want 3", section, got)
		}
		items, ok := r[key].([]any)
		if !ok || len(items) == 0 {
			t.Fatalf("%s expected non-empty %s, got %v", section, key, r[key])
		}
		if wantType != "" {
			found := false
			for _, item := range items {
				m := item.(map[string]any)
				if m["type"] == string(wantType) {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s events missing %s: %v", section, wantType, items)
			}
		}
	}

	assertSection(cli.SectionTrace, "trace", "")
	assertSection(cli.SectionTools, "tools", "")
	assertSection(cli.SectionEvents, "events", store.EventToolCalled)
}

func TestInspect_NodeBasic_JSON(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-node")
	p, buf := clitest.NewTestPrinter(cli.OutputJSON)

	err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-node",
		Node:     "agent1",
	}, p)
	if err != nil {
		t.Fatal(err)
	}

	var report map[string]any
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatalf("cannot parse JSON: %v\n%s", err, buf.String())
	}
	if report["node_id"] != "agent1" {
		t.Errorf("node_id = %v, want agent1", report["node_id"])
	}
	if report["execution_id"] != "exec:main:agent1:0" {
		t.Errorf("execution_id = %v, want exec:main:agent1:0", report["execution_id"])
	}
	if report["status"] != "finished" {
		t.Errorf("status = %v, want finished", report["status"])
	}
	if _, ok := report["trace"].([]any); !ok {
		t.Errorf("expected trace array, got %T", report["trace"])
	}
	tools, ok := report["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Errorf("expected 1 tool call, got %v", report["tools"])
	}
	arts, ok := report["artifacts"].([]any)
	if !ok || len(arts) != 1 {
		t.Errorf("expected 1 artifact, got %v", report["artifacts"])
	}
	if got := report["tokens"]; got == nil || got.(float64) != 150 {
		t.Errorf("tokens = %v, want 150", got)
	}
}

func TestInspect_NodeBasic_Human(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-h")
	p, buf := clitest.NewTestPrinter(cli.OutputHuman)

	err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-h",
		Node:     "agent1",
	}, p)
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"Node: agent1", "exec:main:agent1:0", "Tool calls", "Artifacts", "Trace"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output, got:\n%s", want, out)
		}
	}
}

func TestInspect_NodeWithBranchIter(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	if _, err := s.CreateRun(context.Background(), "run-iter", "wf", nil); err != nil {
		t.Fatal(err)
	}
	// Two iterations of the same node on main branch.
	_, _ = s.AppendEvent(context.Background(), "run-iter", store.Event{Type: store.EventNodeStarted, NodeID: "loop", Data: map[string]any{"kind": "agent"}})
	_, _ = s.AppendEvent(context.Background(), "run-iter", store.Event{Type: store.EventNodeFinished, NodeID: "loop"})
	_, _ = s.AppendEvent(context.Background(), "run-iter", store.Event{Type: store.EventNodeStarted, NodeID: "loop", Data: map[string]any{"kind": "agent"}})
	_, _ = s.AppendEvent(context.Background(), "run-iter", store.Event{Type: store.EventNodeFinished, NodeID: "loop"})

	// Iter 0 must resolve.
	iter0 := 0
	p0, buf0 := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir:  storeDir,
		RunID:     "run-iter",
		Node:      "loop",
		Iteration: &iter0,
	}, p0); err != nil {
		t.Fatalf("iter 0: %v", err)
	}
	var r0 map[string]any
	if err := json.Unmarshal(buf0.Bytes(), &r0); err != nil {
		t.Fatal(err)
	}
	if r0["execution_id"] != "exec:main:loop:0" {
		t.Errorf("iter 0 exec = %v", r0["execution_id"])
	}

	// Iter 1 must resolve.
	iter1 := 1
	p1, buf1 := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir:  storeDir,
		RunID:     "run-iter",
		Node:      "loop",
		Iteration: &iter1,
	}, p1); err != nil {
		t.Fatalf("iter 1: %v", err)
	}
	var r1 map[string]any
	if err := json.Unmarshal(buf1.Bytes(), &r1); err != nil {
		t.Fatal(err)
	}
	if r1["execution_id"] != "exec:main:loop:1" {
		t.Errorf("iter 1 exec = %v", r1["execution_id"])
	}
	// Without --iteration, latest iteration should win.
	pl, bufl := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-iter",
		Node:     "loop",
	}, pl); err != nil {
		t.Fatalf("default iter: %v", err)
	}
	var rl map[string]any
	if err := json.Unmarshal(bufl.Bytes(), &rl); err != nil {
		t.Fatal(err)
	}
	if rl["execution_id"] != "exec:main:loop:1" {
		t.Errorf("default iter exec = %v, want exec:main:loop:1", rl["execution_id"])
	}
}

func TestInspect_NodeUnknown(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-unk")
	p, _ := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-unk",
		Node:     "nope",
	}, p)
	if err == nil {
		t.Fatal("expected error for unknown node")
	}
	if !strings.Contains(err.Error(), "no execution found") {
		t.Errorf("error = %v, want 'no execution found'", err)
	}
	if !strings.Contains(err.Error(), "exec:main:agent1:0") {
		t.Errorf("error should suggest available execs, got: %v", err)
	}
}

func TestInspect_NodeAmbiguousBranches(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-ambig", "wf", nil)
	// Same node on two branches.
	_, _ = s.AppendEvent(context.Background(), "run-ambig", store.Event{Type: store.EventNodeStarted, NodeID: "n", BranchID: "b1", Data: map[string]any{"kind": "agent"}})
	_, _ = s.AppendEvent(context.Background(), "run-ambig", store.Event{Type: store.EventNodeStarted, NodeID: "n", BranchID: "b2", Data: map[string]any{"kind": "agent"}})

	p, _ := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-ambig",
		Node:     "n",
	}, p)
	if err == nil {
		t.Fatal("expected ambiguity error")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "b1") || !strings.Contains(err.Error(), "b2") {
		t.Errorf("expected both candidate branches in error, got: %v", err)
	}

	// With --branch the resolver succeeds.
	p2, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-ambig",
		Node:     "n",
		Branch:   "b1",
	}, p2); err != nil {
		t.Fatalf("with branch: %v", err)
	}
	if !strings.Contains(buf.String(), "exec:b1:n:0") {
		t.Errorf("expected exec:b1:n:0 in output: %s", buf.String())
	}
}

func TestInspect_NodeExecID(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-execid")
	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	err := cli.RunInspect(cli.InspectOptions{
		StoreDir:    storeDir,
		RunID:       "run-execid",
		ExecutionID: "exec:main:agent1:0",
	}, p)
	if err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r["node_id"] != "agent1" {
		t.Errorf("node_id = %v", r["node_id"])
	}
}

func TestInspect_SectionTrace(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-sec")
	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-sec",
		Node:     "agent1",
		Section:  cli.SectionTrace,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	trace, ok := r["trace"].([]any)
	if !ok || len(trace) != 1 {
		t.Fatalf("expected 1 trace step, got %v", r["trace"])
	}
	step := trace[0].(map[string]any)
	if step["finish_reason"] != "stop" {
		t.Errorf("finish_reason = %v", step["finish_reason"])
	}
	if step["input_tokens"].(float64) != 120 {
		t.Errorf("input_tokens = %v", step["input_tokens"])
	}
	// Other sections should be omitted (omitempty).
	if _, ok := r["tools"]; ok {
		t.Errorf("tools should be omitted when --section=trace")
	}
	if _, ok := r["artifacts"]; ok {
		t.Errorf("artifacts should be omitted when --section=trace")
	}
}

func TestInspect_SectionArtifactsIncludesBody(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-art")
	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-art",
		Node:     "agent1",
		Section:  cli.SectionArtifacts,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	arts := r["artifacts"].([]any)
	if len(arts) != 1 {
		t.Fatalf("expected 1 artifact, got %d", len(arts))
	}
	body, ok := arts[0].(map[string]any)["data"].(map[string]any)
	if !ok || body["summary"] != "first" {
		t.Errorf("expected artifact body in --section=artifacts, got %v", arts[0])
	}
}

func TestInspect_ArtifactsScopedToSelectedExecution(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	if _, err := s.CreateRun(context.Background(), "run-art-scope", "wf", nil); err != nil {
		t.Fatal(err)
	}

	// Same node writes artifacts in two main-branch iterations and one
	// sibling branch. The inspector must report only versions referenced by
	// the selected execution's artifact_written events, not every persisted
	// version under artifacts/<node>/.
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeStarted, NodeID: "loop", Data: map[string]any{"kind": "agent"}})
	if err := s.WriteArtifact(context.Background(), &store.Artifact{RunID: "run-art-scope", NodeID: "loop", Version: 0, Data: map[string]any{"summary": "main iter 0"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventArtifactWritten, NodeID: "loop", Data: map[string]any{"version": float64(0)}})
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeFinished, NodeID: "loop"})

	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeStarted, NodeID: "loop", BranchID: "feature", Data: map[string]any{"kind": "agent"}})
	if err := s.WriteArtifact(context.Background(), &store.Artifact{RunID: "run-art-scope", NodeID: "loop", Version: 1, Data: map[string]any{"summary": "feature iter 0"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventArtifactWritten, NodeID: "loop", BranchID: "feature", Data: map[string]any{"version": float64(1)}})
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeFinished, NodeID: "loop", BranchID: "feature"})

	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeStarted, NodeID: "loop", Data: map[string]any{"kind": "agent"}})
	if err := s.WriteArtifact(context.Background(), &store.Artifact{RunID: "run-art-scope", NodeID: "loop", Version: 2, Data: map[string]any{"summary": "main iter 1"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventArtifactWritten, NodeID: "loop", Data: map[string]any{"version": float64(2)}})
	_, _ = s.AppendEvent(context.Background(), "run-art-scope", store.Event{Type: store.EventNodeFinished, NodeID: "loop"})

	assertArtifacts := func(name string, opts cli.InspectOptions, wantVersion float64, wantSummary string) {
		t.Helper()
		p, buf := clitest.NewTestPrinter(cli.OutputJSON)
		if err := cli.RunInspect(opts, p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var r map[string]any
		if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
			t.Fatalf("%s decode: %v\n%s", name, err, buf.String())
		}
		arts, ok := r["artifacts"].([]any)
		if !ok || len(arts) != 1 {
			t.Fatalf("%s: expected exactly 1 artifact, got %v", name, r["artifacts"])
		}
		art := arts[0].(map[string]any)
		if art["version"] != wantVersion {
			t.Fatalf("%s: version = %v, want %v", name, art["version"], wantVersion)
		}
		body := art["data"].(map[string]any)
		if body["summary"] != wantSummary {
			t.Fatalf("%s: summary = %v, want %q", name, body["summary"], wantSummary)
		}
	}

	iter0 := 0
	iter1 := 1
	base := cli.InspectOptions{StoreDir: storeDir, RunID: "run-art-scope", Node: "loop", Section: cli.SectionArtifacts}
	main0 := base
	main0.Iteration = &iter0
	assertArtifacts("main iter 0", main0, 0, "main iter 0")

	main1 := base
	main1.Iteration = &iter1
	assertArtifacts("main iter 1", main1, 2, "main iter 1")

	feature := base
	feature.Branch = "feature"
	feature.Iteration = &iter0
	assertArtifacts("feature iter 0", feature, 1, "feature iter 0")
}

func TestInspect_NodeWithLogSlice(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	if _, err := s.CreateRun(context.Background(), "run-log", "wf", nil); err != nil {
		t.Fatal(err)
	}
	// Use explicit timestamps so the log slice window is deterministic.
	// Events are stored in UTC (mirrors store.AppendEvent), but the
	// run.log file format the iterion logger writes uses the host's
	// LOCAL HH:MM:SS — so we derive the synthetic log line prefixes
	// from .Local() to keep this test correct on non-UTC hosts too.
	startedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	finishedAt := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)
	_, _ = s.AppendEvent(context.Background(), "run-log", store.Event{
		Type:      store.EventNodeStarted,
		NodeID:    "agent1",
		Timestamp: startedAt,
		Data:      map[string]any{"kind": "agent"},
	})
	_, _ = s.AppendEvent(context.Background(), "run-log", store.Event{
		Type:      store.EventNodeFinished,
		NodeID:    "agent1",
		Timestamp: finishedAt,
	})

	before := startedAt.Add(-1 * time.Second).Local().Format("15:04:05")
	mid1 := startedAt.Add(10 * time.Second).Local().Format("15:04:05")
	mid2 := startedAt.Add(11 * time.Second).Local().Format("15:04:05")
	after := finishedAt.Add(1 * time.Second).Local().Format("15:04:05")

	logPath := filepath.Join(storeDir, "runs", "run-log", "run.log")
	contents := before + " ✅ before window\n" +
		mid1 + " ▶ inside window\n" +
		mid2 + " 🔍 still inside\n" +
		after + " ❌ after window\n"
	if err := os.WriteFile(logPath, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-log",
		Node:     "agent1",
		Section:  cli.SectionLog,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatalf("decode: %v\n%s", err, buf.String())
	}
	logSlice, ok := r["log"].(map[string]any)
	if !ok {
		t.Fatalf("expected log object, got %v", r["log"])
	}
	if logSlice["best_effort"] != true {
		t.Errorf("best_effort should be true, got %v", logSlice["best_effort"])
	}
	body, _ := logSlice["body"].(string)
	if !strings.Contains(body, "inside window") {
		t.Errorf("expected 'inside window' in log slice body, got: %q", body)
	}
	if strings.Contains(body, "before window") || strings.Contains(body, "after window") {
		t.Errorf("log slice should not contain out-of-window lines, got: %q", body)
	}
}

// TestInspect_LogSliceNonUTCTimezone is a regression test for the TZ
// mismatch between events.jsonl (UTC) and run.log (host-local). The
// tzChildEnv marks the re-exec'd child that carries a non-UTC TZ.
const tzChildEnv = "ITERION_TEST_TZ_CHILD"

// previous slicer forced UTC on both sides and silently returned
// log lines from the wrong hour on non-UTC hosts. This test runs the
// slice on a non-UTC host and asserts it still matches the log lines
// the iterion logger would have written for that exec.
func TestInspect_LogSliceNonUTCTimezone(t *testing.T) {
	// The host TZ is set for a CHILD PROCESS rather than by assigning
	// time.Local here. time.Local is a process-wide global that the runtime
	// and every library read through time.Now(), so writing it mid-run is a
	// genuine data race against any goroutine still alive from an earlier
	// test — observed in CI as `race detected during execution of test`, with
	// the peer read coming from an idle http2 connection's Close. Re-exec
	// instead: TZ is read once at init, so the child gets a non-UTC local zone
	// with nothing to mutate.
	if os.Getenv(tzChildEnv) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), hometest.ChildHomeEnv(t), tzChildEnv+"=1", "TZ=Europe/Paris")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("non-UTC child failed: %v\n%s", err, out)
		}
		if bytes.Contains(out, []byte("SKIP")) {
			t.Skipf("child skipped:\n%s", out)
		}
		return
	}
	// CET is UTC+1 (no DST in January) — an offset distinct from any
	// UTC-equivalent tz, so a UTC-vs-local bug is observable.
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skipf("Europe/Paris tz unavailable: %v", err)
	}
	if time.Now().In(loc).Format("-0700") == time.Now().UTC().Format("-0700") {
		t.Skip("host tz did not take effect in the child")
	}

	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	if _, err := s.CreateRun(context.Background(), "run-tz", "wf", nil); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	finishedAt := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)
	_, _ = s.AppendEvent(context.Background(), "run-tz", store.Event{
		Type:      store.EventNodeStarted,
		NodeID:    "agent1",
		Timestamp: startedAt,
		Data:      map[string]any{"kind": "agent"},
	})
	_, _ = s.AppendEvent(context.Background(), "run-tz", store.Event{
		Type:      store.EventNodeFinished,
		NodeID:    "agent1",
		Timestamp: finishedAt,
	})

	// What the iterion logger actually writes: time.Now().Format("15:04:05")
	// in the host's local TZ (here, Europe/Paris → 13:00:xx for a UTC
	// 12:00:xx instant).
	before := startedAt.Add(-1 * time.Second).In(loc).Format("15:04:05")
	mid := startedAt.Add(10 * time.Second).In(loc).Format("15:04:05")
	after := finishedAt.Add(1 * time.Second).In(loc).Format("15:04:05")

	logPath := filepath.Join(storeDir, "runs", "run-tz", "run.log")
	contents := before + " ✅ before window\n" +
		mid + " ▶ inside window\n" +
		after + " ❌ after window\n"
	if err := os.WriteFile(logPath, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-tz",
		Node:     "agent1",
		Section:  cli.SectionLog,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatalf("decode: %v\n%s", err, buf.String())
	}
	logSlice, ok := r["log"].(map[string]any)
	if !ok {
		t.Fatalf("expected log object, got %v", r["log"])
	}
	body, _ := logSlice["body"].(string)
	if !strings.Contains(body, "inside window") {
		t.Errorf("non-UTC host: expected 'inside window' in slice, got: %q", body)
	}
	if strings.Contains(body, "before window") || strings.Contains(body, "after window") {
		t.Errorf("non-UTC host: out-of-window lines leaked into slice: %q", body)
	}
}

func TestInspect_LogSliceCrossesMidnight(t *testing.T) {
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	if _, err := s.CreateRun(context.Background(), "run-midnight", "wf", nil); err != nil {
		t.Fatal(err)
	}
	loc := time.Local
	startedAt := time.Date(2026, 1, 1, 23, 59, 50, 0, loc)
	finishedAt := time.Date(2026, 1, 2, 0, 0, 10, 0, loc)
	_, _ = s.AppendEvent(context.Background(), "run-midnight", store.Event{
		Type:      store.EventNodeStarted,
		NodeID:    "agent1",
		Timestamp: startedAt,
		Data:      map[string]any{"kind": "agent"},
	})
	_, _ = s.AppendEvent(context.Background(), "run-midnight", store.Event{
		Type:      store.EventNodeFinished,
		NodeID:    "agent1",
		Timestamp: finishedAt,
	})

	logPath := filepath.Join(storeDir, "runs", "run-midnight", "run.log")
	contents := "23:59:49 ❌ before window\n" +
		"23:59:50 ▶ starts before midnight\n" +
		"23:59:59 🔍 still before midnight\n" +
		"00:00:00 ✅ after midnight\n" +
		"00:00:10 ✅ end boundary\n" +
		"00:00:11 ❌ after window\n" +
		"00:01:00 ❌ much later\n"
	if err := os.WriteFile(logPath, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-midnight",
		Node:     "agent1",
		Section:  cli.SectionLog,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatalf("decode: %v\n%s", err, buf.String())
	}
	logSlice, ok := r["log"].(map[string]any)
	if !ok {
		t.Fatalf("expected log object, got %v", r["log"])
	}
	body, _ := logSlice["body"].(string)
	for _, want := range []string{"starts before midnight", "still before midnight", "after midnight", "end boundary"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in cross-midnight slice, got: %q", want, body)
		}
	}
	for _, unwanted := range []string{"before window", "after window", "much later"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("cross-midnight slice contains out-of-window %q: %q", unwanted, body)
		}
	}
}

func TestInspect_ListNodes(t *testing.T) {
	storeDir, _ := seedSimpleRun(t, "run-list")
	p, buf := clitest.NewTestPrinter(cli.OutputJSON)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir:  storeDir,
		RunID:     "run-list",
		ListNodes: true,
	}, p); err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	execs, ok := r["executions"].([]any)
	if !ok || len(execs) != 1 {
		t.Fatalf("expected 1 execution, got %v", r["executions"])
	}
	first := execs[0].(map[string]any)
	if first["execution_id"] != "exec:main:agent1:0" {
		t.Errorf("execution_id = %v", first["execution_id"])
	}
}

func TestInspect_FlagValidation(t *testing.T) {
	cases := []struct {
		name string
		opts cli.InspectOptions
		want string
	}{
		{
			name: "node and exec exclusive",
			opts: cli.InspectOptions{RunID: "x", Node: "n", ExecutionID: "exec:main:n:0"},
			want: "mutually exclusive",
		},
		{
			name: "branch without node",
			opts: cli.InspectOptions{RunID: "x", Branch: "b"},
			want: "require --node",
		},
		{
			name: "section without node",
			opts: cli.InspectOptions{RunID: "x", Section: cli.SectionTrace},
			want: "--section requires",
		},
		{
			name: "list-nodes with node",
			opts: cli.InspectOptions{RunID: "x", ListNodes: true, Node: "n"},
			want: "--list-nodes is mutually exclusive",
		},
		{
			name: "invalid section",
			opts: cli.InspectOptions{RunID: "x", Node: "n", Section: cli.InspectSection("garbage")},
			want: "invalid --section",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := clitest.NewTestPrinter(cli.OutputJSON)
			err := cli.RunInspect(tc.opts, p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestInspect_LegacyPathUnchanged(t *testing.T) {
	// Regression: with no per-node flags, RunInspect must keep its
	// legacy run-level summary behaviour.
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "run-legacy", "wf", nil)

	p, buf := clitest.NewTestPrinter(cli.OutputHuman)
	if err := cli.RunInspect(cli.InspectOptions{
		StoreDir: storeDir,
		RunID:    "run-legacy",
	}, p); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "Inspect: run-legacy") {
		t.Errorf("legacy human output missing header, got:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// Tests — resume
// ---------------------------------------------------------------------------

func TestResume_Success(t *testing.T) {
	hermeticSandbox(t)
	// `iterion run` executes in the operator's cwd, and `worktree: auto` (the
	// IR default) takes its source repository from there — so without this the
	// run registers its worktree in the DEVELOPER's checkout and the
	// registration outlives the t.TempDir() store that held it (#870).
	t.Chdir(gittest.SourceRepo(t))
	dir := t.TempDir()
	botPath := writeFixture(t, dir, "test.bot", humanWorkflow)
	storeDir := filepath.Join(dir, "store")

	// First, run the workflow to get it paused.
	p1, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunRun(context.Background(), cli.RunOptions{
		File:     botPath,
		StoreDir: storeDir,
		RunID:    "resume-test",
		Executor: &rejectExecutor{},
		Sandbox:  noSandbox,
	}, p1)
	if err != nil {
		t.Fatalf("expected nil error for paused run, got: %v", err)
	}

	// Verify it's paused.
	s, _ := store.New(storeDir)
	r, _ := s.LoadRun(context.Background(), "resume-test")
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("expected paused, got %s", r.Status)
	}

	// Write answers file.
	answersPath := filepath.Join(dir, "answers.json")
	answersData, _ := json.Marshal(map[string]any{"feedback": "looks good now"})
	os.WriteFile(answersPath, answersData, 0o644)

	// Resume.
	p2, buf := clitest.NewTestPrinter(cli.OutputHuman)
	err = cli.RunResumeWithFile(context.Background(), botPath, cli.ResumeOptions{
		RunID:       "resume-test",
		StoreDir:    storeDir,
		AnswersFile: answersPath,
		Executor:    &approveExecutor{},
	}, p2)

	if err != nil {
		t.Fatalf("resume error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "FINISHED") {
		t.Errorf("expected FINISHED in output, got:\n%s", out)
	}

	// Verify run is finished.
	r, _ = s.LoadRun(context.Background(), "resume-test")
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected finished, got %s", r.Status)
	}
}

func TestResume_OperatorPausedWithoutAnswers(t *testing.T) {
	hermeticSandbox(t)
	dir := t.TempDir()
	botPath := writeFixture(t, dir, "operator.bot", `
workflow operator_resume:
  entry: done
`)
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	r, _ := s.CreateRun(
		context.Background(),
		"operator-paused",
		"operator_resume",
		nil,
	)
	_ = s.SaveCheckpoint(
		context.Background(),
		r.ID,
		&store.Checkpoint{NodeID: "done"},
	)
	_ = s.UpdateRunStatus(
		context.Background(),
		r.ID,
		store.RunStatusPausedOperator,
		"paused by operator",
	)

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunResumeWithFile(
		context.Background(),
		botPath,
		cli.ResumeOptions{RunID: r.ID, StoreDir: storeDir},
		p,
	)
	if err != nil {
		t.Fatalf("operator resume error: %v", err)
	}

	r, _ = s.LoadRun(context.Background(), r.ID)
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected finished, got %s", r.Status)
	}
}

func TestResumeRestatesOnlyTheRequestedCodemodeQuota(t *testing.T) {
	hermeticSandbox(t)
	ctx := context.Background()
	dir := t.TempDir()
	botPath := writeFixture(t, dir, "quota.bot", "workflow quota:\n  worktree: none\n  repo_devbox: off\n  entry: done\n")
	storeDir := filepath.Join(dir, "store")
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	const id = "cli-resume-quota"
	if err := st.SaveRun(ctx, &store.Run{ID: id, Status: store.RunStatusPausedOperator,
		CodemodeBoundsOverride: &ir.CodemodeBounds{StoreEntries: 12, StoreBytes: 500, ToolCalls: 17}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "done"}); err != nil {
		t.Fatal(err)
	}
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	if err := cli.RunResumeWithFile(ctx, botPath, cli.ResumeOptions{RunID: id, StoreDir: storeDir,
		CodemodeBounds: &ir.CodemodeBounds{StoreBytes: 800}}, p); err != nil {
		t.Fatalf("resume: %v", err)
	}
	doc, err := st.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.CodemodeBoundsOverride; doc.Status != store.RunStatusFinished || got == nil || got.StoreEntries != 12 || got.StoreBytes != 800 || got.ToolCalls != 17 {
		t.Fatalf("resume status = %s; bounds = %+v, want finished with unchanged entries and tool calls, updated bytes", doc.Status, got)
	}
}

func TestResume_NotPaused(t *testing.T) {
	dir := t.TempDir()
	botPath := writeFixture(t, dir, "test.bot", humanWorkflow)
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	_, _ = s.CreateRun(context.Background(), "not-paused", "wf", nil)

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunResumeWithFile(context.Background(), botPath, cli.ResumeOptions{
		RunID:    "not-paused",
		StoreDir: storeDir,
		Answers:  map[string]string{"feedback": "ok"},
	}, p)

	if err == nil {
		t.Fatal("expected error for non-paused run")
	}
	if !strings.Contains(err.Error(), "cannot be resumed") {
		t.Errorf("expected 'cannot be resumed' error, got: %v", err)
	}
}

func TestResume_NoAnswers(t *testing.T) {
	dir := t.TempDir()
	botPath := writeFixture(t, dir, "test.bot", humanWorkflow)
	storeDir := filepath.Join(dir, "store")
	s, _ := store.New(storeDir)
	r, _ := s.CreateRun(context.Background(), "no-answers", "test_human_workflow", nil)
	_ = s.UpdateRunStatus(context.Background(), r.ID, store.RunStatusPausedWaitingHuman, "")
	_ = s.SaveCheckpoint(context.Background(), r.ID, &store.Checkpoint{NodeID: "clarify", InteractionID: "int-1"})

	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	err := cli.RunResumeWithFile(context.Background(), botPath, cli.ResumeOptions{
		RunID:    "no-answers",
		StoreDir: storeDir,
	}, p)

	if err == nil {
		t.Fatal("expected error when no answers provided")
	}
}

// ---------------------------------------------------------------------------
// Tests — helpers
// ---------------------------------------------------------------------------

func TestParseVarFlags(t *testing.T) {
	flags := []string{"key1=val1", "key2=val with spaces"}
	vars, err := cli.ParseVarFlags(flags)
	if err != nil {
		t.Fatal(err)
	}
	if vars["key1"] != "val1" {
		t.Errorf("expected val1, got %q", vars["key1"])
	}
	if vars["key2"] != "val with spaces" {
		t.Errorf("expected 'val with spaces', got %q", vars["key2"])
	}
}

func TestParseVarFlags_Invalid(t *testing.T) {
	_, err := cli.ParseVarFlags([]string{"noequals"})
	if err == nil {
		t.Fatal("expected error for invalid format")
	}
}

func TestParseAnswerFlags(t *testing.T) {
	flags := []string{"q1=answer1", "q2=answer2"}
	answers, err := cli.ParseAnswerFlags(flags)
	if err != nil {
		t.Fatal(err)
	}
	if answers["q1"] != "answer1" {
		t.Errorf("expected answer1, got %q", answers["q1"])
	}
}

func TestParseAnswersFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "answers.json")
	data, _ := json.Marshal(map[string]any{
		"feedback": "great work",
		"score":    42,
	})
	os.WriteFile(path, data, 0o644)

	answers, err := cli.ParseAnswersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if answers["feedback"] != "great work" {
		t.Errorf("expected 'great work', got %v", answers["feedback"])
	}
}

// Ensure runtime.NodeExecutor is satisfied by our test executors.
var _ runtime.NodeExecutor = (*approveExecutor)(nil)
var _ runtime.NodeExecutor = (*rejectExecutor)(nil)
