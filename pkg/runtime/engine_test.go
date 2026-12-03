package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/enginefixture"
	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/permission"
	"github.com/SocialGouv/iterion/pkg/dsl/expr"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/store"
)

// hasEventType reports whether events contains at least one event of typ.
func hasEventType(events []*store.Event, typ store.EventType) bool {
	for _, e := range events {
		if e.Type == typ {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// stubExecutor — configurable per-node executor for tests
// ---------------------------------------------------------------------------

type stubExecutor struct {
	handlers     map[string]func(map[string]any) (map[string]any, error)
	hasSessionFn func(backend, sessionID string) bool
	unpackErr    error
	packErr      error
	capBackend   string
	capOK        *bool
}

func newStubExecutor() *stubExecutor {
	return &stubExecutor{handlers: make(map[string]func(map[string]any) (map[string]any, error))}
}

func (s *stubExecutor) on(nodeID string, fn func(map[string]any) (map[string]any, error)) {
	s.handlers[nodeID] = fn
}

func (s *stubExecutor) SessionResumeCapability(ir.Node) (string, bool) {
	if s.capOK != nil {
		return s.capBackend, *s.capOK
	}
	return "claude_code", true
}

func (s *stubExecutor) PackSession(_ context.Context, _, sessionID string) ([]byte, error) {
	if s.packErr != nil {
		return nil, s.packErr
	}
	return []byte("pack:" + sessionID), nil
}

func (s *stubExecutor) UnpackSession(context.Context, string, string, []byte) error {
	return s.unpackErr
}

func (s *stubExecutor) HasSession(_ context.Context, backend, sessionID string) bool {
	if s.hasSessionFn != nil {
		return s.hasSessionFn(backend, sessionID)
	}
	// Virtual sessions exist in the test world unless a test opts out.
	return true
}

func (s *stubExecutor) EvictRun(string) {}

// EffectiveToolNames answers the engine's tool-surface seam: a stub runs no
// backend, so it grants nothing beyond a node's declaration.
func (s *stubExecutor) EffectiveToolNames(ir.Node, bool) []string { return nil }

// EffectiveBackendName answers the engine's backend seam: a stub routes no node
// anywhere, so the IR's backend is all there is.
func (s *stubExecutor) EffectiveBackendName(ir.Node) string { return "" }

func (s *stubExecutor) Execute(_ context.Context, node ir.Node, input map[string]any) (map[string]any, error) {
	if fn, ok := s.handlers[node.NodeID()]; ok {
		return fn(input)
	}
	// Default: return empty output.
	return map[string]any{}, nil
}

// ---------------------------------------------------------------------------
// tmpStore is enginefixture.TmpStore, named for this package's many fixtures
// ---------------------------------------------------------------------------

func tmpStore(t *testing.T) store.RunStore { return enginefixture.TmpStore(t) }

// waitBranchFinished blocks until the given branch's branch_finished event is
// durably recorded in the store, or a short deadline elapses. A branch the
// engine ABANDONS (a wedged goroutine that ignores cancellation) keeps running
// after Engine.Run has already returned and emits its deferred branch_finished
// event LATE — an AppendEvent that writes into the t.TempDir-backed store.
// Tests that wedge a branch must wait for that last write before returning,
// otherwise t.Cleanup's RemoveAll races the late write and intermittently
// fails with "directory not empty" (and trips the race detector). Used by
// TestFanOutCancelAbandonsWedgedBranch and
// TestLLMRouterMultiCancelAbandonsWedgedBranch.
func waitBranchFinished(t *testing.T, s store.RunStore, runID, branchID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		evs, _ := s.LoadEvents(context.Background(), runID)
		for _, e := range evs {
			if e.BranchID == branchID && e.Type == store.EventBranchFinished {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Logf("waitBranchFinished: branch %q never emitted branch_finished within deadline (run %q)", branchID, runID)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Test: linear path  agent -> tool -> judge -> done
// ---------------------------------------------------------------------------

func TestLinearPath(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "linear_test",
		Entry: "analyze",
		Nodes: map[string]ir.Node{
			"analyze": &ir.AgentNode{
				BaseNode: ir.BaseNode{ID: "analyze"}, Publish: "analysis",
				SchemaFields: ir.SchemaFields{OutputSchema: "analysis_out"},
			},
			"run_cmd": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "run_cmd"}, Command: "echo ok"},
			"verify":  &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "verify"}},
			"done":    &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":    &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "analyze", To: "run_cmd"},
			{From: "run_cmd", To: "verify", With: []*ir.DataMapping{
				{Key: "result", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"run_cmd"}}}, Raw: "{{outputs.run_cmd}}"},
			}},
			{From: "verify", To: "done", Condition: "pass", Negated: false},
			{From: "verify", To: "fail", Condition: "pass", Negated: true},
		},
		Schemas: map[string]*ir.Schema{
			"analysis_out": {Name: "analysis_out", Fields: []*ir.SchemaField{
				{Name: "summary", Type: ir.FieldTypeString},
			}},
		},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "all good"}, nil
	})
	exec.on("run_cmd", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"exit_code": 0, "output": "ok"}, nil
	})
	exec.on("verify", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"pass": true, "reason": "CI green"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-001", map[string]any{"branch": "main"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify run status.
	r, err := s.LoadRun(context.Background(), "run-001")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}

	// Verify events.
	events, err := s.LoadEvents(context.Background(), "run-001")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}

	expectedTypes := []store.EventType{
		store.EventRunStarted,
		store.EventNodeStarted, // analyze
		store.EventArtifactWritten,
		store.EventNodeFinished, // analyze
		store.EventEdgeSelected, // analyze -> run_cmd
		store.EventNodeStarted,  // run_cmd
		store.EventNodeFinished, // run_cmd
		store.EventEdgeSelected, // run_cmd -> verify
		store.EventNodeStarted,  // verify
		store.EventNodeFinished, // verify
		store.EventEdgeSelected, // verify -> done
		store.EventNodeStarted,  // done
		store.EventNodeFinished, // done
		store.EventRunFinished,
	}

	if len(events) != len(expectedTypes) {
		t.Fatalf("expected %d events, got %d", len(expectedTypes), len(events))
	}
	for i, et := range expectedTypes {
		if events[i].Type != et {
			t.Errorf("event[%d]: expected %s, got %s", i, et, events[i].Type)
		}
	}

	// Verify artifact was persisted for "analyze" (has publish).
	art, err := s.LoadArtifact(context.Background(), "run-001", "analyze", 0)
	if err != nil {
		t.Fatalf("load artifact: %v", err)
	}
	if art.Data["summary"] != "all good" {
		t.Errorf("artifact data mismatch: %v", art.Data)
	}
	if art.Contract == nil {
		t.Fatal("published artifact has no restart contract")
	}
	if art.Contract.LogicalRef != "analysis" || art.Contract.ProducerNode != "analyze" || art.Contract.ProducerRevision != r.WorkflowHash || art.Contract.Version != art.Version {
		t.Fatalf("artifact contract = %+v, workflow hash = %q", art.Contract, r.WorkflowHash)
	}
	// The stamp is where the shape binding is won or lost: a contract written
	// with no fingerprint silently degrades every later check to comparing
	// schema NAMES, and no validator test would notice because those stamp
	// their own contracts.
	if art.Contract.Schema == "" {
		t.Error("artifact contract records no output schema")
	}
	if art.Contract.SchemaHash == "" {
		t.Error("artifact contract records no schema fingerprint — the compatibility check would degrade to comparing names")
	}
}

// ---------------------------------------------------------------------------
// Test: tool and compute nodes persist artifacts when they declare publish
// (tool via the generic path, compute via its bespoke execCompute path).
// ---------------------------------------------------------------------------

func TestToolAndComputePublishArtifact(t *testing.T) {
	planExpr, err := expr.Parse("outputs.make_note.msg")
	if err != nil {
		t.Fatalf("parse compute expr: %v", err)
	}

	wf := &ir.Workflow{
		Name:  "publish_test",
		Entry: "make_note",
		Nodes: map[string]ir.Node{
			"make_note": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "make_note"}, Command: "noop", Publish: "note_artifact"},
			"make_plan": &ir.ComputeNode{
				BaseNode: ir.BaseNode{ID: "make_plan"},
				Exprs:    []*ir.ComputeExpr{{Key: "plan", AST: planExpr, Raw: "outputs.make_note.msg"}},
				Publish:  "plan_artifact",
			},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "make_note", To: "make_plan"},
			{From: "make_plan", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	exec := newStubExecutor()
	exec.on("make_note", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"msg": "hi from tool"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run-pub", nil); err != nil {
		t.Fatalf("run: %v", err)
	}

	// Tool node artifact (generic publish path).
	toolArt, err := s.LoadArtifact(context.Background(), "run-pub", "make_note", 0)
	if err != nil {
		t.Fatalf("load tool artifact: %v", err)
	}
	if toolArt.Data["msg"] != "hi from tool" {
		t.Errorf("tool artifact = %v, want msg=\"hi from tool\"", toolArt.Data)
	}

	// Compute node artifact (execCompute publish path — the fix under test).
	compArt, err := s.LoadArtifact(context.Background(), "run-pub", "make_plan", 0)
	if err != nil {
		t.Fatalf("load compute artifact: %v", err)
	}
	if compArt.Data["plan"] != "hi from tool" {
		t.Errorf("compute artifact = %v, want plan=\"hi from tool\"", compArt.Data)
	}

	// Both publishes emit an artifact_written event.
	events, err := s.LoadEvents(context.Background(), "run-pub")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	written := 0
	for _, e := range events {
		if e.Type == store.EventArtifactWritten {
			written++
		}
	}
	if written != 2 {
		t.Errorf("artifact_written events = %d, want 2 (tool + compute)", written)
	}
}

