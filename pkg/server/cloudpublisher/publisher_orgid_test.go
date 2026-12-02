package cloudpublisher

import (
	"context"
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// fakeTeamResolver maps team → org and counts lookups (cache assertions).
// orgDocs, when populated, backs GetOrg for the org credential tier; its
// zero value (no doc) resolves as "org not found", which the tier reads as
// "no audience" — the fail-closed default.
type fakeTeamResolver struct {
	orgs    map[string]string
	orgDocs map[string]identity.Org
	// llmFallback answers Team.LLMFallback per team id; a team absent from
	// the map carries the empty (platform default) policy.
	llmFallback map[string]string
	// runnerPool answers Team.RunnerPool per team id (D13): a team absent
	// from the map is unmapped, which is the shared default pool.
	runnerPool map[string]string
	err        error
	orgErr     error
	calls      int
}

func (f *fakeTeamResolver) GetTeam(_ context.Context, id string) (identity.Team, error) {
	f.calls++
	if f.err != nil {
		return identity.Team{}, f.err
	}
	orgID, ok := f.orgs[id]
	if !ok {
		return identity.Team{}, identity.ErrNotFound
	}
	return identity.Team{ID: id, OrgID: orgID, LLMFallback: f.llmFallback[id], RunnerPool: f.runnerPool[id]}, nil
}

// GetTeamByRunnerPool answers the one-team-per-pool accessor from the
// runnerPool map: the team mapped to pool, ErrNotFound when none is.
func (f *fakeTeamResolver) GetTeamByRunnerPool(_ context.Context, pool string) (identity.Team, error) {
	if f.err != nil {
		return identity.Team{}, f.err
	}
	for id, mapped := range f.runnerPool {
		if mapped == pool {
			return identity.Team{ID: id, OrgID: f.orgs[id], RunnerPool: mapped}, nil
		}
	}
	return identity.Team{}, identity.ErrNotFound
}

func (f *fakeTeamResolver) GetOrg(_ context.Context, id string) (identity.Org, error) {
	if f.orgErr != nil {
		return identity.Org{}, f.orgErr
	}
	o, ok := f.orgDocs[id]
	if !ok {
		return identity.Org{}, identity.ErrNotFound
	}
	return o, nil
}

// TestSubmitLaunchStampsOrgID is the regression test for the multi-team
// cost-cap bug: the launch gate meters on the org key, so the published
// RunMessage must carry the org id for the runner's AddSpend — a message
// without it made spend accrue on the team key and the org's monthly
// cost cap never trip.
func TestSubmitLaunchStampsOrgID(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	resolver := &fakeTeamResolver{orgs: map[string]string{"team-a": "org-1"}}
	var published []*queue.RunMessage
	p := &Publisher{
		store:    st,
		identity: resolver,
		publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			published = append(published, msg)
			return nil
		},
	}
	ctx := store.WithIdentity(context.Background(), "team-a", "u1")
	wf := &ir.Workflow{Name: "wf"}
	spec := runview.LaunchSpec{FilePath: "wf.bot", Source: "workflow wf:\n  start -> done\n"}
	if _, err := p.SubmitLaunch(ctx, "run-1", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	if len(published) != 1 || published[0].OrgID != "org-1" {
		t.Fatalf("published OrgID = %+v, want org-1", published)
	}
	// The second launch reads the org FRESH, like the runner-pool mapping:
	// the stamped org is what the runner charges the run's dollars on.
	if _, err := p.SubmitLaunch(ctx, "run-2", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitLaunch #2: %v", err)
	}
	if resolver.calls != 4 {
		t.Fatalf("resolver calls = %d, want 4 (two launches, each reading the runner pool and the spend org fresh — fail closed, never cached)", resolver.calls)
	}
	if published[1].OrgID != "org-1" {
		t.Fatalf("second OrgID = %q, want org-1", published[1].OrgID)
	}
}

// flakyTeamResolver is fakeTeamResolver whose GetTeam fails on the calls
// whose 1-based index is in failOn.
type flakyTeamResolver struct {
	*fakeTeamResolver
	failOn map[int]bool
	n      int
}

func (f *flakyTeamResolver) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	f.n++
	if f.failOn[f.n] {
		return identity.Team{}, errors.New("mongo blip")
	}
	return f.fakeTeamResolver.GetTeam(ctx, id)
}

