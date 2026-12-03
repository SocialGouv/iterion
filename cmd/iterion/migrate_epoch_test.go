package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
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
