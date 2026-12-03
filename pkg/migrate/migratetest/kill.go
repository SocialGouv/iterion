package migratetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// The helper process reads its instructions from these variables. They
// carry no iterion prefix: they are test plumbing, never configuration.
const (
	helperRoleEnv    = "MIGRATETEST_HELPER_ROLE"
	helperLocatorEnv = "MIGRATETEST_HELPER_LOCATOR"
	helperMarkerEnv  = "MIGRATETEST_HELPER_MARKER"
	helperRoleApply  = "apply-then-pause"
)

// killStepPause is the number of records the helper changes before it
// pauses to be killed.
const killStepPause = 2

// killWait bounds the wait for the helper to reach its pause.
const killWait = 2 * time.Minute

// KillMidApply is the resumability witness: a helper process (this test
// binary re-run on helperTest, which calls HelperProcess) applies the
// fixture step, pauses after killStepPause records, and is killed with
// SIGKILL. The ledger then records an interrupted apply over partly
// migrated records; a plain apply refuses it, --resume finishes it, and a
// further apply is a recorded no-op.
func KillMidApply(t *testing.T, b Backend, helperTest string) {
	env := b.New(t)
	ids := []string{"r1", "r2", "r3", "r4", "r5"}
	Seed(t, env, ids...)
	step := &RecordsStep{StepID: stepID, Records: env.Records}
	ctx := context.Background()
	if _, err := mustRunner(t, env, migrate.NewCapabilities(), step).Census(ctx, nil); err != nil {
		t.Fatalf("census: %v", err)
	}

	marker := filepath.Join(t.TempDir(), "paused")
	cmd := exec.Command(os.Args[0], "-test.run=^"+helperTest+"$", "-test.count=1", "-test.timeout=5m")
	cmd.Env = append(os.Environ(),
		helperRoleEnv+"="+helperRoleApply,
		helperLocatorEnv+"="+env.Locator,
		helperMarkerEnv+"="+marker,
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	deadline := time.Now().Add(killWait)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("helper exited before pausing (%v):\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			err := <-exited
			exited <- err
			t.Fatalf("helper did not pause within %s (%v):\n%s", killWait, err, out.String())
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	waitErr := <-exited
	exited <- waitErr
	if runtime.GOOS != "windows" && cmd.ProcessState.String() != "signal: killed" {
		t.Fatalf("helper ended %q (%v), want killed by SIGKILL:\n%s", cmd.ProcessState, waitErr, out.String())
	}

	// The ledger is consistent with the kill: the apply is recorded as
	// started, never finished, over exactly the records it reached.
	e := mustEntry(t, env.Ledger, stepID)
	if e.State != migrate.StateApplying || e.Apply == nil || e.Apply.Expected != int64(len(ids)) || !e.Apply.FinishedAt.IsZero() {
		t.Fatalf("ledger after the kill = %s, want applying, %d expected, unfinished", canon(t, e), len(ids))
	}
	if fmt.Sprint(kinds(e)) != "[census apply-start]" {
		t.Fatalf("history after the kill = %v, want [census apply-start]", kinds(e))
	}
	moved := 0
	for _, v := range Versions(t, env) {
		if v == 2 {
			moved++
		}
	}
	if moved != killStepPause {
		t.Fatalf("%d records migrated before the kill, want %d", moved, killStepPause)
	}

	r := mustRunner(t, env, migrate.NewCapabilities(), step)
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrInterrupted) {
		t.Fatalf("apply after the kill: err = %v, want ErrInterrupted", err)
	}
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil {
		t.Fatalf("resume after the kill: %v", err)
	}
	if reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != int64(len(ids)-killStepPause) {
		t.Fatalf("resume report = %+v, want applied with %d changed", reps[0], len(ids)-killStepPause)
	}
	for id, v := range Versions(t, env) {
		if v != 2 {
			t.Fatalf("record %s at v%d after the resume, want v2", id, v)
		}
	}
	e = mustEntry(t, env.Ledger, stepID)
	if e.State != migrate.StateApplied || e.Verify == nil || e.Verify.Remaining != 0 || e.Apply.FinishedAt.IsZero() ||
		fmt.Sprint(kinds(e)) != "[census apply-start resume apply-done]" {
		t.Fatalf("ledger after the resume = %s, want applied, verify 0, history [census apply-start resume apply-done]", canon(t, e))
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeNoop {
		t.Fatalf("apply after the resume: %+v %v, want a recorded noop", reps, err)
	}
}

// HelperProcess is the body of the test KillMidApply re-runs. Outside a
// KillMidApply child it skips.
func HelperProcess(t *testing.T, b Backend) {
	if os.Getenv(helperRoleEnv) != helperRoleApply {
		t.Skip("runs only as the child of KillMidApply")
	}
	ctx := context.Background()
	env, release, err := b.Reopen(ctx, os.Getenv(helperLocatorEnv))
	if err != nil {
		t.Fatalf("reopen the store: %v", err)
	}
	defer release()
	marker := os.Getenv(helperMarkerEnv)
	step := &RecordsStep{StepID: stepID, Records: env.Records, PauseAfter: killStepPause, Paused: func() {
		if err := os.WriteFile(marker, []byte("paused\n"), 0o600); err != nil {
			t.Errorf("write the pause marker: %v", err)
		}
	}}
	r := mustRunner(t, env, migrate.NewCapabilities(), step)
	_, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	t.Fatalf("the helper apply returned instead of pausing for the kill: %v", err)
}
