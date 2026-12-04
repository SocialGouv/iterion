package bots

import (
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/catalogtest"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// Model selection belongs to routing, including for the conversational
// sibling. A bot must not smuggle a vendor or a paid fallback into a role.
func TestReviRolesInheritModels(t *testing.T) {
	for _, bot := range []string{"review-pr", "revi-converse"} {
		t.Run(bot, func(t *testing.T) {
			cr := ir.Compile(catalogtest.ParseBotUnit(bot + "/main.bot").File)
			if cr.HasErrors() {
				t.Fatalf("compile: %+v", cr.Diagnostics)
			}
			for _, n := range cr.Workflow.Nodes {
				llm, ok := n.(ir.LLMNode)
				if !ok {
					continue
				}
				f := llm.GetLLMFields()
				if f.Backend != "claw" || f.Model != "" || f.Provider != "" || len(llm.GetFallbacks()) != 0 {
					t.Errorf("%s imposes a route: %+v", n.NodeID(), f)
				}
			}
			for _, s := range cr.Workflow.Supervisors {
				if s.Model != "" {
					t.Errorf("supervisor %s pins %s", s.Name, s.Model)
				}
			}
		})
	}
}

// Two deployment policies retarget the SAME compiled workflow. Reading
// CallSites is the shared credential/dispatch projection, not a string test
// of the bot source; this catches a role that ignores the routing policy.
func TestReviRolesAcceptDifferentModelRoutes(t *testing.T) {
	wf := reviewPrWorkflow(t)
	for _, spec := range []string{"openai_compatible/scaleway/deepseek-v4.1-flash", "openai/gpt-6-sol"} {
		t.Run(spec, func(t *testing.T) {
			overrides, err := model.ParseModelOverrides([]string{"*=" + spec}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			sites := model.CallSites(model.RouteView{Workflow: wf, Overrides: overrides}, nil)
			count := 0
			for _, site := range sites {
				if site.Node == nil {
					continue
				}
				if _, ok := site.Node.(ir.LLMNode); !ok {
					continue
				}
				count++
				if site.Model != spec || site.Backend != "claw" {
					t.Errorf("%s dispatched as %s/%s", site.ID, site.Backend, site.Model)
				}
			}
			if count != 4 {
				t.Fatalf("got %d model calls, want all four roles", count)
			}
		})
	}
	for _, name := range []string{"review_system", "review_user_claude", "review_user_gpt", "emit_system"} {
		p := wf.Prompts[name].Body
		for _, phrase := range []string{"You are the CLAUDE", "You are the GPT", "one Claude-family", "YOUR model family"} {
			if strings.Contains(p, phrase) {
				t.Errorf("%s claims a vendor: %s", name, phrase)
			}
		}
	}
}
