package bots

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/SocialGouv/iterion/pkg/dsl/unit/unittest"
)

// A branch-improve-loop run that POSTed its merge-gate verdict with the
// server's grant and did not get the status posted ends on a typed failure
// (#3913): publish_verdict runs against an endpoint answering the way the
// iterion server does, and the compiled edges out of it pick the end.
// Deferred, superseded and refused gates are the server's; a 502 whose body
// says the gate was posted is not a lost one; a run with no grant (a local
// run) holds no claim.
//
// Mutants that turn it red: drop ANSWERED_ELSEWHERE from the success path (the
// deferred and refused rows end failed); drop the 502 body's gate_posted from
// the HTTPError exit (the 502 that posted the gate ends failed).
func TestBranchImprove_AGateNobodyAnswersTypesTheRun(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	wf := branchImproveWorkflow(t)
	review := "https://github.com/acme/widgets/pull/7#pullrequestreview-1"
	landed := func(disposition string) map[string]any {
		return map[string]any{"published": true, "review_url": review, "gate_posted": false,
			"gate_error": "set commit status: github: HTTP 403", "gate_disposition": disposition}
	}
	for _, tc := range []struct {
		name   string
		code   int
		answer map[string]any
		local  bool
		end    string
	}{
		{"status lost", http.StatusOK, landed("failed"), false, "gate_status_not_posted"},
		{"deferred", http.StatusOK, landed("deferred"), false, "done"},
		{"superseded", http.StatusOK, landed("superseded"), false, "done"},
		{"refused pin", http.StatusOK, landed("refused"), false, "done"},
		{"a 502 that posted the gate", http.StatusBadGateway, map[string]any{"published": false,
			"gate_posted": true, "gate_disposition": "posted"}, false, "done"},
		{"a 502 that lost it", http.StatusBadGateway, map[string]any{"published": false, "gate_posted": false,
			"gate_error": "set commit status: github: HTTP 403", "gate_disposition": "failed"}, false, "verdict_not_published"},
		{"a local run", http.StatusOK, landed("failed"), true, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_ = json.NewEncoder(w).Encode(tc.answer)
			}))
			defer srv.Close()
			url := srv.URL + "/api/v1/forge/publish-review"
			if tc.local {
				url = ""
			}
			out := runBranchImprovePublish(t, url)
			end := reviewPREdgeOut(t, wf, "publish_verdict", out)
			if end != tc.end {
				t.Fatalf("publish_verdict routes to %s, want %s (%v)", end, tc.end, out)
			}
			if tc.end == "done" {
				return
			}
			want := map[string]string{"gate_status_not_posted": "GATE_STATUS_NOT_POSTED", "verdict_not_published": "VERDICT_NOT_PUBLISHED"}[tc.end]
			if n, ok := wf.Nodes[end].(*ir.FailNode); !ok || n.Code != want {
				t.Errorf("the run ends on %v, want the fail node typed %s", wf.Nodes[end], want)
			}
			reason, _ := out["gate_reason"].(string)
			if !strings.Contains(reason, "HTTP 403") {
				t.Errorf("gate_reason = %q, want the cause", reason)
			}
			if tc.end == "gate_status_not_posted" && !strings.Contains(reason, review) {
				t.Errorf("gate_reason = %q, want where the verdict is (%s)", reason, review)
			}
		})
	}
}

// runBranchImprovePublish runs publish_verdict's real command for a fixer
// that pushed and converged, against the publish endpoint at url ("" = no
// grant).
func runBranchImprovePublish(t *testing.T, url string) map[string]any {
	t.Helper()
	token := "run-token"
	if url == "" {
		token = ""
	}
	body := toolCommand(t, "branch-improve-loop/main.bot", "publish_verdict")
	for ref, val := range map[string]string{
		"{{vars.forge_publish_url}}":   url,
		"{{vars.forge_publish_token}}": token,
		"{{input.pr_url}}":             "https://github.com/acme/widgets/pull/7",
		"{{input.finding_ledger}}":     `[{"id":"f1","title":"a finding","status":"fixed"}]`,
		"{{input.review_summary}}":     "did the work",
		"{{input.branch_clean}}":       "true",
		"{{input.commits_pushed}}":     "2",
		"{{input.push_reason}}":        "pushed 2 commits",
		"{{input.banked_branch}}":      "",
		"{{input.how_to_take}}":        "",
		"{{input.superseded}}":         "false",
		"{{input.verify_ok}}":          "true",
		"{{input.verify_skipped}}":     "false",
		"{{input.verify_passed}}":      "true",
		"{{vars.gate_enabled}}":        "true",
		"{{vars.gate_context}}":        "iterion/review",
		"{{run.url}}":                  "https://iterion.example/studio/runs/01a0bil",
		"{{run.id}}":                   "01a0bil",
	} {
		body = strings.ReplaceAll(body, ref, "'"+strings.ReplaceAll(val, "'", `'\''`)+"'")
	}
	if strings.Contains(body, "{{") {
		t.Fatalf("unsubstituted ref left in publish_verdict: %s", firstRef(body))
	}
	out, err := exec.Command("sh", "-c", body).Output()
	if err != nil {
		t.Fatalf("publish_verdict failed: %v (out %q)", err, out)
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("output is not post_feedback_output JSON: %v (%q)", err, out)
	}
	return res
}

func branchImproveWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	u := unittest.Whole(unit.LoadDir("branch-improve-loop/main.bot"))
	if u.Merged == nil {
		t.Fatalf("branch-improve-loop: the bundle did not parse: %v", u.Diagnostics)
	}
	cr := ir.Compile(u.Merged)
	if cr.Workflow == nil {
		t.Fatalf("branch-improve-loop: the bundle did not compile: %v", cr.Diagnostics)
	}
	return cr.Workflow
}
