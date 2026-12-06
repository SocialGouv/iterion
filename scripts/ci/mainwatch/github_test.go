package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// The listing asks for push, schedule and workflow_dispatch runs, one listing
// each: a pull request from a fork's `main` also has head branch main, and a
// page of those would hide main's runs. The nightly is one of main's runs,
// and a green dispatch run counts as a heavy green run for heavy-gate.sh.
func TestMainRunsListsPushScheduleAndDispatchRuns(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Encode())
		switch r.URL.Query().Get("event") {
		case "push":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":2,"run_number":20,"event":"push"}]}`))
		case "schedule":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":3,"run_number":21,"event":"schedule"}]}`))
		case "workflow_dispatch":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":4,"run_number":22,"event":"workflow_dispatch"}]}`))
		default:
			http.Error(w, "unexpected listing "+r.URL.RawQuery, http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, repo: "SocialGouv/iterion", workflow: "tests.yml", http: srv.Client()}
	runs, err := c.MainRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"branch=main&event=push&per_page=100", "branch=main&event=schedule&per_page=100", "branch=main&event=workflow_dispatch&per_page=100"}
	if !slices.Equal(queries, want) {
		t.Fatalf("queries = %q, want %q", queries, want)
	}
	var ids []int64
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []int64{2, 3, 4}) {
		t.Fatalf("runs = %v, want the push run 2, the nightly 3 and the dispatch run 4", ids)
	}
}

// A full page of push runs is a window: a nightly older than its oldest run
// would let the last-green lookup reach past push runs the page cut off.
func TestMainRunsClipsTheNightliesToAFullPushWindow(t *testing.T) {
	var push []string
	for i := 0; i < 100; i++ {
		push = append(push, fmt.Sprintf(`{"id":%d,"run_number":%d,"event":"push"}`, 1000+i, 500+i))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("event") {
		case "push":
			_, _ = w.Write([]byte(`{"workflow_runs":[` + strings.Join(push, ",") + `]}`))
		case "schedule":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":7,"run_number":550,"event":"schedule"},{"id":8,"run_number":499,"event":"schedule"}]}`))
		case "workflow_dispatch":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":9,"run_number":560,"event":"workflow_dispatch"},{"id":10,"run_number":498,"event":"workflow_dispatch"}]}`))
		}
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, repo: "SocialGouv/iterion", workflow: "tests.yml", http: srv.Client()}
	runs, err := c.MainRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	has := func(id int64) bool { return slices.ContainsFunc(runs, func(r Run) bool { return r.ID == id }) }
	if len(runs) != 102 || !has(7) || has(8) || !has(9) || has(10) {
		t.Fatalf("got %d runs (nightly 7 kept: %v, nightly 8 kept: %v, dispatch 9 kept: %v, dispatch 10 kept: %v), want the 100 push runs, nightly 7 and dispatch 9 only", len(runs), has(7), has(8), has(9), has(10))
	}
}

// The merge base of a branch is read from the compare of main with it. An
// answer that names none is refused: rows counted against no base would be
// counted against main, which is the notice main-watch must not send.
func TestMergeBaseIsReadFromTheCompareOfMainWithTheBranch(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/repos/SocialGouv/iterion/compare/main...main-watch/quarantine-run-1":
			_, _ = w.Write([]byte(`{"merge_base_commit":{"sha":"base1234567"},"commits":[{"sha":"abcdef12"}],"total_commits":1,"files":[{"filename":"scripts/ci/test-quarantine.tsv"}]}`))
		case "/repos/SocialGouv/iterion/compare/main...unrelated":
			_, _ = w.Write([]byte(`{"merge_base_commit":null,"commits":[],"total_commits":0,"files":[]}`))
		default:
			http.Error(w, "unexpected "+r.URL.RequestURI(), http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, repo: "SocialGouv/iterion", workflow: "tests.yml", http: srv.Client()}
	sha, err := c.MergeBase(context.Background(), "main", "main-watch/quarantine-run-1")
	if err != nil || sha != "base1234567" {
		t.Fatalf("merge base = %q, err %v — want the compare's merge_base_commit", sha, err)
	}
	if want := "/repos/SocialGouv/iterion/compare/main...main-watch/quarantine-run-1?per_page=1"; len(paths) != 1 || paths[0] != want {
		t.Fatalf("requests = %q, want one compare, %s", paths, want)
	}
	if sha, err := c.MergeBase(context.Background(), "main", "unrelated"); err == nil || sha != "" {
		t.Fatalf("a compare naming no merge base: sha %q, err %v — want an error", sha, err)
	}
}

