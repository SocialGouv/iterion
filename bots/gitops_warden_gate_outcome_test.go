package bots

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/SocialGouv/iterion/pkg/dsl/unit/unittest"
)

// A gitops-warden run that held the merge-gate claim and did not answer it
// ends on a typed failure (#3913): publish_verdict runs against an endpoint
// answering the way the iterion server does, its output crosses the compiled
// edge into publish_health, and the compiled edges out of publish_health pick
// the end. Deferred, superseded and refused gates are the server's; a 502
// whose body says the gate was posted is not a lost one.
//
// Mutants that turn it red: drop `answered_elsewhere` from publish_health (the
// deferred and refused rows end failed); drop the 502 body's gate fields from
// publish_verdict's HTTPError exit (the 502 that posted the gate ends failed).
func TestGitopsWarden_AGateNobodyAnswersTypesTheRun(t *testing.T) {
	wf := wardenWorkflow(t)
	review := "https://pic.example/o/r/-/merge_requests/7#note-1"
	landed := func(disposition string) string {
		b, _ := json.Marshal(map[string]any{"published": true, "review_url": review, "gate_posted": false,
			"gate_error": "set commit status: gitlab: HTTP 403", "gate_disposition": disposition, "verdict": map[string]any{}})
		return string(b)
	}
	for _, tc := range []struct {
		name  string
		code  int
		body  string
		end   string
		local bool
	}{
		{"status lost", http.StatusOK, landed("failed"), "gate_status_not_posted", false},
		{"deferred", http.StatusOK, landed("deferred"), "done", false},
		{"superseded", http.StatusOK, landed("superseded"), "done", false},
		{"refused pin", http.StatusOK, landed("refused"), "done", false},
		{"a local run", http.StatusOK, landed("failed"), "done", true},
		{"a 502 that posted the gate", http.StatusBadGateway,
			`{"published":false,"skipped_reason":"create pull review: gitlab: HTTP 502","gate_posted":true,"gate_state":"success","gate_disposition":"posted"}`, "done", false},
		{"a 502 that lost it", http.StatusBadGateway,
			`{"published":false,"skipped_reason":"create pull review: gitlab: HTTP 502","gate_posted":false,"gate_error":"set commit status: gitlab: HTTP 403","gate_disposition":"failed"}`, "verdict_not_published", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, raw := runWardenPublishAnswering(t, map[string]string{"mode": "dry_run"}, func() (int, string) { return tc.code, tc.body })
			var verdict map[string]any
			if err := json.Unmarshal(raw, &verdict); err != nil {
				t.Fatalf("publish_verdict output is not JSON: %v (%q)", err, raw)
			}
			health := runWardenHealth(t, edgeInputs(t, wf, "publish_verdict", "publish_health",
				map[string]map[string]any{"publish_verdict": verdict}, nil), "dry_run", !tc.local)
			end := reviewPREdgeOut(t, wf, "publish_health", health)
			if end != tc.end {
				t.Fatalf("publish_health routes to %s, want %s (publish_verdict %v, publish_health %v)", end, tc.end, verdict, health)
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

// runWardenHealth runs publish_health's real command over in (input.<key> →
// value, as edgeInputs maps it), mode filling {{vars.mode}} and granted
// saying whether the run holds the server's publish grant.
func runWardenHealth(t *testing.T, in map[string]any, mode string, granted bool) map[string]any {
	t.Helper()
	rendered := toolCommand(t, "gitops-warden/main.bot", "publish_health")
	for k, v := range in {
		s := ""
		if v != nil {
			s = fmt.Sprint(v)
		}
		rendered = strings.ReplaceAll(rendered, "{{"+k+"}}", wq(s))
	}
	rendered = strings.ReplaceAll(rendered, "{{vars.mode}}", wq(mode))
	grant := ""
	if granted {
		grant = "https://iterion.example/api/v1/forge/publish-review"
	}
	rendered = strings.ReplaceAll(rendered, "{{vars.forge_publish_url}}", wq(grant))
	if strings.Contains(rendered, "{{") {
		t.Fatalf("unsubstituted ref left in publish_health: %s", firstRef(rendered))
	}
	out, sherr, err := shOut(rendered)
	if err != nil {
		t.Fatalf("publish_health failed: %v (out %q) stderr: %.800s", err, out, sherr)
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("publish_health output is not JSON: %v (%q)", err, out)
	}
	return res
}

func wardenWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	u := unittest.Whole(unit.LoadDir("gitops-warden/main.bot"))
	if u.Merged == nil {
		t.Fatalf("gitops-warden: the bundle did not parse: %v", u.Diagnostics)
	}
	cr := ir.Compile(u.Merged)
	if cr.Workflow == nil {
		t.Fatalf("gitops-warden: the bundle did not compile: %v", cr.Diagnostics)
	}
	return cr.Workflow
}
