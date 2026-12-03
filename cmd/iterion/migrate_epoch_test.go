package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/preflight"
	"github.com/SocialGouv/iterion/pkg/store"
)

// `migrate epoch --census` on a v7.x store reports the census items — the
// human queue counted, a filesystem-less item named as not applying — in
// text and in --json, and writes nothing: no ledger file appears.
func TestMigrateEpochCensusReportsThePreflightAndWritesNothing(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, "waiting", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "waiting", store.RunStatusPausedWaitingHuman, ""); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	saved, savedJSON := migrateEpochOpts, jsonOutput
	t.Cleanup(func() { migrateEpochOpts, jsonOutput = saved, savedJSON })
	migrateEpochOpts.census, migrateEpochOpts.storeDir = true, root
	migrateEpochCmd.SetContext(ctx)

	jsonOutput = false
	text := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	for _, want := range []string{
		"census preflight",
		"human-queue",
		"status:paused_waiting_human=1 (1 named in --json)",
		"a filesystem store has no tenants",
		"fingerprint",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("migrate epoch --census printed %q, want %q in it", text, want)
		}
	}

	jsonOutput = true
	out := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	var res migrateEpochResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("migrate epoch --census --json printed %q: %v", out, err)
	}
	if res.Preflight == nil || res.Preflight.Fingerprint == "" {
		t.Fatalf("migrate epoch --census --json carries no preflight: %s", out)
	}
	var queue *migrate.ItemReport
	for i := range res.Preflight.Items {
		if res.Preflight.Items[i].ID == "human-queue" {
			queue = &res.Preflight.Items[i]
		}
	}
	if queue == nil || queue.Count != 1 || len(queue.Refs) != 1 || queue.Refs[0] != "waiting" {
		t.Fatalf("human-queue in --json = %+v, want the one waiting run named", queue)
	}
	again := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	if again != out {
		t.Fatalf("a second --census of the same store printed another report:\n first %s\nsecond %s", out, again)
	}
	if _, err := os.Stat(filepath.Join(root, migrate.FSLedgerFile)); !os.IsNotExist(err) {
		t.Fatalf("migrate epoch --census on a dormant epoch wrote the ledger (stat: %v)", err)
	}
}

// The census names the reads that count what its handle does not reach: each
// command runs as written in a shell and asks the server for the listing it
// names. The DLQ read is paged: its first page from cursor 0, the next one
// from the cursor the server answered, and a dedicated pool's with the pool
// in the query.
func TestMigrateEpochCensusOperatorReadsRunAsWritten(t *testing.T) {
	nextPage := strings.Replace(preflight.DLQReadCommand, "cursor=0'", "cursor=51'", 1)
	pool := strings.Replace(preflight.DLQReadCommand, "cursor=0'", "cursor=0"+strings.Replace(preflight.DLQPoolQuery, "<name>", "alpha", 1)+"'", 1)
	for _, tc := range []struct {
		line string
		want poolRequest
	}{
		{preflight.DLQReadCommand, poolRequest{"GET", "/api/admin/dlq", "limit=200&cursor=0", ""}},
		{nextPage, poolRequest{"GET", "/api/admin/dlq", "limit=200&cursor=51", ""}},
		{pool, poolRequest{"GET", "/api/admin/dlq", "limit=200&cursor=0&pool=alpha", ""}},
		{preflight.FleetReadCommand, poolRequest{"GET", "/api/admin/fleet", "", ""}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			args := shellWords(t, tc.line)
			if len(args) < 3 || args[0] != "iterion" || args[1] != "remote" {
				t.Fatalf("%q is not an `iterion remote` command", tc.line)
			}
			var got []poolRequest
			var err error
			switch args[2] {
			case "admin":
				got, _, err = runPoolAdmin(t, args[3:], http.StatusOK)
			case "api":
				got, err = runRemoteAPI(t, args[3:])
			default:
				t.Fatalf("%q: no test runner for `iterion remote %s`", tc.line, args[2])
			}
			if err != nil {
				t.Fatalf("%q refused its arguments: %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, []poolRequest{tc.want}) {
				t.Fatalf("%q sent %+v, want %+v", tc.line, got, tc.want)
			}
		})
	}
}

// shellWords splits a command line as a POSIX shell does for what the
// operator reads use: words split on blanks, a single-quoted span taken
// literally. A word a shell would treat otherwise — an unquoted & ; | < >
// or a double quote — fails the test, as the line would not run as written.
func shellWords(t *testing.T, line string) []string {
	t.Helper()
	var words []string
	var word strings.Builder
	inWord, quoted := false, false
	for _, r := range line {
		switch {
		case quoted && r == '\'':
			quoted = false
		case quoted:
			word.WriteRune(r)
		case r == '\'':
			quoted, inWord = true, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case strings.ContainsRune("&;|<>\"$`\\", r):
			t.Fatalf("%q: an unquoted %q does not run as written in a shell", line, r)
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quoted {
		t.Fatalf("%q: an unclosed quote", line)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// runRemoteAPI runs `iterion remote api` with args against a test server and
// returns the requests it sent.
func runRemoteAPI(t *testing.T, args []string) ([]poolRequest, error) {
	t.Helper()
	var mu sync.Mutex
	var requests []poolRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests = append(requests, poolRequest{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"members":[]}`))
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_REMOTE_URL", srv.URL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-census-token")
	t.Setenv("ITERION_REMOTE_TEAM", "test-team")
	previous, previousData := jsonOutput, remoteAPIData
	jsonOutput, remoteAPIData = true, ""
	t.Cleanup(func() { jsonOutput, remoteAPIData = previous, previousData })
	api := &cobra.Command{Use: remoteAPICmd.Use, Args: remoteAPICmd.Args, RunE: remoteAPICmd.RunE, SilenceUsage: true, SilenceErrors: true}
	api.SetArgs(args)
	api.SetOut(io.Discard)
	api.SetErr(io.Discard)
	var err error
	captureStdoutAllowingError(t, func() error { err = api.Execute(); return err })
	mu.Lock()
	defer mu.Unlock()
	return append([]poolRequest(nil), requests...), err
}