// The auto-merge history is read from the pull request's timeline under the
// job's token, an actor GitHub does not name kept as empty, and a timeline
// longer than the page, an item of another type or a GraphQL error refused
// rather than read as "never armed". totalCount counts the whole timeline,
// whatever the itemTypes filter: only filteredCount counts the items asked.
func TestAutoMergeHistoryReadsTheTimeline(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		want   []AutoMergeEvent
		err    string
	}{
		"disabled twice": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":9,"filteredCount":2,"nodes":[{"__typename":"AutoMergeDisabledEvent","actor":{"login":"someone"},"reason":""},{"__typename":"AutoMergeDisabledEvent","actor":null,"reason":"merge conflict"}]}}}}}`,
			want:   []AutoMergeEvent{{Kind: AutoMergeDisabled, Actor: "someone"}, {Kind: AutoMergeDisabled, Reason: "merge conflict"}},
		},
		// The answer GitHub gave for #3702, never armed.
		"never armed": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":7,"filteredCount":0,"nodes":[]}}}}}`,
		},
		// The answer GitHub gave for #3680: armed, queued, dequeued by a
		// person, armed again, then merged by the queue.
		"queued and dequeued": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":17,"filteredCount":6,"nodes":[{"__typename":"AutoMergeEnabledEvent","actor":{"login":"devthejo"}},{"__typename":"AddedToMergeQueueEvent","actor":{"login":"devthejo"}},{"__typename":"RemovedFromMergeQueueEvent","actor":{"login":"devthejo"},"reason":"manual"},{"__typename":"AutoMergeEnabledEvent","actor":{"login":"devthejo"}},{"__typename":"AddedToMergeQueueEvent","actor":{"login":"devthejo"}},{"__typename":"RemovedFromMergeQueueEvent","actor":{"login":"github-merge-queue"},"reason":"merged"}]}}}}}`,
			want: []AutoMergeEvent{
				{Kind: AutoMergeEnabled, Actor: "devthejo"}, {Kind: AddedToQueue, Actor: "devthejo"}, {Kind: RemovedFromQueue, Actor: "devthejo", Reason: "manual"},
				{Kind: AutoMergeEnabled, Actor: "devthejo"}, {Kind: AddedToQueue, Actor: "devthejo"}, {Kind: RemovedFromQueue, Actor: "github-merge-queue", Reason: "merged"},
			},
		},
		"partial": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":140,"filteredCount":101,"nodes":[{"__typename":"AutoMergeDisabledEvent","actor":{"login":"someone"}}]}}}}}`,
			err:    "refusing a partial timeline",
		},
		"another type": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":3,"filteredCount":1,"nodes":[{"__typename":"HeadRefForcePushedEvent"}]}}}}}`,
			err:    `item 0 is a "HeadRefForcePushedEvent"`,
		},
		"graphql error": {
			answer: `{"data":null,"errors":[{"message":"Resource not accessible by integration"}]}`,
			err:    "Resource not accessible by integration",
		},
		"no pull request": {
			answer: `{"data":{"repository":{"pullRequest":null}}}`,
			err:    "no such pull request",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var auth, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
				raw, _ := io.ReadAll(r.Body)
				body = string(raw)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()
			c := &restClient{api: srv.URL, graphql: srv.URL + "/graphql", repo: "SocialGouv/iterion", token: "job-token", botToken: "bot-token", http: srv.Client()}
			got, err := c.AutoMergeHistory(context.Background(), 8001)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("history = %+v, want %+v", got, tc.want)
			}
			if auth != "Bearer job-token" {
				t.Errorf("Authorization = %q, want the job's token", auth)
			}
			for _, want := range []string{"filteredCount", "AUTO_MERGE_ENABLED_EVENT", "ADDED_TO_MERGE_QUEUE_EVENT", "REMOVED_FROM_MERGE_QUEUE_EVENT", "AUTO_MERGE_DISABLED_EVENT", `"owner":"SocialGouv"`, `"name":"iterion"`, `"number":8001`} {
				if !strings.Contains(body, want) {
					t.Errorf("the query lacks %s:\n%s", want, body)
				}
			}
		})
	}
}

