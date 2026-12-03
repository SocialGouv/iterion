package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

type runPolicyRequest struct{ method, path, body string }

// runPolicyServer serves one level: GET answers its stored policy and
// updated_at; PUT records the body and answers conflicts first, if asked.
type runPolicyServer struct {
	mu        sync.Mutex
	requests  []runPolicyRequest
	stored    string // the level's view as GET answers it
	conflicts int    // PUTs answered 409 before one succeeds
}

func (s *runPolicyServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, runPolicyRequest{r.Method, r.URL.EscapedPath(), string(b)})
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut && s.conflicts > 0 {
			s.conflicts--
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"stale updated_at"}`))
			return
		}
		_, _ = w.Write([]byte(s.stored))
	}
}

func runRunPolicy(t *testing.T, srv *runPolicyServer, args ...string) ([]runPolicyRequest, error) {
	t.Helper()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_REMOTE_URL", ts.URL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-run-policy-token")
	t.Setenv("ITERION_REMOTE_TEAM", "test-team")
	previous := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = previous })
	root := &cobra.Command{Use: "remote", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newRemoteRunPolicyCmd())
	root.SetArgs(append([]string{"run-policy"}, args...))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	var err error
	_ = captureStdoutAllowingError(t, func() error { err = root.Execute(); return err })
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return append([]runPolicyRequest(nil), srv.requests...), err
}

const storedRunPolicy = `{"scope":"team","scope_id":"t1","policy":{"human_pause_warm":"15m"},"updated_at":"2026-12-03T10:00:00Z","effective":{"human_pause_warm":"15m","sources":{"human_pause_warm":"team"}}}`

// Each level is one route; a bot is a level in its team, its name escaped.
func TestRemoteRunPolicy_eachLevelIsItsRoute(t *testing.T) {
	for _, c := range []struct {
		args []string
		path string
	}{
		{[]string{"--platform"}, "/api/admin/run-policy"},
		{[]string{"--org", "o-1"}, "/api/orgs/o-1/run-policy"},
		{[]string{"--team", "t-1"}, "/api/teams/t-1/run-policy"},
		{[]string{"--team", "t-1", "--bot", "revi/review"}, "/api/teams/t-1/bots/revi%2Freview/run-policy"},
	} {
		reqs, err := runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy}, append([]string{"get"}, c.args...)...)
		if err != nil || len(reqs) != 1 || reqs[0].method != http.MethodGet || reqs[0].path != c.path {
			t.Fatalf("get %v: %v, requests %+v — want one GET %s", c.args, err, reqs, c.path)
		}
	}
}

// A command names exactly one level; a bot needs its team. Nothing is sent
// otherwise.
func TestRemoteRunPolicy_refusesAnUnnamedOrDoubleLevel(t *testing.T) {
	for _, args := range [][]string{
		{"get"},
		{"get", "--platform", "--team", "t-1"},
		{"get", "--org", "o-1", "--team", "t-1"},
		{"get", "--bot", "revi"},
		{"clear", "--org", "o-1", "--bot", "revi"},
	} {
		reqs, err := runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy}, args...)
		if err == nil || len(reqs) != 0 {
			t.Fatalf("%v: %v, requests %+v — want a refusal before any request", args, err, reqs)
		}
		// Refused by name, in the flags the operator types — not by the
		// client's later refusal of the path it would have built.
		if !strings.Contains(err.Error(), "--team ID") {
			t.Fatalf("%v: %v — want the refusal to name the level flags", args, err)
		}
	}
}

// set writes the window under the updated_at its read carried; clear writes
// null under it. An invalid window is refused before any write.
func TestRemoteRunPolicy_setAndClearWriteUnderTheirRead(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"set", "--team", "t-1", "--human-pause-warm", "5m"}, `{"policy":{"human_pause_warm":"5m"},"expected_updated_at":"2026-12-03T10:00:00Z"}`},
		{[]string{"set", "--team", "t-1", "--human-pause-warm", "0s"}, `{"policy":{"human_pause_warm":"0s"},"expected_updated_at":"2026-12-03T10:00:00Z"}`},
		{[]string{"clear", "--team", "t-1"}, `{"policy":null,"expected_updated_at":"2026-12-03T10:00:00Z"}`},
	} {
		reqs, err := runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy}, c.args...)
		if err != nil || len(reqs) != 2 || reqs[0].method != http.MethodGet || reqs[1].method != http.MethodPut {
			t.Fatalf("%v: %v, requests %+v — want a GET then a PUT", c.args, err, reqs)
		}
		if got, want := compactJSON(t, reqs[1].body), compactJSON(t, c.want); got != want {
			t.Fatalf("%v: PUT %s, want %s", c.args, got, want)
		}
	}
	for _, bad := range []string{"-1m", "soon"} {
		reqs, err := runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy}, "set", "--team", "t-1", "--human-pause-warm", bad)
		if err == nil {
			t.Fatalf("--human-pause-warm %q accepted", bad)
		}
		for _, r := range reqs {
			if r.method == http.MethodPut {
				t.Fatalf("--human-pause-warm %q was written: %+v", bad, reqs)
			}
		}
	}
}

// A concurrent write between the read and the write (409) is re-read and
// re-applied once; a second conflict is the operator's to see.
func TestRemoteRunPolicy_aConflictIsRetriedOnce(t *testing.T) {
	reqs, err := runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy, conflicts: 1}, "set", "--platform", "--human-pause-warm", "10m")
	if err != nil || len(reqs) != 4 {
		t.Fatalf("one conflict: %v, requests %+v — want GET, PUT 409, GET, PUT", err, reqs)
	}
	reqs, err = runRunPolicy(t, &runPolicyServer{stored: storedRunPolicy, conflicts: 2}, "set", "--platform", "--human-pause-warm", "10m")
	if err == nil || !strings.Contains(err.Error(), "409") || len(reqs) != 4 {
		t.Fatalf("two conflicts: %v, requests %+v — want the second 409 reported after one retry", err, reqs)
	}
}

func compactJSON(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON %q: %v", s, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
