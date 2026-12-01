package runner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/tool"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/expr"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// nodeFailExecutor fails the nodes it names with the error given, and
// passes every other node.
type nodeFailExecutor map[string]error

func (x nodeFailExecutor) Execute(_ context.Context, node ir.Node, _ map[string]any) (map[string]any, error) {
	if err := x[node.NodeID()]; err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// twoNodeWorkflow runs first, then second, then ends.
func twoNodeWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:  "two",
		Entry: "first",
		Nodes: map[string]ir.Node{
			"first":  &ir.AgentNode{BaseNode: ir.BaseNode{ID: "first"}},
			"second": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "second"}},
			"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "first", To: "second"}, {From: "second", To: "done"}},
	}
}

// branchFailWorkflow fans out to a branch that reaches a `fail` node coded
// code (empty: the generic FAIL_NODE) and a branch that waits for it.
func branchFailWorkflow(t *testing.T, code string) *ir.Workflow {
	t.Helper()
	stop, err := expr.Parse("true")
	if err != nil {
		t.Fatal(err)
	}
	return &ir.Workflow{
		Name:  "branch_fail",
		Entry: "fork",
		Nodes: map[string]ir.Node{
			"fork":    &ir.RouterNode{BaseNode: ir.BaseNode{ID: "fork"}, RouterMode: ir.RouterFanOutAll},
			"guard":   &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "guard"}, Exprs: []*ir.ComputeExpr{{Key: "stop", AST: stop, Raw: "true"}}},
			"collect": &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "collect"}, AwaitMode: ir.AwaitWaitAll, Exprs: []*ir.ComputeExpr{{Key: "stop", AST: stop, Raw: "true"}}},
			"refuse":  &ir.FailNode{BaseNode: ir.BaseNode{ID: "refuse"}, Code: code},
			"done":    &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "fork", To: "guard"},
			{From: "guard", To: "refuse", Condition: "stop"},
			{From: "guard", To: "collect", IsElse: true},
			{From: "collect", To: "done"},
		},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
		Budget: &ir.Budget{MaxParallelBranches: 2},
	}
}

