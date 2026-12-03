package cloudpublisher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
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
	// failFrom makes GetTeam fail with failErr from its failFrom-th call
	// on (1-based; 0 never), so a test can fail one read of a sequence.
	failFrom int
	failErr  error
}

func (f *fakeTeamResolver) GetTeam(_ context.Context, id string) (identity.Team, error) {
	f.calls++
	if f.err != nil {
		return identity.Team{}, f.err
	}
	if f.failFrom > 0 && f.calls >= f.failFrom {
		return identity.Team{}, f.failErr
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

// The platform-tier answer the model catalog reads and the credential
// preview judge the team's org as the launch stamps it, read fresh: a team
// moved to another org is judged on its new org at the very next call, never
// on the org it left (#4009).
func TestPlatformTierConsulted_JudgesTheTeamsCurrentOrg(t *testing.T) {
	ids := &fakeTeamResolver{orgs: map[string]string{"team-x": "org-in"}}
	p := &Publisher{identity: ids, platformAudience: audienceResolver(enforcedPlatformAudience(), nil), logger: testLogger()}
	ctx := context.Background()
	if got, err := p.PlatformTierConsulted(ctx, "team-x"); err != nil || !got {
		t.Fatalf("team in org-in: PlatformTierConsulted = %v, %v; want consulted through its org", got, err)
	}
	ids.orgs["team-x"] = "org-out"
	if got, err := p.PlatformTierConsulted(ctx, "team-x"); err != nil || got {
		t.Fatalf("team moved to org-out: PlatformTierConsulted = %v, %v; want not consulted — the answer judged the org the team left", got, err)
	}
}

// A failed org read is an error, never an answer: read as "no org", it
// would judge the team outside an org-admitted audience while the launch
// refuses on that very read.
func TestPlatformTierConsulted_AFailedOrgReadIsAnError(t *testing.T) {
	// The pool and policy reads answer; every read after them fails.
	ids := &fakeTeamResolver{orgs: map[string]string{"team-org": "org-in"}, failFrom: 3, failErr: errors.New("mongo: connection reset")}
	p := &Publisher{identity: ids, platformAudience: audienceResolver(enforcedPlatformAudience(), nil), logger: testLogger()}
	got, err := p.PlatformTierConsulted(context.Background(), "team-org")
	if err == nil {
		t.Fatalf("PlatformTierConsulted = %v, nil after %d team reads — the failed org read was turned into an answer", got, ids.calls)
	}
	if got {
		t.Errorf("PlatformTierConsulted answered consulted alongside its error")
	}
}

// The credential preview reads the team's org fresh too: after a move, the
// org tier it shows is the new org's, never the old one's.
func TestCredentialPreview_JudgesTheTeamsCurrentOrg(t *testing.T) {
	p, _ := llmFallbackPublisher(t, nil)
	seedKeyFP(t, p.apiKeys, p.sealer, secrets.OrgTierTenantID("org-1"), secrets.ProviderAnthropic, "sk-ant-org1", "fp-ant-org1")
	// Both orgs admit team1, so only the org read decides which org's key
	// the preview can show.
	ids := &fakeTeamResolver{orgs: map[string]string{"team1": "org-1"}, orgDocs: map[string]identity.Org{
		"org-1": {ID: "org-1", CredentialAudience: identity.CredentialAudience{Teams: []string{"team1"}}},
		"org-2": {ID: "org-2", CredentialAudience: identity.CredentialAudience{Teams: []string{"team1"}}},
	}}
	p.identity = ids
	wf := compileTestSource(t, anthropicPinnedBot)
	hasOrg1 := func(v runview.CredentialPreview) bool {
		for _, c := range v.Candidates {
			if c.Tier == "org" {
				return true
			}
		}
		return false
	}
	v, err := p.PreviewCredentials(context.Background(), previewSpec("team1", "owner1"), wf)
	if err != nil {
		t.Fatalf("PreviewCredentials: %v", err)
	}
	if !hasOrg1(v) {
		t.Fatalf("team in org-1: no org-tier candidate — the fixture does not reach the org tier: %+v", v.Candidates)
	}
	ids.orgs["team1"] = "org-2"
	v, err = p.PreviewCredentials(context.Background(), previewSpec("team1", "owner1"), wf)
	if err != nil {
		t.Fatalf("PreviewCredentials after the move: %v", err)
	}
	if hasOrg1(v) {
		t.Fatalf("team moved to org-2 (no key): the preview still shows org-1's key — it judged the org the team left")
	}
}

// A failed org read is reported, and the verdict is conditional: the org
// tier and the org-scoped pools were not consulted, so a refusal stated on
// the tiers that answered is not the launch's decision.
func TestCredentialPreview_AFailedOrgReadMakesTheVerdictConditional(t *testing.T) {
	p, _ := llmFallbackPublisher(t, nil)
	p.identity = &fakeTeamResolver{err: errors.New("mongo: connection reset")}
	spec := previewSpec("team1", "owner1")
	wf := compileTestSource(t, anthropicPinnedBot)
	out, verdict, err := p.previewCredentials(context.Background(), spec, wf, launchPreviewProgram(spec, wf))
	if err != nil {
		t.Fatalf("previewCredentials: %v", err)
	}
	if !strings.Contains(strings.Join(out.Warnings, "\n"), "team's org could not be read") {
		t.Errorf("no warning names the failed org read: %v", out.Warnings)
	}
	if !verdict.conditional {
		t.Errorf("verdict is definitive although the org tier was never read")
	}
}
