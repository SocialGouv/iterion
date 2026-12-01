package bots

import (
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/expr"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/SocialGouv/iterion/pkg/dsl/unit/unittest"
)

// A Revi run that held the merge-gate claim and did not answer it ends on a
// typed failure (#3913). publish_review runs against an endpoint answering
// the way the iterion server does, its output crosses the compiled edge into
// publish_health, and the compiled edges out of publish_health pick the end.
// Only a gate nobody will answer is the run's to type: deferred, superseded
// and refused gates are the server's, and a 502 whose body says the gate was
// posted is not a lost one.
//
// Mutants that turn it red: drop `answered_elsewhere` from publish_health (the
// deferred and refused rows end failed); drop the 502 body's gate fields from
// publish_review's HTTPError exit (the 502 that posted the gate ends failed).
func TestReviewPR_AGateNobodyAnswersTypesTheRun(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	const findings = `[{"file":"a.go","line":1,"title":"first finding","severity":"high"}]`
	review := "https://github.com/acme/widgets/pull/7#pullrequestreview-1"
	landed := func(disposition string) map[string]any {
		return map[string]any{"published": true, "provider": "github", "review_url": review,
			"comments_posted": 1, "suggestions_posted": 0, "verified": true,
			"gate_posted": false, "gate_error": "set commit status: github: HTTP 403", "gate_disposition": disposition}
	}
	for _, tc := range []struct {
		name   string
		code   int
		answer map[string]any
		end    string
		local  bool
	}{
		{"status lost", http.StatusOK, landed("failed"), "gate_status_not_posted", false},
		{"deferred", http.StatusOK, landed("deferred"), "done", false},
		{"superseded", http.StatusOK, landed("superseded"), "done", false},
		{"refused pin", http.StatusOK, landed("refused"), "done", false},
		// A local run holds no publish grant, hence no claim: its lost status
		// is a banner, not a failure.
		{"a local run", http.StatusOK, landed("failed"), "done", true},
		{"a 502 that posted the gate", http.StatusBadGateway, map[string]any{"published": false,
			"skipped_reason": "create pull review: github: HTTP 502", "gate_posted": true,
			"gate_state": "failure", "gate_disposition": "posted"}, "done", false},
		{"a 502 that lost it", http.StatusBadGateway, map[string]any{"published": false,
			"skipped_reason": "create pull review: github: HTTP 502", "gate_posted": false,
			"gate_error": "set commit status: github: HTTP 403", "gate_disposition": "failed"}, "verdict_not_published", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, published := reviewPRPublishOnceStatus(t, map[string]string{"input.findings": findings}, tc.code, tc.answer)
			refs := reviewPRHealthRefsOverEdge(t, published, "1")
			refs["vars.forge_publish_url"] = "https://iterion.example/api/v1/forge/publish-review"
			if tc.local {
				refs["vars.forge_publish_url"] = ""
			}
			health := runReviewPRPublishHealthOutput(t, refs)
			wf := reviewPRWorkflow(t)
			end := reviewPREdgeOut(t, wf, "publish_health", health)
			if end != tc.end {
				t.Fatalf("publish_health routes to %s, want %s (publish_output %v, publish_health %v)", end, tc.end, published, health)
			}
			if tc.end == "done" {
				return
			}
			want := map[string]string{"gate_status_not_posted": "GATE_STATUS_NOT_POSTED", "verdict_not_published": "VERDICT_NOT_PUBLISHED"}[tc.end]
			if n, ok := wf.Nodes[end].(*ir.FailNode); !ok || n.Code != want {
				t.Errorf("the run ends on %v, want the fail node typed %s", wf.Nodes[end], want)
			}
			reason, _ := health["gate_reason"].(string)
			if !strings.Contains(reason, "HTTP 403") {
				t.Errorf("gate_reason = %q, want the cause", reason)
			}
			if tc.end == "gate_status_not_posted" && !strings.Contains(reason, review) {
				t.Errorf("gate_reason = %q, want where the verdict is (%s)", reason, review)
			}
		})
	}
}

func reviewPRWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	u := unittest.Whole(unit.LoadDir("review-pr/main.bot"))
	if u.Merged == nil {
		t.Fatalf("review-pr: the bundle did not parse: %v", u.Diagnostics)
	}
	cr := ir.Compile(u.Merged)
	if cr.Workflow == nil {
		t.Fatalf("review-pr: the bundle did not compile: %v", cr.Diagnostics)
	}
	return cr.Workflow
}

// reviewPREdgeOut is the node the engine routes to out of node, given node's
// output: the first conditional edge that holds (an expression, or a bare
// boolean field of the output), in declaration order, else the unconditional
// one.
func reviewPREdgeOut(t *testing.T, wf *ir.Workflow, node string, out map[string]any) string {
	t.Helper()
	ctx := &expr.Context{Outputs: func(p []string) any {
		if len(p) != 2 || p[0] != node {
			return nil
		}
		return out[p[1]]
	}}
	fallback := ""
	for _, e := range wf.Edges {
		if e.From != node {
			continue
		}
		switch {
		case e.Expression != nil:
			ok, err := e.Expression.EvalBool(ctx)
			if err != nil {
				t.Fatalf("edge %s -> %s: %v", e.From, e.To, err)
			}
			if ok {
				return e.To
			}
		case e.Condition != "":
			if v, _ := out[e.Condition].(bool); v != e.Negated {
				return e.To
			}
		default:
			fallback = e.To
		}
	}
	return fallback
}
