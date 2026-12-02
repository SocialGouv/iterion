package runner

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/usagecap"
)

// TestRecordOrgSpendKey pins the usage key the runner charges spend to:
// the message's OrgID (the key the launch gate metered on) with a
// TenantID fallback for pre-orgid messages and org-less teams. Charging
// the team key when an org exists left the org's cost-cap document at
// zero forever — the multi-team cost-cap bug.
func TestRecordOrgSpendKey(t *testing.T) {
	cases := []struct {
		name    string
		orgID   string
		wantKey string
	}{
		{"org message charges the org key", "org-1", "org-1"},
		{"pre-orgid message falls back to the tenant key", "", "team-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := orgusage.NewMemoryCounter()
			r := &Runner{cfg: Config{OrgUsage: counter, Logger: iterlog.New(iterlog.LevelError, nil)}}
			usage := newMetricsEmitter(nil, nil, nil, nil)
			usage.mu.Lock()
			usage.runCostUSD = 1.5
			usage.runInputTokens = 100
			usage.runOutputTokens = 50
			usage.mu.Unlock()

			r.recordOrgSpend(context.Background(), &queue.RunMessage{RunID: "run-1", TenantID: "team-a", OrgID: tc.orgID}, usage)

			now := time.Now().UTC()
			got, err := counter.Usage(context.Background(), orgusage.OrgSubject(tc.wantKey), now)
			if err != nil {
				t.Fatal(err)
			}
			if got.CostUSD != 1.5 || got.InputTokens != 100 || got.OutputTokens != 50 {
				t.Fatalf("usage on %q = %+v, want cost 1.5 / 100 / 50", tc.wantKey, got)
			}
			// Nothing lands on the other key.
			other := "org-1"
			if tc.wantKey == "org-1" {
				other = "team-a"
			}
			if u, _ := counter.Usage(context.Background(), orgusage.OrgSubject(other), now); u.CostUSD != 0 {
				t.Fatalf("spend leaked onto %q: %+v", other, u)
			}
		})
	}
}

// TestGitOpTimeoutBoundsSubprocess proves runGit is wall-clock bounded
// even when the caller's ctx has no deadline — the exact shape of a run
// launched without --timeout, where a wedged clone used to pin the
// runner pod (one in-flight run each) forever.
func TestGitOpTimeoutBoundsSubprocess(t *testing.T) {
	r := &Runner{cfg: Config{Logger: iterlog.Nop()}}
	// A fetch against RFC 5737 TEST-NET-1 blackholes (SYN never answered)
	// on typical hosts, wedging git in the TCP connect — the shape of a
	// stalled remote. On environments that instead answer/refuse fast the
	// command errors immediately and the elapsed assertion still holds:
	// the property under test is "runGit RETURNS promptly", not the error.
	// The init setup runs under the DEFAULT timeout: on a loaded CI
	// runner even `git init` can outlive a tight test override.
	dir := t.TempDir()
	if err := r.runGit(context.Background(), dir, "", "init", "-q"); err != nil {
		t.Fatalf("git init: %v", err)
	}

	old := gitOpTimeout
	gitOpTimeout = time.Second
	defer func() { gitOpTimeout = old }()
	start := time.Now()
	_ = r.runGit(context.Background(), dir, "", "fetch", "http://192.0.2.1/repo.git")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runGit returned after %s — the per-op timeout did not bound the subprocess", elapsed)
	}
}