// ---------------------------------------------------------------------------
// Test: a compute node INSIDE a fan-out branch (ADR-051 follow-on — unified
// branch/main special-node dispatch). Before the unification the branch path
// only special-cased emit/wait, so a compute in a branch fell through to the
// executor and failed with "unsupported node kind". The compute also references
// a branch-local upstream output, proving it resolves against the merged
// parent+branch scope, not just the trunk.
// ---------------------------------------------------------------------------

func TestComputeNodeInsideFanOutBranch(t *testing.T) {
	deriveExpr, err := expr.Parse("outputs.precompute.value")
	if err != nil {
		t.Fatalf("parse compute expr: %v", err)
	}

	wf := &ir.Workflow{
		Name:  "compute_in_branch",
		Entry: "entry",
		Nodes: map[string]ir.Node{
			"entry":      &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}},
			"router":     &ir.RouterNode{BaseNode: ir.BaseNode{ID: "router"}, RouterMode: ir.RouterFanOutAll},
			"agent_a":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "agent_a"}},
			"precompute": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "precompute"}},
			"derive": &ir.ComputeNode{
				BaseNode: ir.BaseNode{ID: "derive"},
				Exprs:    []*ir.ComputeExpr{{Key: "derived", AST: deriveExpr, Raw: "outputs.precompute.value"}},
			},
			"finalize": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "finalize"}, AwaitMode: ir.AwaitWaitAll},
			"done":     &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "entry", To: "router"},
			{From: "router", To: "agent_a"},
			{From: "router", To: "precompute"},
			{From: "precompute", To: "derive"},
			{From: "agent_a", To: "finalize", With: []*ir.DataMapping{
				{Key: "a", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"agent_a"}}}, Raw: "{{outputs.agent_a}}"},
			}},
			{From: "derive", To: "finalize", With: []*ir.DataMapping{
				{Key: "d", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"derive", "derived"}}}, Raw: "{{outputs.derive.derived}}"},
			}},
			{From: "finalize", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	var finalizeInput map[string]any
	exec := newStubExecutor()
	exec.on("precompute", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"value": "from-branch-local"}, nil
	})
	exec.on("finalize", func(input map[string]any) (map[string]any, error) {
		finalizeInput = input
		return map[string]any{"ok": true}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run-compute-branch", nil); err != nil {
		t.Fatalf("run with compute-in-branch failed: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-compute-branch")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("status = %s, want finished", r.Status)
	}
	// The compute node resolved its branch-local upstream and its output reached
	// the convergence node via the with-mapping.
	if finalizeInput["d"] != "from-branch-local" {
		t.Errorf("finalize input d = %v, want \"from-branch-local\" (compute output via merged branch scope)", finalizeInput["d"])
	}
}

// ---------------------------------------------------------------------------
// Test: bounded loop  agent -> judge -> done (when pass) or loop back
// ---------------------------------------------------------------------------

func TestBoundedLoop(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "loop_test",
		Entry: "fix",
		Nodes: map[string]ir.Node{
			"fix":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "fix"}},
			"verify": &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "verify"}, Publish: "verdict"},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":   &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "fix", To: "verify"},
			{From: "verify", To: "done", Condition: "pass"},
			{From: "verify", To: "fix", Condition: "pass", Negated: true, LoopName: "retry"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops: map[string]*ir.Loop{
			"retry": {Name: "retry", MaxIterations: 3},
		},
	}

	callCount := 0
	exec := newStubExecutor()
	exec.on("fix", func(_ map[string]any) (map[string]any, error) {
		callCount++
		return map[string]any{"patch": fmt.Sprintf("attempt-%d", callCount)}, nil
	})
	exec.on("verify", func(_ map[string]any) (map[string]any, error) {
		// Fail twice, succeed on the third attempt.
		pass := callCount >= 3
		return map[string]any{"pass": pass, "reason": "check"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-loop", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should have called fix 3 times.
	if callCount != 3 {
		t.Errorf("expected 3 fix calls, got %d", callCount)
	}

	// Verify run finished successfully.
	r, err := s.LoadRun(context.Background(), "run-loop")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}

	// Check that edge_selected events include loop iteration info.
	events, err := s.LoadEvents(context.Background(), "run-loop")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}

	loopEdges := 0
	for _, evt := range events {
		if evt.Type == store.EventEdgeSelected && evt.Data["loop"] != nil {
			loopEdges++
		}
	}
	// Two loop-back edges (iterations 1 and 2), third time goes to done.
	if loopEdges != 2 {
		t.Errorf("expected 2 loop edge events, got %d", loopEdges)
	}

	// Verify artifact versions: verify ran 3 times with publish.
	art, err := s.LoadLatestArtifact(context.Background(), "run-loop", "verify")
	if err != nil {
		t.Fatalf("load latest artifact: %v", err)
	}
	if art.Version != 2 {
		t.Errorf("expected latest artifact version 2, got %d", art.Version)
	}
}

// ---------------------------------------------------------------------------
// Test: templated loop cap resolves from upstream output
// ---------------------------------------------------------------------------

// TestLoopTemplatedCap_FromOutput pins that a loop declared with a
// template-string cap (`as <name>("{{outputs.X.cap}}")`) reads the
// cap from the resolved ref at edge-evaluation time. This is the
// dynamic-3/5-by-risk shape used in secured-renovacy where
// select_candidate emits a fix_loop_max output that callers want to
// honour without hard-coding a single literal.
func TestLoopTemplatedCap_FromOutput(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "tpl_loop_test",
		Entry: "fix",
		Nodes: map[string]ir.Node{
			"fix":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "fix"}, Publish: "fix_out"},
			"verify": &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "verify"}, Publish: "verdict"},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":   &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "fix", To: "verify"},
			{From: "verify", To: "done", Condition: "pass"},
			{From: "verify", To: "fix", Condition: "pass", Negated: true, LoopName: "retry"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops: map[string]*ir.Loop{
			"retry": {
				Name:              "retry",
				MaxIterations:     0,
				MaxIterationsExpr: "{{outputs.fix.cap}}",
				MaxIterationsExprRefs: []*ir.Ref{{
					Kind: ir.RefOutputs,
					Path: []string{"fix", "cap"},
					Raw:  "{{outputs.fix.cap}}",
				}},
			},
		},
	}

	callCount := 0
	exec := newStubExecutor()
	exec.on("fix", func(_ map[string]any) (map[string]any, error) {
		callCount++
		// Emit a cap of 2 so the loop runs fix exactly 2 times (initial + 1
		// retry), then verify finally returns pass=true.
		return map[string]any{"patch": fmt.Sprintf("attempt-%d", callCount), "cap": 2}, nil
	})
	exec.on("verify", func(_ map[string]any) (map[string]any, error) {
		// Pass on the second fix call so the loop must take one retry.
		return map[string]any{"pass": callCount >= 2}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run-tpl-loop", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if callCount != 2 {
		t.Errorf("expected fix called 2 times (cap from output), got %d", callCount)
	}

	r, err := s.LoadRun(context.Background(), "run-tpl-loop")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}
}

