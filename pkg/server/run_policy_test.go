package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
)

func runPolicyStores() (RunPolicyStoreFor, map[string]*platformcfg.MemoryStore[platformcfg.RunPolicyRecord]) {
	stores := map[string]*platformcfg.MemoryStore[platformcfg.RunPolicyRecord]{}
	return func(scopeID string) platformcfg.Store[platformcfg.RunPolicyRecord] {
		st, ok := stores[scopeID]
		if !ok {
			st = platformcfg.NewMemoryStore[platformcfg.RunPolicyRecord]()
			stores[scopeID] = st
		}
		return st
	}, stores
}

func seedRunPolicy(t *testing.T, storeFor RunPolicyStoreFor, scopeID string, window *string) {
	t.Helper()
	if err := storeFor(scopeID).Put(context.Background(), platformcfg.RunPolicyRecord{Policy: &runpolicy.Policy{HumanPauseWarm: window}}); err != nil {
		t.Fatal(err)
	}
}

// The fold reads bot, team, org, platform, nearest first, each level only
// when the run has it.
func TestRunPolicyFoldReadsTheLevelsNearestFirst(t *testing.T) {
	storeFor, stores := runPolicyStores()
	seedRunPolicy(t, storeFor, runpolicy.ScopePlatform, strp("5m"))
	seedRunPolicy(t, storeFor, runpolicy.OrgScopeID("org1"), strp("30m"))
	seedRunPolicy(t, storeFor, runpolicy.TeamScopeID("team1"), nil)
	seedRunPolicy(t, storeFor, runpolicy.BotScopeID("team1", "approver"), strp("0s"))

	for _, c := range []struct {
		name           string
		org, team, bot string
		want           time.Duration
		source         string
	}{
		{"the bot level answers, zero included", "org1", "team1", "approver", 0, runpolicy.SourceBot},
		{"another bot of the team inherits through an empty team level", "org1", "team1", "other", 30 * time.Minute, runpolicy.SourceOrg},
		{"an org-less team skips the org level", "", "team1", "other", 5 * time.Minute, runpolicy.SourcePlatform},
		{"a team-less launch reads the platform", "", "", "approver", 5 * time.Minute, runpolicy.SourcePlatform},
	} {
		got, err := resolveRunPolicy(context.Background(), storeFor, c.org, c.team, c.bot)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.HumanPauseWarm != c.want || got.Sources[runpolicy.FieldHumanPauseWarm] != c.source {
			t.Errorf("%s: got %s from %q, want %s from %q", c.name, got.HumanPauseWarm, got.Sources[runpolicy.FieldHumanPauseWarm], c.want, c.source)
		}
	}
	delete(stores, runpolicy.ScopePlatform)
	got, err := resolveRunPolicy(context.Background(), storeFor, "", "", "")
	if err != nil || got.HumanPauseWarm != runpolicy.DefaultHumanPauseWarm || got.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceDefault {
		t.Fatalf("nothing stored: got %+v, %v; want the default", got, err)
	}
}

type failingRunPolicyStore struct {
	platformcfg.Store[platformcfg.RunPolicyRecord]
}

func (failingRunPolicyStore) Get(context.Context) (*platformcfg.RunPolicyRecord, error) {
	return nil, errors.New("mongo unreachable")
}

