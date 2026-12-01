package bots

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/SocialGouv/iterion/pkg/dsl/unit/unittest"
)

// An rgaa-review run that asked for its status and did not get it posted ends
// on a typed failure (#3913): publish_review runs against an endpoint
// answering the way the iterion server does, its output crosses the compiled
// edge into publish_health, and the compiled edges out of publish_health pick
// the end. Deferred, superseded and refused statuses are the server's; a 502
// whose body says the status was posted is not a lost one.
//
// Mutants that turn it red: drop `answeredElsewhere` from publish_health (the
// deferred and refused rows end failed); drop the 502 body's gate fields from
// publish_review's error exit (the 502 that posted the status ends failed).
func TestRGAAReview_AStatusNobodyAnswersTypesTheRun(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	wf := rgaaReviewWorkflow(t)
	review := "https://github.com/acme/widgets/pull/7#pullrequestreview-1"
	landed := func(disposition string) map[string]any {
		return map[string]any{"published": true, "provider": "github", "review_url": review, "comments_posted": 0,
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
		{"a local run", http.StatusOK, landed("failed"), "done", true},
		{"a 502 that posted the status", http.StatusBadGateway, map[string]any{"published": false,
			"skipped_reason": "create pull review: github: HTTP 502", "gate_posted": true, "gate_disposition": "posted"}, "done", false},
		{"a 502 that lost it", http.StatusBadGateway, map[string]any{"published": false,
			"skipped_reason": "create pull review: github: HTTP 502", "gate_posted": false,
			"gate_error": "set commit status: github: HTTP 403", "gate_disposition": "failed"}, "verdict_not_published", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_ = json.NewEncoder(w).Encode(tc.answer)
			}))
			defer srv.Close()
			ws, git := rgaaReviewRepo(t)
			values := rgaaReviewPublishValues(ws, strings.TrimSpace(git("rev-parse", "HEAD")))
			values["vars.forge_publish_url"] = srv.URL + "/api/v1/forge/publish-review"
			scripts := rgaaReviewScripts(t)
			pub := rgaaRunNode(t, scripts, "publish_review", t.TempDir(), []string{"__ITERION_SECRET_forge_publish_token__=run-token"}, values)
			if pub.Code != 0 {
				t.Fatalf("publish_review died (exit %d): %s", pub.Code, pub.Stderr)
			}
			in := edgeInputs(t, wf, "publish_review", "publish_health",
				map[string]map[string]any{"publish_review": pub.Out}, map[string]any{"pr_url": values["vars.pr_url"]})
			in["vars.forge_publish_url"] = values["vars.forge_publish_url"]
			if tc.local {
				in["vars.forge_publish_url"] = ""
			}
			health := rgaaRunNode(t, scripts, "publish_health", t.TempDir(), nil, in)
			if health.Code != 0 {
				t.Fatalf("publish_health died (exit %d): %s", health.Code, health.Stderr)
			}
			end := reviewPREdgeOut(t, wf, "publish_health", health.Out)
			if end != tc.end {
				t.Fatalf("publish_health routes to %s, want %s (publish_review %v, publish_health %v)", end, tc.end, pub.Out, health.Out)
			}
			if tc.end == "done" {
				return
			}
			want := map[string]string{"gate_status_not_posted": "GATE_STATUS_NOT_POSTED", "verdict_not_published": "VERDICT_NOT_PUBLISHED"}[tc.end]
			if n, ok := wf.Nodes[end].(*ir.FailNode); !ok || n.Code != want {
				t.Errorf("the run ends on %v, want the fail node typed %s", wf.Nodes[end], want)
			}
			if reason, _ := health.Out["gate_reason"].(string); !strings.Contains(reason, "HTTP 403") {
				t.Errorf("gate_reason = %q, want the cause", reason)
			}
		})
	}
}

func rgaaReviewWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	u := unittest.Whole(unit.LoadDir("rgaa-review/main.bot"))
	if u.Merged == nil {
		t.Fatalf("rgaa-review: the bundle did not parse: %v", u.Diagnostics)
	}
	cr := ir.Compile(u.Merged)
	if cr.Workflow == nil {
		t.Fatalf("rgaa-review: the bundle did not compile: %v", cr.Diagnostics)
	}
	return cr.Workflow
}

// edgeInputs is the input the compiled from -> to edge maps for to, each
// mapping a single {{outputs.<node>.<field>}} or {{vars.<name>}} reference.
func edgeInputs(t *testing.T, wf *ir.Workflow, from, to string, outputs map[string]map[string]any, vars map[string]any) map[string]any {
	t.Helper()
	in := map[string]any{}
	seen := false
	for _, e := range wf.Edges {
		if e.From != from || e.To != to {
			continue
		}
		seen = true
		for _, m := range e.With {
			raw := strings.TrimSpace(m.Raw)
			if !strings.HasPrefix(raw, "{{") || !strings.HasSuffix(raw, "}}") {
				t.Fatalf("mapping %s = %q is not a single reference", m.Key, raw)
			}
			parts := strings.Split(strings.TrimSpace(raw[2:len(raw)-2]), ".")
			switch {
			case len(parts) == 3 && parts[0] == "outputs":
				in["input."+m.Key] = outputs[parts[1]][parts[2]]
			case len(parts) == 2 && parts[0] == "vars":
				v, ok := vars[parts[1]]
				if !ok {
					t.Fatalf("mapping %s reads vars.%s, which the test does not set", m.Key, parts[1])
				}
				in["input."+m.Key] = v
			default:
				t.Fatalf("mapping %s = %q is a reference this test does not resolve", m.Key, raw)
			}
		}
	}
	if !seen {
		t.Fatalf("no %s -> %s edge", from, to)
	}
	return in
}