func TestCoerceToInt(t *testing.T) {
	// Cover the shapes that templated loop caps can carry through
	// outputs/vars — the JSON decoder lands floats, JS-tool outputs
	// land strings, and some compute nodes pass through native ints.
	for _, tc := range []struct {
		name string
		in   any
		want int
		ok   bool
	}{
		{"int", 7, 7, true},
		{"int64", int64(8), 8, true},
		{"float64-whole", 3.0, 3, true},
		{"float64-trunc", 3.7, 3, true},
		{"decimal-string", "12", 12, true},
		{"non-numeric-string", "hello", 0, false},
		{"nil", nil, 0, false},
		{"map", map[string]any{"k": 1}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := coerceToInt(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok: got %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Errorf("value: got %d, want %d", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test: loop exhaustion leads to failure
// ---------------------------------------------------------------------------

func TestLoopExhaustion(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "exhaust_test",
		Entry: "fix",
		Nodes: map[string]ir.Node{
			"fix":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "fix"}},
			"verify": &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "verify"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":   &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "fix", To: "verify"},
			{From: "verify", To: "done", Condition: "pass"},
			{From: "verify", To: "fix", Condition: "pass", Negated: true, LoopName: "retry"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops: map[string]*ir.Loop{
			"retry": {Name: "retry", MaxIterations: 2},
		},
	}

	exec := newStubExecutor()
	exec.on("fix", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	})
	exec.on("verify", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"pass": false}, nil // always fail
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-exhaust", nil)
	if err == nil {
		t.Fatal("expected error from loop exhaustion")
	}

	r, err := s.LoadRun(context.Background(), "run-exhaust")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Errorf("expected status failed_resumable, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: fail node terminates with error
// ---------------------------------------------------------------------------

func TestFailNode(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "fail_test",
		Entry: "check",
		Nodes: map[string]ir.Node{
			"check": &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "check"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":  &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "check", To: "done", Condition: "ok"},
			{From: "check", To: "fail", Condition: "ok", Negated: true},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	exec := newStubExecutor()
	exec.on("check", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"ok": false}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-fail", nil)
	if err == nil {
		t.Fatal("expected error from fail node")
	}

	r, err := s.LoadRun(context.Background(), "run-fail")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFailed {
		t.Errorf("expected status failed, got %s", r.Status)
	}

	// Verify run_failed event emitted.
	events, err := s.LoadEvents(context.Background(), "run-fail")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	lastEvent := events[len(events)-1]
	if lastEvent.Type != store.EventRunFailed {
		t.Errorf("expected last event run_failed, got %s", lastEvent.Type)
	}
}

// ---------------------------------------------------------------------------
// Test: context cancellation
// ---------------------------------------------------------------------------

func TestContextCancellation(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "cancel_test",
		Entry: "slow",
		Nodes: map[string]ir.Node{
			"slow": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "slow"}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "slow", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec := newStubExecutor()
	exec.on("slow", func(map[string]any) (map[string]any, error) { cancel(); return nil, ctx.Err() })
	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(ctx, "run-cancel", nil)
	if err == nil {
		t.Fatal("expected error from context cancellation")
	}

	r, err := s.LoadRun(context.Background(), "run-cancel")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusCancelled {
		t.Errorf("expected status cancelled, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: data mapping with vars and outputs
// ---------------------------------------------------------------------------

func TestDataMappingWithVars(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "mapping_test",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":  &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "step1", To: "step2", With: []*ir.DataMapping{
				{Key: "analysis", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"step1", "summary"}}}, Raw: "{{outputs.step1.summary}}"},
				{Key: "context", Refs: []*ir.Ref{{Kind: ir.RefVars, Path: []string{"repo"}}}, Raw: "{{vars.repo}}"},
			}},
			{From: "step2", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars: map[string]*ir.Var{
			"repo": {Name: "repo", Type: ir.VarString, HasDefault: true, Default: "my-repo"},
		},
		Loops: map[string]*ir.Loop{},
	}

	var capturedInput map[string]any
	exec := newStubExecutor()
	exec.on("step1", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "looks good"}, nil
	})
	exec.on("step2", func(input map[string]any) (map[string]any, error) {
		capturedInput = input
		return map[string]any{}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-map", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if capturedInput["analysis"] != "looks good" {
		t.Errorf("expected analysis='looks good', got %v", capturedInput["analysis"])
	}
	if capturedInput["context"] != "my-repo" {
		t.Errorf("expected context='my-repo', got %v", capturedInput["context"])
	}
}

// ===========================================================================
// P3-03: Human pause/resume tests
// ===========================================================================

// humanWorkflow builds a workflow: agent -> human -> agent -> done
func humanWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:  "human_pause_test",
		Entry: "analyze",
		Nodes: map[string]ir.Node{
			"analyze":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "analyze"}, Publish: "analysis"},
			"review":    &ir.HumanNode{BaseNode: ir.BaseNode{ID: "review"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}, Publish: "human_decisions"},
			"integrate": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "integrate"}},
			"done":      &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":      &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "analyze", To: "review", With: []*ir.DataMapping{
				{Key: "summary", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"analyze", "summary"}}}, Raw: "{{outputs.analyze.summary}}"},
			}},
			{From: "review", To: "integrate", With: []*ir.DataMapping{
				{Key: "decisions", Refs: []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"review"}}}, Raw: "{{outputs.review}}"},
			}},
			{From: "integrate", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
}

// ---------------------------------------------------------------------------
// Test: human node pauses the run
// ---------------------------------------------------------------------------

func TestHumanPause(t *testing.T) {
	wf := humanWorkflow()
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-human", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	// Verify run status is paused.
	r, err := s.LoadRun(context.Background(), "run-human")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected status paused_waiting_human, got %s", r.Status)
	}

	// Verify checkpoint exists.
	if r.Checkpoint == nil {
		t.Fatal("expected checkpoint to be set")
	}
	if r.Checkpoint.NodeID != "review" {
		t.Errorf("checkpoint node = %q, want review", r.Checkpoint.NodeID)
	}

	// Verify interaction was created.
	interaction, err := s.LoadInteraction(context.Background(), "run-human", r.Checkpoint.InteractionID)
	if err != nil {
		t.Fatalf("load interaction: %v", err)
	}
	if interaction.NodeID != "review" {
		t.Errorf("interaction node = %q, want review", interaction.NodeID)
	}
	if interaction.AnsweredAt != nil {
		t.Error("interaction should not be answered yet")
	}
	// Questions should contain the mapped input from the edge.
	if interaction.Questions["summary"] != "needs review" {
		t.Errorf("questions[summary] = %v, want 'needs review'", interaction.Questions["summary"])
	}

	// Verify events.
	events, err := s.LoadEvents(context.Background(), "run-human")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}

	expectedTypes := []store.EventType{
		store.EventRunStarted,
		store.EventNodeStarted,         // analyze
		store.EventArtifactWritten,     // analyze publish
		store.EventNodeFinished,        // analyze
		store.EventEdgeSelected,        // analyze -> review
		store.EventNodeStarted,         // review (human)
		store.EventHumanInputRequested, // human questions
		store.EventRunPaused,           // run paused
	}
	if len(events) != len(expectedTypes) {
		t.Fatalf("expected %d events, got %d", len(expectedTypes), len(events))
	}
	for i, et := range expectedTypes {
		if events[i].Type != et {
			t.Errorf("event[%d]: expected %s, got %s", i, et, events[i].Type)
		}
	}
}

func toStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

// ---------------------------------------------------------------------------
// Test: operator-queued chatbox messages are drained at pauseAtHuman
// ---------------------------------------------------------------------------