// TestRecordOrgSpend_NoOpShapes pins the guard clauses: no counter wired,
// zero accumulated spend, and a tenant-less message all record nothing
// (and never panic).
func TestRecordOrgSpend_NoOpShapes(t *testing.T) {
	t.Run("nil counter", func(t *testing.T) {
		r := &Runner{cfg: Config{Logger: iterlog.Nop()}}
		usage := newMetricsEmitter(nil, nil, nil, nil)
		usage.mu.Lock()
		usage.runCostUSD = 1
		usage.mu.Unlock()
		r.recordOrgSpend(context.Background(), &queue.RunMessage{RunID: "run-1", TenantID: "team-a"}, usage)
	})
	t.Run("zero totals record nothing", func(t *testing.T) {
		counter := orgusage.NewMemoryCounter()
		r := &Runner{cfg: Config{OrgUsage: counter, Logger: iterlog.Nop()}}
		r.recordOrgSpend(context.Background(), &queue.RunMessage{RunID: "run-1", TenantID: "team-a", OrgID: "org-1"}, newMetricsEmitter(nil, nil, nil, nil))
		if u, _ := counter.Usage(context.Background(), orgusage.OrgSubject("org-1"), time.Now().UTC()); u.CostUSD != 0 || u.InputTokens != 0 {
			t.Fatalf("zero-spend attempt recorded usage: %+v", u)
		}
	})
	t.Run("tenant-less message records nothing", func(t *testing.T) {
		counter := orgusage.NewMemoryCounter()
		r := &Runner{cfg: Config{OrgUsage: counter, Logger: iterlog.Nop()}}
		usage := newMetricsEmitter(nil, nil, nil, nil)
		usage.mu.Lock()
		usage.runCostUSD = 2
		usage.mu.Unlock()
		r.recordOrgSpend(context.Background(), &queue.RunMessage{RunID: "run-1"}, usage)
		if u, _ := counter.Usage(context.Background(), orgusage.OrgSubject(""), time.Now().UTC()); u.CostUSD != 0 {
			t.Fatalf("tenant-less spend recorded: %+v", u)
		}
	})
	t.Run("nil usage", func(t *testing.T) {
		r := &Runner{cfg: Config{OrgUsage: orgusage.NewMemoryCounter(), Logger: iterlog.Nop()}}
		r.recordOrgSpend(context.Background(), &queue.RunMessage{RunID: "run-1", TenantID: "team-a"}, nil)
	})
}

// TestMetricsEmitter_RunTotalsAccumulate pins the per-run accumulation the
// org-spend charge reads: claw step events add input+output tokens and a
// cost for priced models; delegate events add their aggregated count to
// the input side (no price table → cost floor untouched).
func TestMetricsEmitter_RunTotalsAccumulate(t *testing.T) {
	m := newMetricsEmitter(&recordingEmitter{}, nil, nil, nil) // nil registry: totals still accumulate

	_, _ = m.AppendEvent(context.Background(), "run-1", store.Event{
		Type: store.EventLLMRequest, NodeID: "n1",
		Data: map[string]any{"model": "claude-sonnet-4-6"},
	})
	_, _ = m.AppendEvent(context.Background(), "run-1", store.Event{
		Type: store.EventLLMStepFinished, NodeID: "n1",
		Data: map[string]any{"input_tokens": float64(1000), "output_tokens": float64(500)},
	})
	_, _ = m.AppendEvent(context.Background(), "run-1", store.Event{
		Type: store.EventDelegateFinished, NodeID: "n2",
		Data: map[string]any{"backend": "claude_code", "tokens": float64(420)},
	})

	// The mixed shape #992 is about: claw measured a real 1000/500 split,
	// the claude_code delegate reported 420 it could not split. Merging the
	// two under `input` made the measured figure unreadable — 1420 input is
	// neither a measurement nor a total.
	cost, in, out, aggregate := m.RunTotals()
	if in != 1000 {
		t.Errorf("input tokens = %d, want 1000 — claw's measured input alone", in)
	}
	if out != 500 {
		t.Errorf("output tokens = %d, want 500", out)
	}
	if aggregate != 420 {
		t.Errorf("aggregate tokens = %d, want 420 — the delegate's unsplittable total", aggregate)
	}
	if total := in + out + aggregate; total != 1920 {
		t.Errorf("summed tokens = %d, want 1920 — the total must stay exact", total)
	}
	if cost <= 0 {
		t.Errorf("cost = %v, want > 0 for a priced claw model", cost)
	}
}

