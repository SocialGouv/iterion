package server

import (
	"context"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

const looseBotRecorded = "workflow w:\n  entry: done\n"

// looseBotServer is a cloud server whose stored-bot tiers both hold a bot
// named "shared", so a label shaped like "bots/shared/main.bot" names a bot
// a loose run was not launched from.
func looseBotServer(t *testing.T) *Server {
	t.Helper()
	s, _, _ := newBotSourceTestServer(t)
	s.cfg.Mode = "cloud"
	ctx := context.Background()
	for tenant, marker := range map[string]string{
		"t1":                       "printf team",
		botsource.PlatformTenantID: "printf platform",
	} {
		if _, err := s.botSources.Create(store.WithTenant(ctx, tenant), botsource.BotSource{
			TenantID: tenant, Slug: "shared",
			Files: map[string]string{botsource.MainBotFile: strings.Replace(testBotMain, "printf ok", marker, 1)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// looseBotRun is a run launched from a loose `.bot`: no bot id, no source
// tier, no stored-bot row. label is the path the launch typed.
func looseBotRun(label string) *store.Run {
	return &store.Run{
		ID: "run-loose", TenantID: "t1", Status: store.RunStatusFailedResumable,
		FilePath: label, WorkflowSource: looseBotRecorded, WorkflowHash: "h1",
	}
}

// A loose `.bot` resumes on the text its launch recorded, even when the path
// it was launched from names a platform or stored bot: that bot's text is
// another program. Red when the label resolves a bot for it.
func TestResolveResumeSourceCloudLooseBotTakesItsRecordedSourceOverABotLabel(t *testing.T) {
	for _, label := range []string{"bots/shared/main.bot", "shared.bot", "shared/main.bot"} {
		s, run := looseBotServer(t), looseBotRun(label)
		_, source, lb, err := s.resolveResumeSource(context.Background(), run.BotSourceTenant, run.FilePath, "", run.WorkflowSource, run)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if source != looseBotRecorded {
			t.Errorf("%s: resume source = %q, want the text the launch recorded", label, source)
		}
		if lb != nil {
			t.Errorf("%s: the resume carries a bot bundle, which this run was not launched from", label)
		}
	}

	// A caller's own source still wins the compile, and names no bot either.
	s, run := looseBotServer(t), looseBotRun("bots/shared/main.bot")
	const edited = "workflow w:\n  entry: done\n  # edited by the operator\n"
	_, source, lb, err := s.resolveResumeSource(context.Background(), run.BotSourceTenant, run.FilePath, edited, run.WorkflowSource, run)
	if err != nil || source != edited || lb != nil {
		t.Fatalf("loose run with a caller's source: source = %q (want the caller's), bundle %v, err %v", source, lb != nil, err)
	}
}

// A sub-bot child carries a BotID that is its memory scope
// (runview.SubbotChildBotIdentity), not a bot its launch resolved: the
// runner stamps it on every child, with no source tier and no tenant. Read
// as "this run names a bot", it resolved a platform or stored bot of the
// same name — another program — for a child that was not launched from it.
// A child resumes on the text its launch recorded, like a loose run, and
// names a bot through its source tenant alone. Red when a child's BotID
// names a bot, or when its source tenant no longer does.
func TestResolveResumeSourceCloudSubbotChildTakesItsRecordedSourceOverItsMemoryScope(t *testing.T) {
	for _, label := range []string{"bots/shared/main.bot", "shared/main.bot"} {
		s, child := looseBotServer(t), looseBotRun(label)
		child.ID, child.ParentRunID, child.BotID = "run-child", "run-parent", "shared"
		if !launchNamesNoBot([]*store.Run{child}) {
			t.Errorf("%s: a child's memory scope is read as a bot its launch resolved", label)
		}
		_, source, lb, err := s.resolveResumeSource(context.Background(), child.BotSourceTenant, child.FilePath, "", child.WorkflowSource, child)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if source != looseBotRecorded || lb != nil {
			t.Errorf("%s: resume source = %q, bundle %v; want the text the launch recorded and no bot", label, source, lb != nil)
		}
	}

	// A child that names a bot through its source tenant is resumed as that
	// bot's run, like any other run of it.
	s, child := looseBotServer(t), looseBotRun("bots/shared/main.bot")
	child.ID, child.ParentRunID, child.BotID, child.BotSourceTenant = "run-child", "run-parent", "shared", "t1"
	if launchNamesNoBot([]*store.Run{child}) {
		t.Error("a child with a source tenant is read as naming no bot")
	}
	_, source, lb, err := s.resolveResumeSource(context.Background(), child.BotSourceTenant, child.FilePath, "", child.WorkflowSource, child)
	if err != nil || lb == nil || source == looseBotRecorded {
		t.Fatalf("a child of the stored bot t1/shared: source = %q, bundle %v, err %v; want its stored bot's text", source, lb != nil, err)
	}
}

// An explicit file path stays authoritative: a loose `.bot` resumed with a
// path the pod cannot resolve, without the fallback, fails closed rather than
// on the recorded text. Red when the recorded source is taken whatever the
// fallback switch says.
func TestResolveResumeSourceCloudLooseBotWithAnExplicitPathFailsClosed(t *testing.T) {
	for _, label := range []string{"/somewhere/else/attacker.bot", "bots/shared/main.bot"} {
		s, run := looseBotServer(t), looseBotRun(label)
		_, _, lb, err := s.resolveResumeSourceWithFallback(context.Background(), run.BotSourceTenant, run.FilePath, "", run.WorkflowSource, false, run)
		if err == nil || !strings.Contains(err.Error(), "source or a catalog bot is required") || lb != nil {
			t.Fatalf("%s: err = %v, bundle %v; want the source-required refusal and no bot", label, err, lb != nil)
		}
	}
}

// A run that names a bot still resolves that bot's current text and bundle:
// the recorded source is the fallback of a launch that has no bot, never an
// override. Red when the recorded source wins for a bot's run.
func TestResolveResumeSourceCloudBotLaunchStillResolvesItsBot(t *testing.T) {
	cases := map[string]struct {
		mark   func(r *store.Run)
		tenant string
		want   string
	}{
		"stored row":   {func(r *store.Run) { r.BotSourceTenant = "t1" }, "t1", "printf team"},
		"bot id alone": {func(r *store.Run) { r.BotID = "shared" }, botsource.PlatformTenantID, "printf platform"},
		"baked tier":   {func(r *store.Run) { r.BotSourceTier = store.BotSourceTierBaked }, "", ""},
	}
	for name, c := range cases {
		s, run := looseBotServer(t), looseBotRun("bots/shared/main.bot")
		c.mark(run)
		_, source, lb, err := s.resolveResumeSource(context.Background(), run.BotSourceTenant, run.FilePath, "", run.WorkflowSource, run)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if source == looseBotRecorded {
			t.Errorf("%s: resume source is the recorded text, want the bot's own", name)
		}
		if c.want != "" && !strings.Contains(source, c.want) {
			t.Errorf("%s: resume source = %q, want the bot's text (%q)", name, source, c.want)
		}
		_ = lb
		_ = c.tenant
	}
}

// The source filler, through which every resume that arrives without a
// resolved source goes, gives a loose `.bot` its recorded text too.
func TestResumeSourceFillerGivesALooseBotItsRecordedSource(t *testing.T) {
	s, run := looseBotServer(t), looseBotRun("bots/shared/main.bot")
	spec := runview.ResumeSpec{RunID: run.ID, FilePath: run.FilePath}
	cleanup, err := s.resumeSourceFiller(context.Background(), run, &spec)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	if spec.Source != looseBotRecorded {
		t.Fatalf("filler source = %q, want the text the launch recorded", spec.Source)
	}
}

// A loose `.bot` resolves no bot from its label on any road: not on a resume
// that names its path explicitly with its own source (the CLI's
// `resume --file`), which compiles that source with no bot bundle, and not on
// a run whose source was too large to be recorded, which fails closed instead
// of resuming on the bot's text. Red when the no-bot check is gated on the
// recorded-source fallback.
func TestResolveResumeSourceCloudLooseBotResolvesNoBotOnAnyRoad(t *testing.T) {
	const edited = "workflow w:\n  entry: done\n  # brought by the operator\n"
	s, run := looseBotServer(t), looseBotRun("bots/shared/main.bot")
	_, source, lb, err := s.resolveResumeSourceWithFallback(context.Background(), run.BotSourceTenant, run.FilePath, edited, run.WorkflowSource, false, run)
	if err != nil || source != edited || lb != nil {
		t.Fatalf("explicit path with the caller's source: source = %q (want the caller's), bundle %v, err %v", source, lb != nil, err)
	}

	unrecorded := looseBotRun("bots/shared/main.bot")
	unrecorded.WorkflowSource = ""
	_, source, lb, err = s.resolveResumeSource(context.Background(), unrecorded.BotSourceTenant, unrecorded.FilePath, "", "", unrecorded)
	if err == nil || !strings.Contains(err.Error(), "source or a catalog bot is required") || lb != nil {
		t.Fatalf("unrecorded loose run: source %q, bundle %v, err %v; want the source-required refusal and no bot", source, lb != nil, err)
	}
}