func TestHumanPause_DrainsOperatorMessages(t *testing.T) {
	wf := humanWorkflow()
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})

	s := tmpStore(t)
	const runID = "run-human-inbox"
	// Pre-queue an operator message BEFORE the run starts so the
	// engine has something to drain at pauseAtHuman.
	if _, err := s.CreateRun(context.Background(), runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.AppendQueuedMessage(context.Background(), runID, store.QueuedUserMessage{
		ID:       "op-1",
		Text:     "also note: production deploy postponed",
		QueuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("AppendQueuedMessage: %v", err)
	}

	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	interaction, err := s.LoadInteraction(context.Background(), runID, r.Checkpoint.InteractionID)
	if err != nil {
		t.Fatalf("LoadInteraction: %v", err)
	}
	raw, ok := interaction.Questions[delegate.QueuedOperatorMessagesKey]
	if !ok {
		t.Fatalf("interaction.Questions missing %s", delegate.QueuedOperatorMessagesKey)
	}
	// Reload through the store round-trips Questions through JSON, so
	// the typed []string becomes []interface{}. Accept either shape.
	texts := toStringSlice(raw)
	if len(texts) != 1 || texts[0] != "also note: production deploy postponed" {
		t.Fatalf("queued texts = %v, want [<the message>]", texts)
	}

	// Status transitioned queued → delivered in-store; the original
	// row should no longer appear in LoadPendingQueuedMessages.
	pending, err := s.LoadPendingQueuedMessages(context.Background(), runID)
	if err != nil {
		t.Fatalf("LoadPending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("post-drain pending = %d, want 0", len(pending))
	}

	// A user_message_delivered event should appear in events.jsonl
	// for WS subscribers (the chatbox UI).
	events, err := s.LoadEvents(context.Background(), runID)
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if !hasEventType(events, store.EventUserMessageDelivered) {
		t.Fatal("user_message_delivered event missing from run")
	}
}

// ---------------------------------------------------------------------------
// Test: human pause then resume completes the run
// ---------------------------------------------------------------------------

func TestHumanPauseAndResume(t *testing.T) {
	wf := humanWorkflow()

	var capturedIntegrateInput map[string]any
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})
	exec.on("integrate", func(input map[string]any) (map[string]any, error) {
		capturedIntegrateInput = input
		return map[string]any{"result": "integrated"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	// Phase 1: Run until pause.
	err := eng.Run(context.Background(), "run-resume", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	// Phase 2: Resume with answers.
	answers := map[string]any{
		"approve": true,
		"comment": "Ship it!",
	}
	err = eng.Resume(context.Background(), "run-resume", answers)
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	// Verify run finished.
	r, err := s.LoadRun(context.Background(), "run-resume")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}
	// The checkpoint SURVIVES the finish (a status transition never
	// destroys it — `iterion fork` reads a terminal parent's
	// checkpoint, and a routing contract evaluates its outputs);
	// resumability is gated on Status alone.
	if r.Checkpoint == nil {
		t.Error("finished run lost its checkpoint — fork of a finished run would start empty")
	}

	// Verify human answers were passed to the integrate node.
	if capturedIntegrateInput == nil {
		t.Fatal("integrate node was never called")
	}
	decisions, ok := capturedIntegrateInput["decisions"].(map[string]any)
	if !ok {
		t.Fatalf("expected decisions map, got %T: %v", capturedIntegrateInput["decisions"], capturedIntegrateInput["decisions"])
	}
	if decisions["approve"] != true {
		t.Errorf("decisions[approve] = %v, want true", decisions["approve"])
	}
	if decisions["comment"] != "Ship it!" {
		t.Errorf("decisions[comment] = %v, want 'Ship it!'", decisions["comment"])
	}

	// Verify interaction was answered.
	ids, err := s.ListInteractions(context.Background(), "run-resume")
	if err != nil {
		t.Fatalf("list interactions: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("expected 1 interaction, got %d", len(ids))
	}
	interaction, err := s.LoadInteraction(context.Background(), "run-resume", ids[0])
	if err != nil {
		t.Fatalf("load interaction: %v", err)
	}
	if interaction.AnsweredAt == nil {
		t.Error("interaction should be answered")
	}
	if interaction.Answers["approve"] != true {
		t.Errorf("interaction answer approve = %v", interaction.Answers["approve"])
	}

	// Verify human artifact was persisted (review has publish: human_decisions).
	art, err := s.LoadArtifact(context.Background(), "run-resume", "review", 0)
	if err != nil {
		t.Fatalf("load human artifact: %v", err)
	}
	if art.Data["approve"] != true {
		t.Errorf("human artifact approve = %v", art.Data["approve"])
	}

	// Verify full event sequence.
	events, err := s.LoadEvents(context.Background(), "run-resume")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}

	expectedTypes := []store.EventType{
		// Phase 1: Run until pause
		store.EventRunStarted,
		store.EventNodeStarted,     // analyze
		store.EventArtifactWritten, // analyze publish
		store.EventNodeFinished,    // analyze
		store.EventEdgeSelected,    // analyze -> review
		store.EventNodeStarted,     // review (human)
		store.EventHumanInputRequested,
		store.EventRunPaused,
		// Phase 2: Resume
		store.EventHumanAnswersRecorded,
		store.EventArtifactWritten, // human publish
		store.EventNodeFinished,    // review
		store.EventRunResumed,
		store.EventEdgeSelected, // review -> integrate
		store.EventNodeStarted,  // integrate
		store.EventNodeFinished, // integrate
		store.EventEdgeSelected, // integrate -> done
		store.EventNodeStarted,  // done
		store.EventNodeFinished, // done
		store.EventRunFinished,
	}
	if len(events) != len(expectedTypes) {
		t.Fatalf("expected %d events, got %d", len(expectedTypes), len(events))
	}
	for i, et := range expectedTypes {
		if events[i].Type != et {
			t.Errorf("event[%d]: expected %s, got %s", i, et, events[i].Type)
		}
	}
}

func TestResumeWithHostInputs_InjectsProjectionWithoutRecordingItAsOperatorAnswer(t *testing.T) {
	wf := humanWorkflow()
	var captured map[string]any
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})
	exec.on("integrate", func(input map[string]any) (map[string]any, error) {
		captured = input
		return map[string]any{"result": "ok"}, nil
	})
	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run-host-input", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("run: %v", err)
	}
	answers := map[string]any{"comment": "continue"}
	history := []map[string]any{{"role": "operator", "text": "the missing details"}}
	if err := eng.ResumeWithHostInputs(context.Background(), "run-host-input", answers, map[string]any{"conversation_history": history}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	decisions, _ := captured["decisions"].(map[string]any)
	if _, ok := decisions["conversation_history"]; !ok {
		t.Fatalf("downstream input missed host projection: %#v", decisions)
	}
	events, err := s.LoadEventsRange(context.Background(), "run-host-input", 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, evt := range events {
		if evt.Type != store.EventHumanAnswersRecorded {
			continue
		}
		recorded, _ := evt.Data["answers"].(map[string]any)
		if _, leaked := recorded["conversation_history"]; leaked {
			t.Fatalf("host projection leaked into operator event: %#v", recorded)
		}
	}
}

// ---------------------------------------------------------------------------
// Test: resume on non-paused run returns error
// ---------------------------------------------------------------------------

func TestResumeNonPausedRun(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "simple",
		Entry: "step",
		Nodes: map[string]ir.Node{
			"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "step", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	exec := newStubExecutor()
	s := tmpStore(t)
	eng := New(wf, s, exec)

	// Run to completion.
	if err := eng.Run(context.Background(), "run-done", nil); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	// Try to resume a finished run.
	err := eng.Resume(context.Background(), "run-done", map[string]any{"x": 1})
	if err == nil {
		t.Fatal("expected error when resuming finished run")
	}
}

// ---------------------------------------------------------------------------
// Test: upstream nodes are NOT replayed on resume
// ---------------------------------------------------------------------------

func TestResumeDoesNotReplayUpstream(t *testing.T) {
	wf := humanWorkflow()

	analyzeCallCount := 0
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		analyzeCallCount++
		return map[string]any{"summary": "done"}, nil
	})
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	// Run until pause.
	err := eng.Run(context.Background(), "run-noreplay", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}
	if analyzeCallCount != 1 {
		t.Fatalf("analyze should have been called once, got %d", analyzeCallCount)
	}

	// Resume.
	err = eng.Resume(context.Background(), "run-noreplay", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	// Analyze should NOT have been called again.
	if analyzeCallCount != 1 {
		t.Errorf("analyze was replayed on resume: called %d times", analyzeCallCount)
	}
}

// ---------------------------------------------------------------------------
// Test: human node with upstream outputs preserved in checkpoint
// ---------------------------------------------------------------------------

func TestCheckpointPreservesUpstreamOutputs(t *testing.T) {
	wf := humanWorkflow()

	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "analysis result"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-cp", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-cp")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}

	// Checkpoint should contain analyze's output.
	if r.Checkpoint.Outputs["analyze"] == nil {
		t.Fatal("checkpoint should contain analyze output")
	}
	if r.Checkpoint.Outputs["analyze"]["summary"] != "analysis result" {
		t.Errorf("checkpoint outputs[analyze][summary] = %v", r.Checkpoint.Outputs["analyze"]["summary"])
	}
}

// ---------------------------------------------------------------------------
// Test: human pause in a workflow with loop counters preserves them
// ---------------------------------------------------------------------------