// #659 pt 2: the runner bumps `last_used_at` on every API key whose
// fingerprint sits in the resolved credentials, at the START and at the
// END of each attempt — nothing moves it during a turn (there is no live
// per-call signal), so the studio can tell a key idle for hours from one
// an attempt is holding, to attempt granularity. The launch-grant-only
// bump left `last_used_at` frozen for hours on keys actively spending —
// measured live 2026-09-03 ("2.5h idle while serving a third run's
// delegate the whole time").
//
// The oracle is the STORE: after recordOrgSpend, the key's
// last_used_at moves to the metering timestamp — even though msg.SecretsRef
// was never touched (the runner reads Credentials from ctx, which
// injectCredentials stamped for the whole executeRun).
func TestRecordOrgSpend_BumpsApiKeyFingerprintUsed(t *testing.T) {
	apiKeys := secrets.NewMemoryApiKeyStore()
	tenantCtx := store.WithTenant(context.Background(), "team-a")
	id := secrets.NewApiKeyID()
	sealer, err := secrets.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := secrets.SealAPIKey(sealer, id, []byte("sk-ant-live"))
	if err != nil {
		t.Fatal(err)
	}
	fp := secrets.FingerprintSHA256("sk-ant-live")
	if err := apiKeys.Create(tenantCtx, secrets.ApiKey{
		ID: id, ScopeTeamID: "team-a", Provider: secrets.ProviderAnthropic,
		Name: "live", SealedSecret: sealed, Fingerprint: fp,
	}); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	if got, _ := apiKeys.Get(tenantCtx, id); got.LastUsedAt != nil {
		t.Fatalf("fresh key must have no last_used_at")
	}

	r := &Runner{cfg: Config{
		ApiKeys:  apiKeys,
		OrgUsage: orgusage.NewMemoryCounter(),
		Logger:   iterlog.Nop(),
	}}
	usage := newMetricsEmitter(nil, nil, nil, nil)
	usage.mu.Lock()
	usage.runCostUSD = 1
	usage.mu.Unlock()

	// Simulate what injectCredentials stamps on the executeRun ctx.
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Fingerprints: map[string]string{string(secrets.ProviderAnthropic): fp},
	})
	r.recordOrgSpend(ctx, &queue.RunMessage{RunID: "run-1", TenantID: "team-a", OrgID: "org-1"}, usage)

	// Best-effort store writes settle synchronously in the memory store.
	got, err := apiKeys.Get(tenantCtx, id)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if got.LastUsedAt == nil {
		t.Fatalf("last_used_at not bumped — the metering-time bump did not run")
	}
	if time.Since(*got.LastUsedAt) > 5*time.Second {
		t.Fatalf("last_used_at stale (%s ago)", time.Since(*got.LastUsedAt))
	}
}

// seedFingerprintedKey stores one sealed anthropic key carrying the
// fingerprint of its plaintext, the way the BYOK route stamps it.
func seedFingerprintedKey(t *testing.T, apiKeys secrets.ApiKeyStore, sealer secrets.Sealer, plaintext string) (id, fp string) {
	t.Helper()
	tenantCtx := store.WithTenant(context.Background(), "team-a")
	id = secrets.NewApiKeyID()
	sealed, err := secrets.SealAPIKey(sealer, id, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	fp = secrets.FingerprintSHA256(plaintext)
	if err := apiKeys.Create(tenantCtx, secrets.ApiKey{
		ID: id, ScopeTeamID: "team-a", Provider: secrets.ProviderAnthropic,
		Name: "live", SealedSecret: sealed, Fingerprint: fp,
	}); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	return id, fp
}

// An attempt that measured nothing still HELD the key — a delegate that
// streamed no usage, a run refused at its first call. RunTotals is lossy;
// the bump must not hide behind it (the 2.5h incident reproduces exactly
// when it does).
func TestRecordOrgSpend_BumpsFingerprintEvenWithZeroUsage(t *testing.T) {
	apiKeys := secrets.NewMemoryApiKeyStore()
	sealer, err := secrets.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	id, fp := seedFingerprintedKey(t, apiKeys, sealer, "sk-ant-quiet")
	r := &Runner{cfg: Config{ApiKeys: apiKeys, OrgUsage: orgusage.NewMemoryCounter(), Logger: iterlog.Nop()}}
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Fingerprints: map[string]string{string(secrets.ProviderAnthropic): fp},
	})
	// Zero totals: the gate that used to swallow the bump.
	r.recordOrgSpend(ctx, &queue.RunMessage{RunID: "run-1", TenantID: "team-a", OrgID: "org-1"}, newMetricsEmitter(nil, nil, nil, nil))
	got, err := apiKeys.Get(store.WithTenant(context.Background(), "team-a"), id)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if got.LastUsedAt == nil {
		t.Fatal("last_used_at not bumped on a zero-usage attempt end — the bump is still behind the spend gate")
	}
}