// The window is a latency choice: a level the fold cannot read, or a stored
// value that does not resolve, stamps a run that parks at once — said in the
// snapshot and in a warning — and never refuses the launch.
func TestPublisherRunPolicyEffectiveStampsAParkAtOnceRunWhenALevelIsUnreadable(t *testing.T) {
	storeFor, _ := runPolicyStores()
	seedRunPolicy(t, storeFor, runpolicy.TeamScopeID("team1"), strp("10m"))
	for _, c := range []struct {
		name     string
		storeFor RunPolicyStoreFor
	}{
		{"unreadable level", func(scopeID string) platformcfg.Store[platformcfg.RunPolicyRecord] {
			if scopeID == runpolicy.OrgScopeID("org1") {
				return failingRunPolicyStore{}
			}
			return storeFor(scopeID)
		}},
		{"garbage stored past the routes", func(scopeID string) platformcfg.Store[platformcfg.RunPolicyRecord] {
			if scopeID == runpolicy.BotScopeID("team1", "approver") {
				st := platformcfg.NewMemoryStore[platformcfg.RunPolicyRecord]()
				_ = st.Put(context.Background(), platformcfg.RunPolicyRecord{Policy: &runpolicy.Policy{HumanPauseWarm: strp("later")}})
				return st
			}
			return storeFor(scopeID)
		}},
	} {
		var warned []string
		snap := PublisherRunPolicyEffective(c.storeFor, func(f string, a ...any) { warned = append(warned, fmt.Sprintf(f, a...)) })(context.Background(), "org1", "team1", "approver")
		if snap == nil || snap.HumanPauseWarm != "0s" || snap.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceUnavailable {
			t.Errorf("%s: stamped %+v, want a park-at-once run marked unavailable", c.name, snap)
		}
		if len(warned) != 1 {
			t.Errorf("%s: %d warnings, want one naming the cause", c.name, len(warned))
		}
	}
	snap := PublisherRunPolicyEffective(storeFor, nil)(context.Background(), "org1", "team1", "approver")
	if snap.HumanPauseWarm != "10m0s" || snap.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceTeam {
		t.Fatalf("readable levels stamped %+v, want the team's 10m", snap)
	}
}

func runPolicyRoute(s *Server, ctx context.Context, method, url, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, url, nil)
	} else {
		r = httptest.NewRequest(method, url, strings.NewReader(body))
	}
	r = r.WithContext(ctx)
	parts := strings.Split(url, "/")
	w := httptest.NewRecorder()
	switch {
	case strings.HasPrefix(url, "/api/admin/"):
		if method == "GET" {
			s.handleGetPlatformRunPolicy(w, r)
		} else {
			s.handlePutPlatformRunPolicy(w, r)
		}
	case strings.HasPrefix(url, "/api/orgs/"):
		r.SetPathValue("id", parts[3])
		if method == "GET" {
			s.handleGetOrgRunPolicy(w, r)
		} else {
			s.handlePutOrgRunPolicy(w, r)
		}
	case strings.Contains(url, "/bots/"):
		r.SetPathValue("id", parts[3])
		r.SetPathValue("bot", parts[5])
		if method == "GET" {
			s.handleGetBotRunPolicy(w, r)
		} else {
			s.handlePutBotRunPolicy(w, r)
		}
	default:
		r.SetPathValue("id", parts[3])
		if method == "GET" {
			s.handleGetTeamRunPolicy(w, r)
		} else {
			s.handlePutTeamRunPolicy(w, r)
		}
	}
	return w
}