func TestHumanPausePreservesLoopCounters(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "loop_human_test",
		Entry: "fix",
		Nodes: map[string]ir.Node{
			"fix":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "fix"}},
			"judge":  &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "judge"}},
			"review": &ir.HumanNode{BaseNode: ir.BaseNode{ID: "review"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail":   &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "fix", To: "judge"},
			{From: "judge", To: "review", Condition: "needs_human"},
			{From: "judge", To: "fix", Condition: "needs_human", Negated: true, LoopName: "retry"},
			{From: "review", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops: map[string]*ir.Loop{
			"retry": {Name: "retry", MaxIterations: 5},
		},
	}

	fixCount := 0
	exec := newStubExecutor()
	exec.on("fix", func(_ map[string]any) (map[string]any, error) {
		fixCount++
		return map[string]any{"attempt": fixCount}, nil
	})
	exec.on("judge", func(_ map[string]any) (map[string]any, error) {
		// First two: loop back; third: needs human.
		needsHuman := fixCount >= 3
		return map[string]any{"needs_human": needsHuman}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-loop-human", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	// Fix should have been called 3 times (2 loops + 1 final).
	if fixCount != 3 {
		t.Errorf("expected 3 fix calls, got %d", fixCount)
	}

	// Checkpoint should preserve loop counters.
	r, _ := s.LoadRun(context.Background(), "run-loop-human")
	if r.Checkpoint.LoopCounters["retry"] != 2 {
		t.Errorf("expected loop counter retry=2, got %d", r.Checkpoint.LoopCounters["retry"])
	}

	// Resume and finish.
	err = eng.Resume(context.Background(), "run-loop-human", map[string]any{"approved": true})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	r, _ = s.LoadRun(context.Background(), "run-loop-human")
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected finished, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: failed run becomes failed_resumable with checkpoint
// ---------------------------------------------------------------------------

func TestFailedRunIsResumable(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "fail_resume_test",
		Entry: "step_a",
		Nodes: map[string]ir.Node{
			"step_a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_a"}},
			"step_b": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_b"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "step_a", To: "step_b"},
			{From: "step_b", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	exec := newStubExecutor()
	exec.on("step_a", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"result": "ok"}, nil
	})
	exec.on("step_b", func(_ map[string]any) (map[string]any, error) {
		return nil, fmt.Errorf("simulated transient failure")
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-fail-1", nil)
	if err == nil {
		t.Fatal("expected error from failed node")
	}

	// Run should be failed_resumable.
	r, err := s.LoadRun(context.Background(), "run-fail-1")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Fatalf("expected status failed_resumable, got %s", r.Status)
	}
	if r.Checkpoint == nil {
		t.Fatal("expected checkpoint to be preserved on failed_resumable")
	}
	if r.Checkpoint.NodeID != "step_b" {
		t.Fatalf("expected checkpoint at step_b (failing node), got %s", r.Checkpoint.NodeID)
	}
	if r.Error == "" {
		t.Fatal("expected error message to be preserved")
	}
}

// ---------------------------------------------------------------------------
// Test: resume from failed_resumable re-executes the failed node
// ---------------------------------------------------------------------------

func TestResumeFromFailed(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "resume_fail_test",
		Entry: "step_a",
		Nodes: map[string]ir.Node{
			"step_a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_a"}},
			"step_b": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_b"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "step_a", To: "step_b"},
			{From: "step_b", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	callCount := 0
	exec := newStubExecutor()
	exec.on("step_a", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"result": "ok"}, nil
	})
	exec.on("step_b", func(_ map[string]any) (map[string]any, error) {
		callCount++
		if callCount == 1 {
			return nil, fmt.Errorf("transient failure")
		}
		return map[string]any{"result": "success"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	// First run: step_b fails.
	err := eng.Run(context.Background(), "run-resume-fail", nil)
	if err == nil {
		t.Fatal("expected error from failed node")
	}

	r, _ := s.LoadRun(context.Background(), "run-resume-fail")
	if r.Status != store.RunStatusFailedResumable {
		t.Fatalf("expected failed_resumable, got %s", r.Status)
	}

	// Resume: step_b should succeed this time.
	err = eng.Resume(context.Background(), "run-resume-fail", nil)
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	r, _ = s.LoadRun(context.Background(), "run-resume-fail")
	if r.Status != store.RunStatusFinished {
		t.Fatalf("expected finished after resume, got %s", r.Status)
	}

	// step_b should have been called exactly 2 times (1 fail + 1 success).
	if callCount != 2 {
		t.Fatalf("expected step_b to be called 2 times, got %d", callCount)
	}
}

// Cloud-shaped resume: the cloud publisher flips the run to `queued`
// BEFORE the runner claims the resume message (queue-depth visibility),
// so by the time Engine.Resume loads the run its resumable status is
// gone. The engine must route on the checkpoint evidence instead of
// rejecting the status — this was live-broken (every cloud resume
// parked on the DLQ with `cannot resume run ... with status "queued"`).
func TestResumeFromFailed_QueuedByCloudPublisher(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "resume_queued_test",
		Entry: "step_a",
		Nodes: map[string]ir.Node{
			"step_a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_a"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "step_a", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	callCount := 0
	exec := newStubExecutor()
	exec.on("step_a", func(_ map[string]any) (map[string]any, error) {
		callCount++
		if callCount == 1 {
			return nil, fmt.Errorf("transient failure")
		}
		return map[string]any{"result": "success"}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	if err := eng.Run(context.Background(), "run-resume-queued", nil); err == nil {
		t.Fatal("expected error from failed node")
	}
	// Simulate cloudpublisher.SubmitResume's pre-claim flip.
	if err := s.UpdateRunStatus(context.Background(), "run-resume-queued", store.RunStatusQueued, ""); err != nil {
		t.Fatalf("flip to queued: %v", err)
	}

	if err := eng.Resume(context.Background(), "run-resume-queued", nil); err != nil {
		t.Fatalf("resume of publisher-queued run failed: %v", err)
	}
	r, _ := s.LoadRun(context.Background(), "run-resume-queued")
	if r.Status != store.RunStatusFinished {
		t.Fatalf("expected finished after queued resume, got %s", r.Status)
	}
}

// A queued run with NO checkpoint models a runner-side pre-first-node
// failure (e.g. clone-prep) that the cloud publisher flipped to queued on
// resume: there is nothing to resume FROM, so it must restart from entry
// and run — not error. (A fresh unclaimed launch never reaches Engine.Resume
// — the runner routes it through Run, and validateResumable rejects resuming
// a plain queued run at the server.)
func TestResume_QueuedWithoutCheckpointRestartsFromEntry(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "queued_no_cp",
		Entry: "only",
		Nodes: map[string]ir.Node{
			"only": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "only"}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "only", To: "done"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
	ran := 0
	exec := newStubExecutor()
	exec.on("only", func(_ map[string]any) (map[string]any, error) {
		ran++
		return map[string]any{"ok": true}, nil
	})
	s := tmpStore(t)
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-queued-nocp", "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// A pre-engine failure never wrote a checkpoint; the publisher flips
	// the run to queued on resume.
	if err := s.UpdateRunStatus(ctx, "run-queued-nocp", store.RunStatusQueued, ""); err != nil {
		t.Fatalf("flip to queued: %v", err)
	}
	if err := New(wf, s, exec).Resume(ctx, "run-queued-nocp", nil); err != nil {
		t.Fatalf("resume of queued no-checkpoint run failed: %v", err)
	}
	if ran != 1 {
		t.Fatalf("entry node ran %d times, want 1 (restart from entry)", ran)
	}
	r, _ := s.LoadRun(ctx, "run-queued-nocp")
	if r.Status != store.RunStatusFinished {
		t.Fatalf("expected finished, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: force resume bypasses workflow hash check
// ---------------------------------------------------------------------------

func TestForceResumeBypassesHashCheck(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "force_test",
		Entry: "step_a",
		Nodes: map[string]ir.Node{
			"step_a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_a"}},
			"step_b": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_b"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "step_a", To: "step_b"},
			{From: "step_b", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}

	callCount := 0
	exec := newStubExecutor()
	exec.on("step_a", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"result": "ok"}, nil
	})
	exec.on("step_b", func(_ map[string]any) (map[string]any, error) {
		callCount++
		if callCount == 1 {
			return nil, fmt.Errorf("transient failure")
		}
		return map[string]any{"result": "ok"}, nil
	})

	s := tmpStore(t)

	// Run with hash "aaa".
	eng := New(wf, s, exec, WithWorkflowHash("aaaa_original_hash"))
	err := eng.Run(context.Background(), "run-force", nil)
	if err == nil {
		t.Fatal("expected error")
	}

	// Resume with different hash — should fail without force.
	eng2 := New(wf, s, exec, WithWorkflowHash("bbbb_modified_hash"))
	err = eng2.Resume(context.Background(), "run-force", nil)
	if err == nil {
		t.Fatal("expected hash mismatch error")
	}
	if !strings.Contains(err.Error(), "workflow source has changed") {
		t.Fatalf("expected hash mismatch error, got: %v", err)
	}

	// Resume with force — should succeed.
	eng3 := New(wf, s, exec, WithWorkflowHash("bbbb_modified_hash"), WithForceResume(true))
	err = eng3.Resume(context.Background(), "run-force", nil)
	if err != nil {
		t.Fatalf("force resume failed: %v", err)
	}

	r, _ := s.LoadRun(context.Background(), "run-force")
	if r.Status != store.RunStatusFinished {
		t.Fatalf("expected finished, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: resume with non-existent run returns error
// ---------------------------------------------------------------------------

func TestResumeNonExistentRun(t *testing.T) {
	wf := humanWorkflow()
	exec := newStubExecutor()
	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Resume(context.Background(), "no-such-run", map[string]any{})
	if err == nil {
		t.Fatal("expected error when resuming non-existent run")
	}
}

// ===========================================================================
// Human auto_answer mode tests
// ===========================================================================

// humanModeWorkflow builds: agent -> human(mode) -> agent -> done
func humanModeWorkflow(mode ir.InteractionMode) *ir.Workflow {
	return &ir.Workflow{
		Name:  "human_mode_test",
		Entry: "analyze",
		Nodes: map[string]ir.Node{
			"analyze":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "analyze"}},
			"review":    &ir.HumanNode{BaseNode: ir.BaseNode{ID: "review"}, SchemaFields: ir.SchemaFields{OutputSchema: "review_output"}, InteractionFields: ir.InteractionFields{Interaction: mode}, Model: "test-model"},
			"integrate": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "integrate"}},
			"done":      &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "analyze", To: "review"},
			{From: "review", To: "integrate"},
			{From: "integrate", To: "done"},
		},
		Schemas: map[string]*ir.Schema{
			"review_output": {Name: "review_output", Fields: []*ir.SchemaField{
				{Name: "approved", Type: ir.FieldTypeBool},
				{Name: "reason", Type: ir.FieldTypeString},
			}},
		},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
}

func TestHumanAutoAnswer(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLM)
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "all good"}, nil
	})
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"approved": true, "reason": "auto-approved"}, nil
	})
	exec.on("integrate", func(input map[string]any) (map[string]any, error) {
		return map[string]any{"done": true}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-auto", nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	// Run should complete without pausing.
	r, err := s.LoadRun(context.Background(), "run-auto")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}
}