// The park hook follows the runner's verdict on the error the engine really
// returns: the real engine parks the run, the real hook decides, and the
// delivery's own classifier reads the error engine.Run returned. A park the
// runner acks on the spot — a deliberate `fail` reached in a branch or in a
// sub-bot's child, whatever code it declares, a trust refusal — holds no
// place, so a newcomer on the capped key is admitted; a node's failure the
// queue redelivers holds it. Red when the hook decides on the park's code
// alone, or when the engine hands the hook another error than the one it
// returns (#3898).
func TestCapacityParkHook_FollowsTheRunnerOnTheErrorTheEngineReturns(t *testing.T) {
	deliberate := func(code store.FailureCode) error {
		return &runtime.RuntimeError{Code: code, NodeID: "refuse", Message: "refused", Cause: runtime.ErrDeliberateFailure}
	}
	cases := []struct {
		name string
		wf   *ir.Workflow
		exec nodeFailExecutor
		held bool
	}{
		{"a branch's fail node with a declared code", branchFailWorkflow(t, "PLAN_BUDGET_EXHAUSTED"), nil, false},
		{"a branch's fail node with no code", branchFailWorkflow(t, ""), nil, false},
		{"a sub-bot child's fail node with a declared code", twoNodeWorkflow(), nodeFailExecutor{"second": deliberate("PLAN_BUDGET_EXHAUSTED")}, false},
		{"an untrusted workspace refused", twoNodeWorkflow(), nodeFailExecutor{"second": fmt.Errorf("node second: %w", delegate.ErrUntrustedWorkspaceRefused)}, false},
		{"a forked run's connection action refused", twoNodeWorkflow(), nodeFailExecutor{"second": &connection.TrustError{Action: "probe.issue.list", Alias: "main", Trust: connection.TrustOfRun(store.RunTrustFork)}}, false},
		{"a connection action under an unstated trust", twoNodeWorkflow(), nodeFailExecutor{"second": &connection.TrustError{Action: "probe.issue.close", Alias: "main", Trust: connection.TrustUnknown()}}, false},
		{"a host capability withdrawn", twoNodeWorkflow(), nodeFailExecutor{"second": fmt.Errorf("tool: %w", tool.ErrHostCapabilityWithdrawn)}, false},
		{"a node's failure", twoNodeWorkflow(), nodeFailExecutor{"second": errors.New("the model refused the call")}, true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID := fmt.Sprintf("verdict-%d", i)
			// The fixture's own run is the seed of the store; its place is
			// released so the engine's run takes capFP's only place.
			f := newGuardFixture(t, runID+"-seed", store.FailureInterrupted, "")
			if err := store.ReleaseReassertedHolds(idCtx(), store.AsCredSlotStore(f.fs), runID+"-seed",
				[]store.ReassertedHold{{CapacityHold: store.CapacityHold{Subject: capFP, Token: f.token}, At: f.token}}); err != nil {
				t.Fatalf("release the seed's place: %v", err)
			}
			msg := *f.msg
			msg.RunID = runID
			g := f.r.newCapacityGuard(&msg, 2, iterlog.Nop())
			fired := 0
			hook := func(ctx context.Context, code store.FailureCode, returned error) {
				fired++
				// The run holds the key's only place, as its admission left it.
				if err := f.fs.SetRunCredStamp(idCtx(), runID, store.RunCredStamp{Fingerprints: []string{capFP}}); err != nil {
					t.Fatalf("stamp: %v", err)
				}
				if adm, err := store.AsCredSlotStore(f.fs).ReserveCredSlot(idCtx(), capFP, runID, 1); err != nil || !adm.Granted {
					t.Fatalf("admission of %s: %+v %v", runID, adm, err)
				}
				g.onResumablePark(ctx, code, returned)
			}
			runErr := runtime.New(c.wf, f.fs, c.exec, runtime.WithOnResumablePark(hook)).Run(idCtx(), runID, nil)
			if fired != 1 {
				t.Fatalf("the park hook fired %d time(s) (run error %v), want the engine's one park", fired, runErr)
			}
			run, err := f.fs.LoadRun(idCtx(), runID)
			if err != nil {
				t.Fatal(err)
			}
			held := run.InCapacityTransit(time.Now())
			if reoffered := isNakAction(classifyExecResult(runErr, runID).action); held != reoffered {
				t.Fatalf("hold %v, runner re-offers %v (%s, run error %v): the hook and the delivery read the park differently", held, reoffered, run.FailureCode, runErr)
			}
			if held != c.held {
				t.Fatalf("hold %v, want %v (%s, run error %v)", held, c.held, run.FailureCode, runErr)
			}
			newcomer := runID + "-newcomer"
			credSlotRunFS(t, f.fs, newcomer)
			adm, err := store.AsCredSlotStore(f.fs).ReserveCredSlot(idCtx(), capFP, newcomer, 1)
			if err != nil || adm.Granted == held {
				t.Fatalf("a newcomer during the delivery's teardown: %+v %v, want granted %v", adm, err, !held)
			}
			g.endUnlessRedelivered(false)
		})
	}
}

// A park whose engine returns nothing beyond its code is judged on that code,
// as the delivery would judge a bare runtime error. A provider usage window
// counts as acked: the usage-window road arms its retry and acks before the
// classifier reads it. A DLQ park is never re-offered.
func TestCapacityParkHook_JudgesABareCodeAsTheRunnerDoes(t *testing.T) {
	for _, code := range store.ReservedFailureCodes {
		acked := !isNakAction(classifyExecResult(&runtime.RuntimeError{Code: code, Message: "probe"}, "run-verdict").action)
		if code == store.FailureUsageLimitBlocked {
			acked = true
		}
		if got := engineParkIsAckedOnTheSpot(code, nil); got != acked {
			t.Errorf("%s: hook acked %v, runner acked %v", code, got, acked)
		}
	}
	if !engineParkIsAckedOnTheSpot(store.FailureDLQParked, nil) {
		t.Error("a DLQ park started a transit: no delivery resumes it")
	}
}