// The org stamped on a run's message is the one its dollars are charged on
// — the org's budget and, derived from it, the team's ceiling counter
// (ADR-175 D2), which the gate composes from the team's org read fresh. So
// whichever team read of a launch or a resume fails, the publisher either
// refuses or stamps the team's real org: never "", which would charge the
// run's dollars on neither the org nor the team the gate charged it on. And
// a team relinked to another org is seen at the next launch, not after a
// cache expires.
func TestSubmit_TheSpendOrgIsReadFreshAndNeverGuessed(t *testing.T) {
	wf := &ir.Workflow{Name: "wf"}
	spec := runview.LaunchSpec{FilePath: "wf.bot", Source: "workflow wf:\n  start -> done\n"}
	for fail := 1; fail <= 4; fail++ {
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		res := &flakyTeamResolver{fakeTeamResolver: &fakeTeamResolver{orgs: map[string]string{"team-a": "org-1"}}, failOn: map[int]bool{fail: true}}
		var published []*queue.RunMessage
		p := &Publisher{store: st, identity: res, publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			published = append(published, msg)
			return nil
		}}
		ctx := store.WithIdentity(context.Background(), "team-a", "u1")
		_, lerr := p.SubmitLaunch(ctx, "run-1", spec, wf, &runview.CompiledSource{Hash: "hash"})
		for _, msg := range published {
			if msg.OrgID != "org-1" {
				t.Fatalf("launch, read #%d failing: published OrgID %q (launch err %v) — want the launch refused or org-1", fail, msg.OrgID, lerr)
			}
		}
		if lerr == nil && len(published) != 1 {
			t.Fatalf("launch, read #%d failing: no error and %d message(s)", fail, len(published))
		}
	}

	// A resume: same guarantee on the prior run's team.
	for fail := 1; fail <= 4; fail++ {
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		priorCtx := store.WithIdentity(context.Background(), "team-a", "u1")
		if err := st.SaveRun(priorCtx, &store.Run{
			FormatVersion: store.RunFormatVersion,
			ID:            "run-r", WorkflowName: "wf", Status: store.RunStatusFailedResumable,
			TenantID: "team-a", OwnerID: "u1",
		}); err != nil {
			t.Fatal(err)
		}
		res := &flakyTeamResolver{fakeTeamResolver: &fakeTeamResolver{orgs: map[string]string{"team-a": "org-1"}}, failOn: map[int]bool{fail: true}}
		var published []*queue.RunMessage
		p := &Publisher{store: st, identity: res, publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			published = append(published, msg)
			return nil
		}}
		rerr := p.SubmitResume(priorCtx, runview.ResumeSpec{RunID: "run-r", FilePath: "wf.bot", Source: spec.Source}, wf, &runview.CompiledSource{Hash: "hash"})
		for _, msg := range published {
			if msg.OrgID != "org-1" {
				t.Fatalf("resume, read #%d failing: published OrgID %q (resume err %v) — want the resume refused or org-1", fail, msg.OrgID, rerr)
			}
		}
	}

	// A relink is seen at once.
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res := &fakeTeamResolver{orgs: map[string]string{"team-a": "org-1"}}
	var published []*queue.RunMessage
	p := &Publisher{store: st, identity: res, publishRun: func(_ context.Context, msg *queue.RunMessage) error {
		published = append(published, msg)
		return nil
	}}
	ctx := store.WithIdentity(context.Background(), "team-a", "u1")
	if _, err := p.SubmitLaunch(ctx, "run-1", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatal(err)
	}
	res.orgs["team-a"] = "org-2"
	if _, err := p.SubmitLaunch(ctx, "run-2", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatal(err)
	}
	if got := published[1].OrgID; got != "org-2" {
		t.Fatalf("after a relink, OrgID = %q, want org-2 — the stamp served a stale org", got)
	}
}

func TestSubmitResumeStampsOrgIDFromPriorTenant(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	resolver := &fakeTeamResolver{orgs: map[string]string{"team-b": "org-2"}}
	var published []*queue.RunMessage
	p := &Publisher{
		store:    st,
		identity: resolver,
		publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			published = append(published, msg)
			return nil
		},
	}
	// Prior run belongs to team-b; the resumer's ctx tenant is a DIFFERENT
	// team (super-admin resume) — the spend must still charge team-b's org.
	priorCtx := store.WithIdentity(context.Background(), "team-b", "u1")
	if err := st.SaveRun(priorCtx, &store.Run{
		FormatVersion: store.RunFormatVersion,
		ID:            "run-r", WorkflowName: "wf", Status: store.RunStatusFailedResumable,
		TenantID: "team-b", OwnerID: "u1",
	}); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	adminCtx := store.WithIdentity(context.Background(), "team-b", "admin")
	wf := &ir.Workflow{Name: "wf"}
	if err := p.SubmitResume(adminCtx, runview.ResumeSpec{RunID: "run-r", FilePath: "wf.bot", Source: "workflow wf:\n  start -> done\n"}, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitResume: %v", err)
	}
	if len(published) != 1 || published[0].OrgID != "org-2" {
		t.Fatalf("published OrgID = %+v, want org-2", published)
	}
}

func TestOrgIDForTeamFallbacks(t *testing.T) {
	// nil resolver (local mode) → "".
	p := &Publisher{}
	if got := p.orgIDForTeam(context.Background(), "team"); got != "" {
		t.Fatalf("nil resolver orgID = %q, want empty", got)
	}
	// Resolver error → "" and NOT cached (a later call retries).
	failing := &fakeTeamResolver{err: errors.New("mongo blip")}
	p = &Publisher{identity: failing}
	if got := p.orgIDForTeam(context.Background(), "team"); got != "" {
		t.Fatalf("error orgID = %q, want empty", got)
	}
	failing.err = nil
	failing.orgs = map[string]string{"team": "org-9"}
	if got := p.orgIDForTeam(context.Background(), "team"); got != "org-9" {
		t.Fatalf("post-recovery orgID = %q, want org-9 (error must not be cached)", got)
	}
	// Org-less team (pre-backfill) → "" (runner charges the tenant key,
	// matching the gate's own fallback).
	p = &Publisher{identity: &fakeTeamResolver{orgs: map[string]string{"solo": ""}}}
	if got := p.orgIDForTeam(context.Background(), "solo"); got != "" {
		t.Fatalf("org-less orgID = %q, want empty", got)
	}
}