func TestHumanAutoAnswerPublishArtifact(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLM)
	wf.Nodes["review"].(*ir.HumanNode).Publish = "review_artifact"

	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "all good"}, nil
	})
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"approved": true, "reason": "auto-approved"}, nil
	})
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"done": true}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-auto-pub", nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	// Verify artifact was persisted.
	art, err := s.LoadArtifact(context.Background(), "run-auto-pub", "review", 0)
	if err != nil {
		t.Fatalf("load artifact: %v", err)
	}
	if art.Data["approved"] != true {
		t.Errorf("expected approved=true in artifact, got %v", art.Data["approved"])
	}
}

// ===========================================================================
// Human auto_or_pause mode tests
// ===========================================================================

func TestHumanAutoOrPause_Proceeds(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "straightforward"}, nil
	})
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{
			"needs_human_input": false,
			"approved":          true,
			"reason":            "auto-decided",
		}, nil
	})
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"done": true}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-aop-proceed", nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-aop-proceed")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished, got %s", r.Status)
	}

	// Verify needs_human_input was stripped from output.
	events, err := s.LoadEvents(context.Background(), "run-aop-proceed")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	// Should not find any pause events.
	for _, ev := range events {
		if ev.Type == store.EventRunPaused {
			t.Error("unexpected run_paused event")
		}
	}
}

func TestHumanAutoOrPause_Pauses(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "complex change"}, nil
	})
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{
			"needs_human_input": true,
			"approved":          false,
			"reason":            "too complex for auto",
		}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-aop-pause", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	// Verify run is paused.
	r, err := s.LoadRun(context.Background(), "run-aop-pause")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected status paused_waiting_human, got %s", r.Status)
	}

	// Now resume with human answers.
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"done": true}, nil
	})

	answers := map[string]any{"approved": true, "reason": "human approved"}
	err = eng.Resume(context.Background(), "run-aop-pause", answers)
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	r, err = s.LoadRun(context.Background(), "run-aop-pause")
	if err != nil {
		t.Fatalf("load run after resume: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected status finished after resume, got %s", r.Status)
	}
}

// The llm half of llm_or_human is an optimization; when it cannot run at all
// (no credential for the direct generation path, a provider outage, a bad
// model spec) the node must degrade to its HUMAN half, not kill the run — the
// failure hits at the exact moment a hand-over was warranted. Observed in
// production 2026-08-04: Vetty's first-ever escalation died on a 401 instead
// of asking the operator.
func TestHumanAutoOrPause_LLMFailureFallsBackToHumanPause(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "complex change"}, nil
	})
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return nil, errors.New(`model: invalid spec "claude-opus-5" (expected "provider/model-id")`)
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-aop-llmfail", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused (the human half), got: %v", err)
	}
	r, err := s.LoadRun(context.Background(), "run-aop-llmfail")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("expected paused_waiting_human, got %s", r.Status)
	}
	// The degradation is visible, never silent.
	events, err := s.LoadEvents(context.Background(), "run-aop-llmfail")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	seen := false
	for _, ev := range events {
		if ev.Type == store.EventNodeRecovery {
			seen = true
		}
	}
	if !seen {
		t.Error("no node_recovery event — the llm-half failure degraded silently")
	}

	// The human answers, the run completes: the node did its job.
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"done": true}, nil
	})
	if err := eng.Resume(context.Background(), "run-aop-llmfail",
		map[string]any{"approved": true, "reason": "human approved"}); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	r, err = s.LoadRun(context.Background(), "run-aop-llmfail")
	if err != nil {
		t.Fatalf("load run after resume: %v", err)
	}
	if r.Status != store.RunStatusFinished {
		t.Errorf("expected finished after the human answered, got %s", r.Status)
	}
}

// A run being cancelled mid-llm-half is a stop, not a helper failure — it
// must NOT be converted into a pause.
func TestHumanAutoOrPause_CancellationStillFails(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
	exec := newStubExecutor()
	exec.on("analyze", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "s"}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		cancel()
		return nil, context.Canceled
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)
	err := eng.Run(ctx, "run-aop-cancel", nil)
	if errors.Is(err, ErrRunPaused) {
		t.Fatal("a cancellation was converted into a human pause")
	}
	if err == nil {
		t.Fatal("expected an error from the cancelled run")
	}
}

// ---------------------------------------------------------------------------
// formatOutputPreview tests
// ---------------------------------------------------------------------------

func TestFormatOutputPreview(t *testing.T) {
	tests := []struct {
		name string
		data map[string]any
		want string // substring that must appear (empty = expect empty result)
	}{
		{
			name: "nil data",
			data: nil,
			want: "",
		},
		{
			name: "empty data",
			data: map[string]any{},
			want: "",
		},
		{
			name: "only internal fields",
			data: map[string]any{
				"output": map[string]any{
					"_tokens": 100,
					"_model":  "gpt-4",
				},
			},
			want: "",
		},
		{
			name: "text-only output",
			data: map[string]any{
				"output": map[string]any{
					"text":    "Here is my analysis of the code.",
					"_tokens": 200,
				},
			},
			want: "Here is my analysis of the code.",
		},
		{
			name: "structured judge output",
			data: map[string]any{
				"output": map[string]any{
					"verdict":    "rejected",
					"reasoning":  "Missing error handling",
					"confidence": 0.85,
					"_tokens":    450,
					"_model":     "claude",
				},
			},
			want: "verdict: rejected",
		},
		{
			name: "structured judge reasoning appears",
			data: map[string]any{
				"output": map[string]any{
					"verdict":   "rejected",
					"reasoning": "Missing error handling",
					"_tokens":   450,
				},
			},
			want: "reasoning: Missing error handling",
		},
		{
			name: "verdict before reasoning in order",
			data: map[string]any{
				"output": map[string]any{
					"reasoning": "some reason",
					"verdict":   "approved",
					"_tokens":   100,
				},
			},
			want: "verdict: approved\nreasoning: some reason",
		},
		{
			name: "router single route (no output wrapper)",
			data: map[string]any{
				"selected_route": "fix_agent",
				"reasoning":      "Issues found",
			},
			want: "selected_route: fix_agent",
		},
		{
			name: "router multi route",
			data: map[string]any{
				"selected_routes": []any{"agent_a", "agent_b"},
				"reasoning":       "Both needed",
			},
			want: "selected_routes: [agent_a, agent_b]",
		},
		{
			name: "boolean field",
			data: map[string]any{
				"output": map[string]any{
					"approved": true,
					"feedback": "Looks good",
					"_tokens":  100,
				},
			},
			want: "approved: true",
		},
		{
			name: "long text is truncated",
			data: map[string]any{
				"output": map[string]any{
					"text":    strings.Repeat("x", 1600),
					"_tokens": 100,
				},
			},
			want: "...[truncated]",
		},
		{
			name: "newlines preserved in text output",
			data: map[string]any{
				"output": map[string]any{
					"text":    "line1\nline2\nline3",
					"_tokens": 100,
				},
			},
			want: "line1\nline2\nline3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatOutputPreview(tt.data)
			if tt.want == "" {
				if got != "" {
					t.Errorf("expected empty string, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Errorf("expected result to contain %q, got %q", tt.want, got)
			}
		})
	}
}

// ===========================================================================
// Phase 5: Interaction model tests
// ===========================================================================

// interactionWorkflow builds a workflow where an agent node has interaction mode
// set, allowing it to request user interaction during delegate execution.
func interactionWorkflow(interaction ir.InteractionMode) *ir.Workflow {
	return &ir.Workflow{
		Name:  "interaction_test",
		Entry: "worker",
		Nodes: map[string]ir.Node{
			"worker": &ir.AgentNode{
				BaseNode:          ir.BaseNode{ID: "worker"},
				InteractionFields: ir.InteractionFields{Interaction: interaction},
			},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "worker", To: "done"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
}

// ---------------------------------------------------------------------------
// Test: InteractionHuman — ErrNeedsInteraction pauses the run
// ---------------------------------------------------------------------------

func TestInteractionHumanPauses(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)

	exec := newStubExecutor()
	exec.on("worker", func(_ map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID:    "worker",
			Questions: map[string]any{"approval": "Do you approve this change?"},
			SessionID: "session-abc",
			Backend:   "claude_code",
		}
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-interact-human", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused, got: %v", err)
	}

	// Verify run status is paused.
	r, err := s.LoadRun(context.Background(), "run-interact-human")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected status paused_waiting_human, got %s", r.Status)
	}

	// Verify interaction was created with the delegate's questions.
	if r.Checkpoint == nil {
		t.Fatal("expected checkpoint")
	}
	interaction, err := s.LoadInteraction(context.Background(), "run-interact-human", r.Checkpoint.InteractionID)
	if err != nil {
		t.Fatalf("load interaction: %v", err)
	}
	if interaction.Questions["approval"] != "Do you approve this change?" {
		t.Errorf("questions[approval] = %v, want 'Do you approve this change?'", interaction.Questions["approval"])
	}

	// Verify human_input_requested event has delegate source info.
	events, err := s.LoadEvents(context.Background(), "run-interact-human")
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	var foundHumanInput bool
	for _, evt := range events {
		if evt.Type == store.EventHumanInputRequested {
			foundHumanInput = true
			if evt.Data["source"] != "delegate" {
				t.Errorf("event source = %v, want 'delegate'", evt.Data["source"])
			}
			if evt.Data["backend"] != "claude_code" {
				t.Errorf("event backend = %v, want 'claude_code'", evt.Data["backend"])
			}
		}
	}
	if !foundHumanInput {
		t.Error("expected human_input_requested event")
	}
}