// Reopenings reads the dated reopened events of a pull request's timeline,
// whole or not at all.
func TestReopeningsReadsTheTimeline(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for name, tc := range map[string]struct {
		answer string
		want   []time.Time
		err    string
	}{
		"reopened twice": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"filteredCount":2,"nodes":[{"__typename":"ReopenedEvent","createdAt":"2026-12-02T10:00:00Z"},{"__typename":"ReopenedEvent","createdAt":"2026-12-02T11:30:00Z"}]}}}}}`,
			want:   []time.Time{at("2026-12-02T10:00:00Z"), at("2026-12-02T11:30:00Z")},
		},
		"never reopened": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"filteredCount":0,"nodes":[]}}}}}`,
		},
		"partial": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"filteredCount":101,"nodes":[{"__typename":"ReopenedEvent","createdAt":"2026-12-02T10:00:00Z"}]}}}}}`,
			err:    "refusing a partial timeline",
		},
		"another type": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"filteredCount":1,"nodes":[{"__typename":"ClosedEvent","createdAt":"2026-12-02T10:00:00Z"}]}}}}}`,
			err:    `item 0 is a "ClosedEvent"`,
		},
		"undated": {
			answer: `{"data":{"repository":{"pullRequest":{"timelineItems":{"filteredCount":1,"nodes":[{"__typename":"ReopenedEvent"}]}}}}}`,
			err:    "not a dated ReopenedEvent",
		},
		"no pull request": {
			answer: `{"data":{"repository":{"pullRequest":null}}}`,
			err:    "no such pull request",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body = string(raw)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()
			c := &restClient{api: srv.URL, graphql: srv.URL + "/graphql", repo: "SocialGouv/iterion", token: "job-token", botToken: "bot-token", http: srv.Client()}
			got, err := c.Reopenings(context.Background(), 8001)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(got, tc.want, time.Time.Equal) {
				t.Fatalf("reopenings = %v, want %v", got, tc.want)
			}
			for _, want := range []string{"filteredCount", "REOPENED_EVENT", `"number":8001`} {
				if !strings.Contains(body, want) {
					t.Errorf("the query lacks %s:\n%s", want, body)
				}
			}
		})
	}
}

// A comment's time is read from the REST answer's created_at.
func TestCommentsReadTheirTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"body":"x","user":{"login":"someone"},"created_at":"2026-12-02T14:05:00Z"}]`))
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, graphql: srv.URL + "/graphql", repo: "SocialGouv/iterion", token: "job-token", botToken: "bot-token", http: srv.Client()}
	got, err := c.Comments(context.Background(), 8001)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 2, 14, 5, 0, 0, time.UTC); len(got) != 1 || !got[0].CreatedAt.Equal(want) {
		t.Fatalf("comments = %+v, want one created at %v", got, want)
	}
}

// Auto-merge is armed under the bot token with the squash method: without a
// merge queue GitHub falls back to the merge method, which a squash-only
// ruleset refuses, and under a queue the method is neutral.
func TestEnableAutoMergeArmsASquash(t *testing.T) {
	var auth string
	var req struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"enablePullRequestAutoMerge":{"clientMutationId":null}}}`))
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, graphql: srv.URL + "/graphql", repo: "SocialGouv/iterion", token: "job-token", botToken: "bot-token", http: srv.Client()}
	if err := c.EnableAutoMerge(context.Background(), PullRequest{Number: 8001, NodeID: "PR_node"}); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer bot-token" {
		t.Errorf("Authorization = %q, want the bot token", auth)
	}
	if !strings.Contains(req.Query, "enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: SQUASH})") {
		t.Errorf("the mutation does not arm a squash:\n%s", req.Query)
	}
	if req.Variables["id"] != "PR_node" {
		t.Errorf("variables = %v, want the pull request's node id", req.Variables)
	}
}

// The open pull requests are read with their head's branch and repository,
// the two facts that make one main-watch's own; a deleted head repository is
// nil, never this repository.
func TestOpenPullRequestsReadsTheHeadRepository(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Path+"?"+r.URL.Query().Encode())
		_, _ = w.Write([]byte(`[{"number":8001,"state":"open","head":{"ref":"main-watch/quarantine-run-1","repo":{"full_name":"SocialGouv/iterion"}}},{"number":8002,"state":"open","head":{"ref":"main-watch/quarantine-run-2","repo":null}}]`))
	}))
	defer srv.Close()
	c := &restClient{api: srv.URL, repo: "SocialGouv/iterion", http: srv.Client()}
	prs, err := c.OpenPullRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/repos/SocialGouv/iterion/pulls?page=1&per_page=100&state=open"}; !slices.Equal(queries, want) {
		t.Fatalf("queries = %q, want %q", queries, want)
	}
	if len(prs) != 2 || prs[0].Head.Ref != "main-watch/quarantine-run-1" || prs[0].Head.Repo == nil || prs[0].Head.Repo.FullName != "SocialGouv/iterion" || prs[1].Head.Repo != nil {
		t.Fatalf("pull requests = %+v", prs)
	}
}
