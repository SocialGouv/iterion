package bots

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// A Vetty run that held the merge-gate claim and did not answer it ends on a
// typed failure (#3913), through the bot's real post_feedback, feedback_health
// and arm_automerge against a publish endpoint that answers the way the
// iterion server does: the review lands, the status does not, and the server's
// gate_disposition says what became of it. Only a gate nobody will answer is
// the run's to type — a deferred or superseded one is the server's, and ends
// the run as before.
//
// Mutants that turn it red: make the status_not_posted edge never match (the lost
// gate ends at done); drop `answered_elsewhere` from feedback_health (a
// deferred gate ends failed).
func TestDepUpdateGuard_AGateNobodyAnswersTypesTheRun(t *testing.T) {
	for _, tool := range []string{"python3", "git", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}
	for _, tc := range []struct {
		disposition, stop, outcome string
	}{
		{"failed", "gate_status_not_posted", "status_not_posted"},
		{"deferred", "done", ""},
		{"superseded", "done", ""},
	} {
		t.Run(tc.disposition, func(t *testing.T) {
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			w.f.gateAnswer = map[string]any{
				"gate_error":       "set commit status: github: HTTP 403",
				"gate_disposition": tc.disposition,
			}
			r := w.launch(x, nil)
			r.auditTo(t, "clean", tc.stop)
			fh := r.out["feedback_health"]
			if got, _ := fh["gate_outcome"].(string); got != tc.outcome {
				t.Fatalf("feedback_health gate_outcome = %q, want %q (%v)", got, tc.outcome, fh)
			}
			if tc.outcome == "" {
				return
			}
			reason, _ := fh["gate_reason"].(string)
			comment, _ := r.out["post_feedback"]["comment_url"].(string)
			if !strings.Contains(reason, "HTTP 403") || comment == "" || !strings.Contains(reason, comment) {
				t.Errorf("gate_reason = %q, want the cause and the verdict's comment %q", reason, comment)
			}
			n, ok := w.wf.Nodes[tc.stop].(*ir.FailNode)
			if !ok || n.Code != "GATE_STATUS_NOT_POSTED" {
				t.Errorf("the run ended on %T %v, want the fail node typed GATE_STATUS_NOT_POSTED", w.wf.Nodes[tc.stop], w.wf.Nodes[tc.stop])
			}
		})
	}
}

// feedback_health's own decision, over the cases the drive above does not
// reach: nothing published at all, no gate asked for, a refused pin.
func TestDepUpdateGuard_FeedbackHealthTypesOnlyALostGate(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	w := newGtWorld(t, gtGate, gtCI)
	r := &gtRun{w: w, vars: map[string]any{}, out: map[string]map[string]any{}, stubs: map[string]map[string]any{}}
	const grant = "https://iterion.example/api/v1/forge/publish-review"
	n, ok := w.wf.Nodes["feedback_health"].(*ir.ToolNode)
	if !ok {
		t.Fatal("no feedback_health tool node")
	}
	base := func() map[string]any {
		return map[string]any{"posted": true, "comment_url": "https://github.com/acme/widgets/pull/7#review-1",
			"skipped_reason": "", "pr_url": "https://github.com/acme/widgets/pull/7", "gate_enabled": true,
			"gate_posted": false, "gate_skipped_reason": "no forge publish grant (local run)", "gate_disposition": ""}
	}
	for _, tc := range []struct {
		name    string
		edit    func(map[string]any)
		outcome string
	}{
		{"the grant was missing (the server never answered)", func(map[string]any) {}, "status_not_posted"},
		{"nothing published", func(in map[string]any) { in["posted"], in["skipped_reason"] = false, "forge POST HTTP 502" }, "nothing_published"},
		{"refused pin", func(in map[string]any) { in["gate_disposition"] = "refused" }, ""},
		{"no gate asked for", func(in map[string]any) { in["gate_enabled"] = false }, ""},
		// A local run holds no publish grant, hence no claim: nothing answers
		// or relaunches it, so its lost status is a banner, not a failure.
		{"a local run", func(in map[string]any) { in["local"] = true }, ""},
		{"posted", func(in map[string]any) { in["gate_posted"], in["gate_disposition"] = true, "posted" }, ""},
	} {
		in := base()
		tc.edit(in)
		r.vars["forge_publish_url"] = grant
		if in["local"] == true {
			r.vars["forge_publish_url"] = ""
			delete(in, "local")
		}
		out := r.tool("feedback_health", n, in)
		if got, _ := out["gate_outcome"].(string); got != tc.outcome {
			t.Errorf("%s: gate_outcome = %q, want %q (%v)", tc.name, got, tc.outcome, out)
		}
	}
}

// The publish endpoint answers 502 when the review did not land, and its body
// still says what became of the gate: the server posts the status before
// giving up on the review. A run whose fallback comment cannot say so would
// type a gate the server posted as lost.
//
// Mutant that turns it red: drop `**gate_answer` from the fallback out() calls.
func TestDepUpdateGuard_A502ThatPostedTheGateIsNotALostGate(t *testing.T) {
	for _, tool := range []string{"python3", "git", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}
	w := newGtWorld(t, gtGate, gtCI)
	x := w.bump(w.base0, "key20: v99")
	w.push(x)
	w.f.setCI(x, "IN_PROGRESS", "")
	w.f.publish502 = map[string]any{
		"published": false, "skipped_reason": "create pull review: github: HTTP 502",
		"gate_posted": true, "gate_state": "success", "gate_sha": x, "gate_disposition": "posted",
	}
	r := w.launch(x, nil)
	r.auditTo(t, "clean", "done")
	if got := r.out["post_feedback"]["gate_disposition"]; got != "posted" {
		t.Errorf("post_feedback gate_disposition = %v, want the server's posted", got)
	}
	if got, _ := r.out["feedback_health"]["gate_outcome"].(string); got != "" {
		t.Errorf("feedback_health gate_outcome = %q, want none — the server posted the gate", got)
	}
}