// ---------------------------------------------------------------------------
// Test: InteractionLLM — falls back to pause with stub executor
// (real LLM path requires ClawExecutor which is integration-level)
// ---------------------------------------------------------------------------

func TestInteractionLLMAutoRespond(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionLLM)

	exec := newStubExecutor()
	exec.on("worker", func(_ map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID:    "worker",
			Questions: map[string]any{"input": "What branch should I work on?"},
			SessionID: "session-def",
			Backend:   "claude_code",
		}
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-interact-llm", nil)
	// With a stub executor (not ClawExecutor), InteractionLLM falls back
	// to pause — this verifies the fallback path is wired correctly.
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused (fallback), got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-interact-llm")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected paused_waiting_human, got %s", r.Status)
	}
}

// ---------------------------------------------------------------------------
// Test: InteractionLLMOrHuman — falls back to pause with stub executor
// ---------------------------------------------------------------------------

func TestInteractionLLMOrHumanEscalation(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionLLMOrHuman)

	exec := newStubExecutor()
	exec.on("worker", func(_ map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID:    "worker",
			Questions: map[string]any{"decision": "Should we proceed with the deployment?"},
			SessionID: "session-ghi",
			Backend:   "codex",
		}
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-interact-llm-or-human", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused (fallback), got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-interact-llm-or-human")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("expected paused_waiting_human, got %s", r.Status)
	}

	// Verify interaction was created.
	if r.Checkpoint == nil {
		t.Fatal("expected checkpoint")
	}
	interaction, err := s.LoadInteraction(context.Background(), "run-interact-llm-or-human", r.Checkpoint.InteractionID)
	if err != nil {
		t.Fatalf("load interaction: %v", err)
	}
	if interaction.Questions["decision"] != "Should we proceed with the deployment?" {
		t.Errorf("questions mismatch: %v", interaction.Questions)
	}
}

// ---------------------------------------------------------------------------
// Test: InteractionNone — ErrNeedsInteraction causes an error, not a pause
// ---------------------------------------------------------------------------

func TestInteractionNoneRejects(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionNone)

	exec := newStubExecutor()
	exec.on("worker", func(_ map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID:    "worker",
			Questions: map[string]any{"input": "unexpected question"},
			SessionID: "session-jkl",
			Backend:   "claude_code",
		}
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-interact-none", nil)
	if err == nil {
		t.Fatal("expected error for InteractionNone with ErrNeedsInteraction")
	}
	if errors.Is(err, ErrRunPaused) {
		t.Fatal("InteractionNone should NOT pause — it should fail")
	}
	// Should contain the error message about interaction: none.
	if !strings.Contains(err.Error(), "interaction: none") {
		t.Errorf("error should mention interaction: none, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Test: ask_user pause → resume → re-invoke relays prior Q/A back into input
// ---------------------------------------------------------------------------
//
// Verifies the contract iterion adds on top of claw-code-go's native
// ask_user tool: when an LLM calls ask_user mid-run, iterion pauses,
// the dev answers, and the node is re-invoked with both the answer
// (under delegate.AskUserQuestionKey) and the prior question text
// (under the runtime's reserved relay keys) merged into nodeInput.
// Without this relay, claw's stateless re-invocation would lose the
// thread and the LLM might call ask_user with the same question.
func TestInteractionAskUserRelaysPriorQA(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)

	exec := newStubExecutor()
	calls := 0
	var secondCallInput map[string]any
	exec.on("worker", func(input map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			// First invocation: simulate the claw backend converting an
			// ErrAskUser from the tool loop into _needs_interaction.
			return nil, &model.ErrNeedsInteraction{
				NodeID:    "worker",
				Questions: map[string]any{delegate.AskUserQuestionKey: "Which env: staging or prod?"},
				Backend:   "claw",
			}
		}
		// Second invocation (after resume): record the input and return success.
		secondCallInput = input
		return map[string]any{"text": "ok", "_tokens": 10}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-ask-user", nil)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused on first call, got: %v", err)
	}

	// Resume with the dev's answer.
	err = eng.Resume(context.Background(), "run-ask-user", map[string]any{
		delegate.AskUserQuestionKey: "staging",
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if calls != 2 {
		t.Fatalf("worker called %d times, want 2", calls)
	}

	// The answer must arrive under the canonical key.
	if got := secondCallInput[delegate.AskUserQuestionKey]; got != "staging" {
		t.Errorf("input[%q] = %v, want %q", delegate.AskUserQuestionKey, got, "staging")
	}

	// The prior question and answer must be relayed under the reserved
	// keys so the executor can prepend a [PRIOR INTERACTION] block to
	// the user prompt.
	if got := secondCallInput[delegate.PriorAskUserQuestionKey]; got != "Which env: staging or prod?" {
		t.Errorf("input[%q] = %v, want %q", delegate.PriorAskUserQuestionKey, got, "Which env: staging or prod?")
	}
	if got := secondCallInput[delegate.PriorAskUserAnswerKey]; got != "staging" {
		t.Errorf("input[%q] = %v, want %q", delegate.PriorAskUserAnswerKey, got, "staging")
	}
}

func TestInteractionCustomAnswerRelayedToExecutorPrompt(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)

	exec := newStubExecutor()
	calls := 0
	var secondCallInput map[string]any
	exec.on("worker", func(input map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID: "worker",
				Questions: map[string]any{
					"active_editor_document": "Send the active editor document.",
				},
				Backend: "claw",
			}
		}
		secondCallInput = input
		return map[string]any{"text": "ok", "_tokens": 10}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run-custom-interaction", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: got %v, want ErrRunPaused", err)
	}
	answer := "<active-editor-document>{}</active-editor-document>\ncorrige le buffer"
	if err := eng.Resume(context.Background(), "run-custom-interaction", map[string]any{
		"active_editor_document": answer,
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	questions, _ := secondCallInput[delegate.PriorInteractionQuestionsKey].(map[string]any)
	answers, _ := secondCallInput[delegate.PriorInteractionAnswersKey].(map[string]any)
	if got := questions["active_editor_document"]; got != "Send the active editor document." {
		t.Errorf("relayed question = %v", got)
	}
	if got := answers["active_editor_document"]; got != answer {
		t.Errorf("relayed answer = %v", got)
	}
}

// ---------------------------------------------------------------------------
// Test: ask_user pause persists the backend conversation + pending tool_use ID
// ---------------------------------------------------------------------------
//
// Verifies L1 (mid-tool-loop resume): when the claw backend captures the
// LLM's pre-pause conversation and pending tool_use, the runtime stores
// the opaque blob in the checkpoint and re-injects it into nodeInput on
// resume so the executor can route the Task into the backend's resume
// path. This avoids losing the LLM's mid-loop state across pauses.
func TestClawPermissionPausePersistsExactInput(t *testing.T) {
	ctx := context.Background()
	wf := interactionWorkflow(ir.InteractionHuman)
	exec := newStubExecutor()
	const input = `{"weight":9007199254740993}`
	exec.on("worker", func(map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID: "worker", Backend: delegate.BackendClaw,
			Questions:        map[string]any{delegate.AskUserQuestionKey: "Approve the label?", "_permission": map[string]any{"tool": "choose_label"}},
			PermissionInput:  json.RawMessage(input),
			Conversation:     json.RawMessage(`[{"role":"assistant","content":[{"type":"tool_use","id":"choose-label","name":"choose_label","input":` + input + `}]}]`),
			PendingToolUseID: "choose-label",
		}
	})
	s := tmpStore(t)
	const id = "run-exact-permission-pause"
	if err := New(wf, s, exec).Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: got %v, want ErrRunPaused", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil {
		t.Fatal("checkpoint missing after permission pause")
	}
	var args struct {
		Weight json.Number `json:"weight"`
	}
	if err := json.Unmarshal(r.Checkpoint.BackendPermissionInput, &args); err != nil || args.Weight != "9007199254740993" {
		t.Fatalf("checkpoint permission input = %s, decode error = %v", r.Checkpoint.BackendPermissionInput, err)
	}
	firstID := r.Checkpoint.InteractionID
	if err := New(wf, s, exec).Resume(ctx, id, map[string]any{delegate.AskUserQuestionKey: "deny"}); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Resume: got %v, want a second permission pause", err)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.InteractionID == "" || r.Checkpoint.InteractionID == firstID {
		t.Fatal("the second permission pause did not get its own interaction")
	}
}