// The attempt-START half, and its order: admitAttempt bumps the held keys
// as soon as the run is admitted, so a multi-hour attempt does not read as
// an idle key until it ends — and NOT before the pre-flight, so a run
// parked on a ceiling never dates a key it will not spend. Proven through
// the real sealed-bundle path, not by calling the bump directly.
func TestAdmitAttempt_BumpsHeldKeysOnceAdmitted(t *testing.T) {
	sealer := testSealer(t)
	apiKeys := secrets.NewMemoryApiKeyStore()
	id, _ := seedFingerprintedKey(t, apiKeys, sealer, "sk-ant-held")
	rs := secrets.NewMemoryRunSecretsStore()
	sealed, dek := sealDekFixture(t, "team-a", "run-1", secrets.RunBundle{
		APIKeys: map[secrets.Provider]string{secrets.ProviderAnthropic: "sk-ant-held"},
	})
	if err := rs.Put(context.Background(), secrets.RunSecretsRecord{ID: "ref-1", TenantID: "team-a", RunID: "run-1", KeyID: secrets.DEKKeyID, SealedBundle: sealed}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Logger: iterlog.Nop(), RunSecrets: rs, Sealer: sealer, ApiKeys: apiKeys}}
	msg := &queue.RunMessage{RunID: "run-1", TenantID: "team-a", SecretsRef: "ref-1", BundleDEK: dek}
	ctx, cleanup, err := r.injectCredentials(context.Background(), msg)
	if err != nil {
		t.Fatalf("injectCredentials: %v", err)
	}
	defer cleanup()

	read := func(t *testing.T) *secrets.ApiKey {
		t.Helper()
		got, err := apiKeys.Get(store.WithTenant(context.Background(), "team-a"), id)
		if err != nil {
			t.Fatalf("read key: %v", err)
		}
		return &got
	}
	// Holding the plaintext is not spending it: nothing is stamped until
	// the run is admitted.
	if k := read(t); k.LastUsedAt != nil {
		t.Fatal("last_used_at stamped by injectCredentials alone — a run the pre-flight parks would date a key it never spent")
	}
	if err := r.admitAttempt(ctx, nil, msg); err != nil {
		t.Fatalf("admitAttempt on an uncapped runner: %v", err)
	}
	if k := read(t); k.LastUsedAt == nil {
		t.Fatal("last_used_at not bumped once the attempt was admitted — the key reads idle until the attempt ends")
	}
}