func decodeRunPolicyView(t *testing.T, w *httptest.ResponseRecorder) runPolicyView {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var v runPolicyView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Who may write each level, the write contract (validation, CAS, clear), and
// the effective view.
func TestRunPolicyRoutes(t *testing.T) {
	s := newOrgTestServer(t)
	storeFor, _ := runPolicyStores()
	s.runPolicyStoreFor = storeFor
	seedRoutingPolicyWorld(t, s)

	const window = `{"policy": {"human_pause_warm": "10m"}}`
	for _, c := range []struct {
		name string
		ctx  context.Context
		url  string
		want int
	}{
		{"team admin writes the team level", asUser("u-teamadmin"), "/api/teams/team1/run-policy", http.StatusOK},
		{"team admin writes a bot of the team", asUser("u-teamadmin"), "/api/teams/team1/bots/approver/run-policy", http.StatusOK},
		{"org admin writes the org level", asUser("u-orgadmin"), "/api/orgs/org1/run-policy", http.StatusOK},
		{"org admin writes a bot of a member team", asUser("u-orgadmin"), "/api/teams/team2/bots/approver/run-policy", http.StatusOK},
		{"team viewer refused on the team", asUser("u-teamviewer"), "/api/teams/team1/run-policy", http.StatusForbidden},
		{"team viewer refused on a bot", asUser("u-teamviewer"), "/api/teams/team1/bots/approver/run-policy", http.StatusForbidden},
		{"org member refused on the org", asUser("u-orgmember"), "/api/orgs/org1/run-policy", http.StatusForbidden},
		{"outsider refused on the team", asUser("u-nobody"), "/api/teams/team1/run-policy", http.StatusForbidden},
	} {
		if w := runPolicyRoute(s, c.ctx, "PUT", c.url, window); w.Code != c.want {
			t.Errorf("%s: PUT %s = %d, want %d (%s)", c.name, c.url, w.Code, c.want, w.Body.String())
		}
	}

	for _, bad := range []string{
		`{}`,
		`{"policy": {"human_pause_warm": "soon"}}`,
		`{"policy": {"human_pause_warm": "-1m"}}`,
		`{"policy": {"human_pause_warm": "1m", "warm": true}}`,
	} {
		if w := runPolicyRoute(s, asUser("u-teamadmin"), "PUT", "/api/teams/team1/run-policy", bad); w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", bad, w.Code)
		}
	}

	// The bot level answers for its runs; the team view still shows its own.
	bot := decodeRunPolicyView(t, runPolicyRoute(s, asUser("u-teamviewer"), "GET", "/api/teams/team1/bots/approver/run-policy", ""))
	if bot.Effective.HumanPauseWarm != "10m0s" || bot.Effective.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceBot || bot.UpdatedAt == nil {
		t.Fatalf("bot view %+v", bot)
	}
	// CAS: a write on a stale stamp loses; the matching stamp lands.
	stale := fmt.Sprintf(`{"policy": {"human_pause_warm": "0s"}, "expected_updated_at": %q}`, bot.UpdatedAt.Add(-time.Second).Format(time.RFC3339Nano))
	if w := runPolicyRoute(s, asUser("u-teamadmin"), "PUT", "/api/teams/team1/bots/approver/run-policy", stale); w.Code != http.StatusConflict {
		t.Fatalf("stale write = %d, want 409", w.Code)
	}
	fresh := fmt.Sprintf(`{"policy": {"human_pause_warm": "0s"}, "expected_updated_at": %q}`, bot.UpdatedAt.Format(time.RFC3339Nano))
	if v := decodeRunPolicyView(t, runPolicyRoute(s, asUser("u-teamadmin"), "PUT", "/api/teams/team1/bots/approver/run-policy", fresh)); v.Effective.HumanPauseWarm != "0s" {
		t.Fatalf("zero window not answered: %+v", v)
	}
	// Clearing the bot level hands its runs back to the team.
	if v := decodeRunPolicyView(t, runPolicyRoute(s, asUser("u-teamadmin"), "PUT", "/api/teams/team1/bots/approver/run-policy", `{"policy": null}`)); v.Policy != nil || v.Effective.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceTeam {
		t.Fatalf("after clear: %+v", v)
	}
	// A member team of org1 without its own level inherits the org's.
	team2 := decodeRunPolicyView(t, runPolicyRoute(s, asUser("u-orgadmin"), "GET", "/api/teams/team2/run-policy", ""))
	if team2.Policy != nil || team2.Effective.Sources[runpolicy.FieldHumanPauseWarm] != runpolicy.SourceOrg {
		t.Fatalf("team2 view %+v, want the org level's answer", team2)
	}
	// The platform level is the super admin's.
	if w := runPolicyRoute(s, superAdminCtx(), "PUT", "/api/admin/run-policy", `{"policy": {"human_pause_warm": "20m"}}`); w.Code != http.StatusOK {
		t.Fatalf("platform PUT = %d: %s", w.Code, w.Body.String())
	}

	// A deployment without the store says so on write.
	s.runPolicyStoreFor = nil
	if w := runPolicyRoute(s, asUser("u-teamadmin"), "PUT", "/api/teams/team1/run-policy", window); w.Code != http.StatusInternalServerError {
		t.Fatalf("unwired store = %d, want 500", w.Code)
	}
}