// A claw permission pause checkpointed before exact approvals carries no
// captured input: a plain "allow" cannot authorize the exact call anymore,
// and must be refused with the workable answers instead of reaching the
// model as a denial.
func TestClawLegacyPermissionPauseRefusesBareAllow(t *testing.T) {
	ctx := context.Background()
	wf := interactionWorkflow(ir.InteractionHuman)
	exec := newStubExecutor()
	calls := 0
	exec.on("worker", func(map[string]any) (map[string]any, error) {
		calls++
		return nil, &model.ErrNeedsInteraction{
			NodeID: "worker", Backend: delegate.BackendClaw,
			Questions: map[string]any{
				delegate.AskUserQuestionKey:     "Approve the label?",
				permission.InteractionMarkerKey: permission.Marker("choose_label", map[string]any{"label": "cyan"}, ""),
			},
		}
	})
	s := tmpStore(t)
	const id = "run-legacy-claw-pause"
	if err := New(wf, s, exec).Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: got %v, want ErrRunPaused", err)
	}
	err := New(wf, s, exec).Resume(ctx, id, map[string]any{delegate.AskUserQuestionKey: "allow"})
	if err == nil || !strings.Contains(err.Error(), "allow always") || calls != 1 {
		t.Fatalf("bare allow = %v (node calls %d), want a refusal naming 'allow always' without re-running the node", err, calls)
	}
}

func TestInteractionAskUserPersistsConversation(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)

	persistedConv := json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_42","name":"ask_user","input":{"question":"Which env?"}}]}]`)

	exec := newStubExecutor()
	calls := 0
	var secondCallInput map[string]any
	exec.on("worker", func(input map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID:           "worker",
				Questions:        map[string]any{delegate.AskUserQuestionKey: "Which env?"},
				Backend:          "claw",
				Conversation:     persistedConv,
				PendingToolUseID: "toolu_42",
			}
		}
		secondCallInput = input
		return map[string]any{"text": "ok", "_tokens": 10}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	if err := eng.Run(context.Background(), "run-ask-user-persist", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused on first call, got: %v", err)
	}

	// Checkpoint should carry the conversation + pending tool_use ID.
	r, err := s.LoadRun(context.Background(), "run-ask-user-persist")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Checkpoint == nil {
		t.Fatal("checkpoint is nil after pause")
	}
	if !sameJSON(t, r.Checkpoint.BackendConversation, persistedConv) {
		t.Errorf("checkpoint.BackendConversation = %s, want (semantically) %s", r.Checkpoint.BackendConversation, persistedConv)
	}
	if r.Checkpoint.BackendPendingToolUseID != "toolu_42" {
		t.Errorf("checkpoint.BackendPendingToolUseID = %q, want %q", r.Checkpoint.BackendPendingToolUseID, "toolu_42")
	}

	if err := eng.Resume(context.Background(), "run-ask-user-persist", map[string]any{
		delegate.AskUserQuestionKey: "staging",
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	// Second call should see the resume-mode keys merged into nodeInput.
	gotConv, ok := secondCallInput[delegate.ResumeConversationKey].(json.RawMessage)
	if !ok {
		t.Fatalf("input[%q] missing or wrong type: %T", delegate.ResumeConversationKey, secondCallInput[delegate.ResumeConversationKey])
	}
	if !sameJSON(t, gotConv, persistedConv) {
		t.Errorf("input[%q] = %s, want (semantically) %s", delegate.ResumeConversationKey, gotConv, persistedConv)
	}
	if got := secondCallInput[delegate.ResumePendingToolUseIDKey]; got != "toolu_42" {
		t.Errorf("input[%q] = %v, want %q", delegate.ResumePendingToolUseIDKey, got, "toolu_42")
	}
	if got := secondCallInput[delegate.ResumeAnswerKey]; got != "staging" {
		t.Errorf("input[%q] = %v, want %q", delegate.ResumeAnswerKey, got, "staging")
	}
}

// TestInteractionAskUserPersistsSessionStranding pins the #2461 carriage at
// the runtime's own seam: a pause whose conversation is a stranded crossing's
// own turns checkpoints the fact beside it, and the resume hands it back to
// the executor so the resumed crossing keeps its captures out of the session
// store.
func TestInteractionAskUserPersistsSessionStranding(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)

	persistedConv := json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_42","name":"ask_user","input":{"question":"Which env?"}}]}]`)

	exec := newStubExecutor()
	calls := 0
	var secondCallInput map[string]any
	exec.on("worker", func(input map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID:           "worker",
				Questions:        map[string]any{delegate.AskUserQuestionKey: "Which env?"},
				Backend:          "claw",
				Conversation:     persistedConv,
				PendingToolUseID: "toolu_42",
				SessionStranded:  true,
			}
		}
		secondCallInput = input
		return map[string]any{"text": "ok", "_tokens": 10}, nil
	})

	s := tmpStore(t)
	eng := New(wf, s, exec)

	if err := eng.Run(context.Background(), "run-ask-user-stranded", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected ErrRunPaused on first call, got: %v", err)
	}

	r, err := s.LoadRun(context.Background(), "run-ask-user-stranded")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Checkpoint == nil {
		t.Fatal("checkpoint is nil after pause")
	}
	if !r.Checkpoint.BackendSessionStranded {
		t.Error("checkpoint dropped the stranding fact the pause carried — the resume cannot know the conversation is a stranded crossing's own")
	}

	if err := eng.Resume(context.Background(), "run-ask-user-stranded", map[string]any{
		delegate.AskUserQuestionKey: "staging",
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if got := secondCallInput[delegate.ResumeSessionStrandedKey]; got != true {
		t.Errorf("resumed node input[%q] = %v, want true — the stranded crossing's captures would rejoin the session", delegate.ResumeSessionStrandedKey, got)
	}
	if _, ok := secondCallInput[delegate.ResumeConversationKey].(json.RawMessage); !ok {
		t.Errorf("input[%q] missing or wrong type: %T", delegate.ResumeConversationKey, secondCallInput[delegate.ResumeConversationKey])
	}
}

// TestInteractionDepthGuardFailsRunaway verifies the maxInteractionDepth
// guard: a run whose initial dispatch already exceeds the cap is failed
// with a structured checkpoint rather than recursing further. The guard
// is the first thing handleNeedsInteraction does, so it fires regardless
// of the executor type — calling it directly with depth > max is enough
// to exercise the path.
func TestInteractionDepthGuardFailsRunaway(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)
	exec := newStubExecutor()
	s := tmpStore(t)
	eng := New(wf, s, exec)

	// Bootstrap a runState the same way Run() would so failRunWithCheckpoint
	// has a coherent state to persist. The store needs the run to exist.
	if _, err := s.CreateRun(context.Background(), "run-depth-guard", wf.Name, nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	rs := eng.newRunState("run-depth-guard", nil)
	rs.ctx = context.Background()
	rs.vars = map[string]any{}

	node := wf.Nodes["worker"]
	ni := &model.ErrNeedsInteraction{NodeID: "worker", Questions: map[string]any{"q": "?"}}

	err := eng.handleNeedsInteraction(context.Background(), rs, "worker", node, ni, maxInteractionDepth+1)
	if err == nil {
		t.Fatal("expected non-nil error when depth exceeds maxInteractionDepth")
	}
	if !strings.Contains(err.Error(), "interaction recursion depth") {
		t.Errorf("error should mention recursion depth, got: %v", err)
	}

	r, loadErr := s.LoadRun(context.Background(), "run-depth-guard")
	if loadErr != nil {
		t.Fatalf("LoadRun: %v", loadErr)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Errorf("expected failed_resumable, got %s", r.Status)
	}
}

// A run routed to the DSL fail node is terminal — status failed, no
// auto-resume — but keeps its checkpoint: the graph abandoning a run is
// not a crash, the on-disk state is coherent, and an explicit operator
// rewind must stay possible.
func TestFailNodePreservesCheckpoint(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "wf-fail-node",
		Entry: "step",
		Nodes: map[string]ir.Node{
			"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}},
			"fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges: []*ir.Edge{
			{From: "step", To: "fail"},
		},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
	}

	s := tmpStore(t)
	exec := newStubExecutor()
	exec.on("step", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"value": "paid-for-output"}, nil
	})
	eng := New(wf, s, exec)

	err := eng.Run(context.Background(), "run-fail-node", nil)
	if err == nil {
		t.Fatal("expected a terminal error from the fail node, got nil")
	}

	r, loadErr := s.LoadRun(context.Background(), "run-fail-node")
	if loadErr != nil {
		t.Fatalf("LoadRun: %v", loadErr)
	}
	if r.Status != store.RunStatusFailed {
		t.Errorf("Status = %q, want failed (terminal, NOT failed_resumable)", r.Status)
	}
	if r.Checkpoint == nil {
		t.Fatal("Checkpoint = nil after fail node, want preserved for rewind")
	}
	if r.Checkpoint.NodeID != "fail" {
		t.Errorf("Checkpoint.NodeID = %q, want fail", r.Checkpoint.NodeID)
	}
	if got := r.Checkpoint.Outputs["step"]["value"]; got != "paid-for-output" {
		t.Errorf("Checkpoint.Outputs[step].value = %v, want paid-for-output", got)
	}
}

// sameJSON returns true when two JSON byte slices encode the same value
// regardless of whitespace formatting (run.json round-trips through
// MarshalIndent on disk).
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("invalid JSON a: %v", err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("invalid JSON b: %v", err)
	}
	ac, _ := json.Marshal(av)
	bc, _ := json.Marshal(bv)
	return string(ac) == string(bc)
}