// The other side of the order: a run the pre-flight parks must leave every
// key exactly as idle as it found it.
func TestAdmitAttempt_ParkedRunStampsNothing(t *testing.T) {
	sealer := testSealer(t)
	apiKeys := secrets.NewMemoryApiKeyStore()
	id, fp := seedFingerprintedKey(t, apiKeys, sealer, "sk-ant-capped")

	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		APIKeys:      map[secrets.Provider]string{secrets.ProviderAnthropic: "sk-ant-capped"},
		Fingerprints: map[string]string{string(secrets.ProviderAnthropic): fp},
	})
	msg := &queue.RunMessage{RunID: "run-capped", TenantID: "team-a"}

	caps := usagecap.NewMemStore()
	if err := caps.Record(context.Background(), usageCapKey(ctx, msg), usagecap.Reading{
		Window:      usagecap.WindowSevenDay,
		Utilization: 0.95,
		Status:      usagecap.StatusRejected,
		ResetsAt:    time.Now().UTC().Add(5 * 24 * time.Hour),
		ObservedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	r := capRunner(capTestPolicy(), caps, &capStatusStore{})
	r.cfg.ApiKeys = apiKeys
	if err := r.admitAttempt(ctx, capLLMWorkflow(), msg); err == nil {
		t.Fatal("a capped run must be parked by the pre-flight")
	}
	got, err := apiKeys.Get(store.WithTenant(context.Background(), "team-a"), id)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if got.LastUsedAt != nil {
		t.Fatalf("a parked run stamped last_used_at (%v) on a key it never spent", got.LastUsedAt)
	}
}

// fingerprintSpyStore records which fingerprints the runner asked the
// api_keys store to bump.
type fingerprintSpyStore struct {
	secrets.ApiKeyStore
	asked []string
}

func (s *fingerprintSpyStore) MarkFingerprintUsed(ctx context.Context, fingerprint string, at time.Time) error {
	s.asked = append(s.asked, fingerprint)
	return s.ApiKeyStore.MarkFingerprintUsed(ctx, fingerprint, at)
}

// An OAuth slot's fingerprint is a subscription's identity in the OAuth
// store; asking the api_keys collection for it is a lookup that matches
// nothing. Only API-key slots reach the store.
func TestMarkCredFingerprintsUsed_SkipsOAuthSlots(t *testing.T) {
	spy := &fingerprintSpyStore{ApiKeyStore: secrets.NewMemoryApiKeyStore()}
	r := &Runner{cfg: Config{ApiKeys: spy, Logger: iterlog.Nop()}}
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Fingerprints: map[string]string{
			string(secrets.ProviderAnthropic):   "aaaa000011112222",
			string(secrets.ProviderOpenAI):      "aaaa000011112222", // same secret on two slots: asked once
			string(secrets.OAuthKindClaudeCode): "cccc333344445555",
			string(secrets.OAuthKindCodex):      "dddd333344445555",
		},
	})
	r.markCredFingerprintsUsed(ctx, &queue.RunMessage{RunID: "run-1"}, time.Now().UTC())
	if len(spy.asked) != 1 || spy.asked[0] != "aaaa000011112222" {
		t.Fatalf("store asked for %v, want exactly the one API-key fingerprint", spy.asked)
	}
}

// TestRecordOrgSpend_ChargesTheForkAuthorBesideTheOrg: the fork review
// lane's SECOND charge (ADR-162 decision 5) — a message carrying the
// author's metering subject charges the same spend on it beside the org's,
// and a message without one (every trusted run's, and every run that
// predates the fork lane) charges the org alone.
func TestRecordOrgSpend_ChargesTheForkAuthorBesideTheOrg(t *testing.T) {
	counter := orgusage.NewMemoryCounter()
	r := &Runner{cfg: Config{OrgUsage: counter, Logger: iterlog.New(iterlog.LevelError, nil)}}
	usage := newMetricsEmitter(nil, nil, nil, nil)
	usage.mu.Lock()
	usage.runCostUSD = 1.5
	usage.runInputTokens = 100
	usage.runOutputTokens = 50
	usage.mu.Unlock()

	author := orgusage.ForkAuthorSubject("org-1", "github", "4242")
	r.recordOrgSpend(context.Background(), &queue.RunMessage{
		RunID: "run-1", TenantID: "team-a", OrgID: "org-1",
		ForkAuthorSubject: string(author),
	}, usage)

	now := time.Now().UTC()
	orgU, err := counter.Usage(context.Background(), orgusage.OrgSubject("org-1"), now)
	if err != nil {
		t.Fatal(err)
	}
	if orgU.CostUSD != 1.5 || orgU.InputTokens != 100 || orgU.OutputTokens != 50 {
		t.Fatalf("org usage = %+v, want the same charge the org always took", orgU)
	}
	authorU, err := counter.Usage(context.Background(), author, now)
	if err != nil {
		t.Fatal(err)
	}
	if authorU.CostUSD != 1.5 || authorU.InputTokens != 100 || authorU.OutputTokens != 50 {
		t.Fatalf("fork-author usage = %+v, want the SAME figures the org was charged — the bound's ceiling reads what the run actually spent", authorU)
	}
}

// spendRecorder is a MemoryCounter that also records the subjects AddSpend
// was called with, in order.
type spendRecorder struct {
	*orgusage.MemoryCounter
	subjects []orgusage.Subject
}

func (r *spendRecorder) AddSpend(ctx context.Context, s orgusage.Subject, when time.Time, cost float64, in, out, agg int64) error {
	r.subjects = append(r.subjects, s)
	return r.MemoryCounter.AddSpend(ctx, s, when, cost, in, out, agg)
}

// TestRecordOrgSpend_ChargesTheTeamBesideTheOrg: ADR-175 D2 — the run's
// spend lands on its team's ceiling counter, a subject derived from the
// message's org and team ids through the helper the gate charges runs on,
// and on the org's as before. A message with no org id (an org-less team)
// charges the team key as the org, and no team subject. Red when the team
// charge is dropped, keyed on another id, or made for an org-less team.
func TestRecordOrgSpend_ChargesTheTeamBesideTheOrg(t *testing.T) {
	charge := func(msg *queue.RunMessage) *spendRecorder {
		counter := &spendRecorder{MemoryCounter: orgusage.NewMemoryCounter()}
		r := &Runner{cfg: Config{OrgUsage: counter, Logger: iterlog.New(iterlog.LevelError, nil)}}
		usage := newMetricsEmitter(nil, nil, nil, nil)
		usage.mu.Lock()
		usage.runCostUSD = 2.25
		usage.runInputTokens = 30
		usage.runOutputTokens = 12
		usage.mu.Unlock()
		r.recordOrgSpend(context.Background(), msg, usage)
		return counter
	}
	ctx, now := context.Background(), time.Now().UTC()

	counter := charge(&queue.RunMessage{RunID: "run-1", TenantID: "team-a", OrgID: "org-1"})
	team, _ := orgusage.TeamSubject("org-1", "team-a")
	if u, _ := counter.Usage(ctx, team, now); u.CostUSD != 2.25 || u.InputTokens != 30 || u.OutputTokens != 12 {
		t.Fatalf("team usage = %+v, want the run's spend on the team's ceiling counter", u)
	}
	if u, _ := counter.Usage(ctx, orgusage.OrgSubject("org-1"), now); u.CostUSD != 2.25 {
		t.Fatalf("org usage = %+v, want the org charged as before", u)
	}
	if got := counter.subjects; len(got) != 2 {
		t.Fatalf("charged subjects = %v, want the org's and the team's only", got)
	}

	orgless := charge(&queue.RunMessage{RunID: "run-2", TenantID: "team-z"})
	if got := orgless.subjects; len(got) != 1 || got[0] != orgusage.OrgSubject("team-z") {
		t.Fatalf("org-less team: charged subjects = %v, want the team key as the org and no team subject", got)
	}
}

// orgSpendBudget covers every write recordOrgSpend makes in sequence: the
// bounded writes are counted in the source of the functions it runs, so a
// charge added without its share of the budget reddens here.
func TestOrgSpendBudget_CoversEverySpendWrite(t *testing.T) {
	fset := token.NewFileSet()
	inScope := map[string]bool{"recordOrgSpend": true, "markCredFingerprintsUsed": true, "recordCredentialSpend": true}
	writes, seen := 0, map[string]bool{}
	for _, name := range []string{"loop_spend.go", "loop_cred_spend.go"} {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !inScope[fn.Name.Name] {
				continue
			}
			seen[fn.Name.Name] = true
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "spendWriteTimeout" {
					writes++
				}
				return true
			})
		}
	}
	if len(seen) != len(inScope) {
		t.Fatalf("found %v of %v — the count read the wrong functions", seen, inScope)
	}
	if writes < 5 {
		t.Fatalf("counted %d bounded writes, want at least the five recordOrgSpend makes", writes)
	}
	if orgSpendBudget < time.Duration(writes)*spendWriteTimeout {
		t.Fatalf("orgSpendBudget = %s, under the %d writes × %s recordOrgSpend may take", orgSpendBudget, writes, spendWriteTimeout)
	}
}
