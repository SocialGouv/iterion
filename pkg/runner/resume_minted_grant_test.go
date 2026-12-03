package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

const recordedGrantToken = "tok-recorded-3909-grant-of-the-run"

const publishEndpoint = "https://iterion.example/api/v1/forge/publish-review"

// recordedGrantedRun records a run as a launch that minted it a forge publish
// grant leaves it — the bearer, the endpoint it is presented to, and an input
// of the workflow's own — and returns the run's prepared context.
func recordedGrantedRun(t *testing.T, r *Runner, runID, token string) context.Context {
	t.Helper()
	ctx := preparedRunnerFixture(t, context.Background(), r, runID)
	run, err := r.cfg.Store.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("load the run the fixture created: %v", err)
	}
	run.Inputs = map[string]any{
		store.ForgePublishTokenVar: token,
		store.ForgePublishURLVar:   publishEndpoint,
		"pr_url":                   "https://github.com/org/repo/pull/7",
	}
	if err := r.cfg.Store.SaveRun(ctx, run); err != nil {
		t.Fatalf("record the granted run: %v", err)
	}
	return ctx
}

// A resume message carries no launch vars, and the run's forge publish grant
// is the one input the engine's own re-resolution cannot bring to a tool
// process: the executor's vars are where the guard reads the bearer. Read
// from the run's record, it reaches the tool process's environment and never
// its command line — the shape of a publish node that posts its gate status.
func TestAResumedDeliveryCarriesTheRunsRecordedGrantToItsTools(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	ctx := recordedGrantedRun(t, r, "run-resume-grant", recordedGrantToken)
	msg := &queue.RunMessage{RunID: "run-resume-grant", WorkflowName: "wf", Resume: &queue.ResumeSpec{}}
	dir := t.TempDir()

	exec, _, err := r.buildExecutor(ctx, msg, &ir.Workflow{}, dir, iterlog.Nop(), nil, &runSecretGuard{})
	if err != nil {
		t.Fatalf("buildExecutor: %v", err)
	}

	// `$$` is the pid of the bash the executor starts, whose argv holds the
	// resolved command. Absolute paths: the tool's working directory is the
	// runner's, not this test's.
	cmdlineBin := filepath.Join(dir, "cmdline.bin")
	tokenTxt := filepath.Join(dir, "token.txt")
	command := "cat /proc/$$/cmdline > " + cmdlineBin + "; printf '%s' {{vars.forge_publish_token}} > " + tokenTxt
	refs, err := ir.ParseRefs(command)
	if err != nil {
		t.Fatal(err)
	}
	node := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "publish"}, Command: command, CommandRefs: refs}
	if _, err := exec.Execute(ctx, node, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	cmdline, err := os.ReadFile(cmdlineBin)
	if err != nil {
		t.Fatalf("the tool process did not run: %v", err)
	}
	if argv := strings.ReplaceAll(string(cmdline), "\x00", " "); strings.Contains(argv, recordedGrantToken) {
		t.Errorf("the tool process's cmdline carries the grant: %q", argv)
	}
	got, err := os.ReadFile(tokenTxt)
	if err != nil {
		t.Fatalf("the tool process wrote no token file: %v", err)
	}
	if string(got) != recordedGrantToken {
		t.Fatalf("the resumed tool process received %q (%d bytes), want the run's recorded grant: the publish node reads an empty bearer and posts no gate status", string(got), len(got))
	}
}

// What the executor's vars hold, per delivery: a resume reads the minted
// launch vars from the run's record and nothing else; a launch reads its
// message only; what a message carries is never rewritten from the record; a
// resume of a run whose document does not exist yet carries none.
func TestExecutorVarsOfADelivery_CarryTheMintedGrantOfAResumeOnly(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}

	resume := func(t *testing.T) context.Context { return recordedGrantedRun(t, r, "run-resume", recordedGrantToken) }
	launch := func(t *testing.T) context.Context { return recordedGrantedRun(t, r, "run-launch", recordedGrantToken) }

	for _, tc := range []struct {
		name      string
		ctx       func(t *testing.T) context.Context
		msg       *queue.RunMessage
		wantToken string
		wantURL   string
	}{
		{
			name:      "a resume message, which carries no launch var",
			ctx:       resume,
			msg:       &queue.RunMessage{RunID: "run-resume", WorkflowName: "wf", Resume: &queue.ResumeSpec{}},
			wantToken: recordedGrantToken,
			wantURL:   publishEndpoint,
		},
		{
			name: "a resume message that carries its own grant keeps it",
			ctx:  resume,
			msg: &queue.RunMessage{RunID: "run-resume", WorkflowName: "wf", Resume: &queue.ResumeSpec{},
				Vars: map[string]any{store.ForgePublishTokenVar: "tok-of-the-message"}},
			wantToken: "tok-of-the-message",
			wantURL:   publishEndpoint,
		},
		{
			name: "a launch message reads no record",
			ctx:  launch,
			msg:  &queue.RunMessage{RunID: "run-launch", WorkflowName: "wf"},
		},
		{
			name: "a resume whose document does not exist yet",
			ctx:  func(t *testing.T) context.Context { return context.Background() },
			msg:  &queue.RunMessage{RunID: "run-without-document", WorkflowName: "wf", Resume: &queue.ResumeSpec{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, _, err := r.executorSpec(tc.ctx(t), tc.msg, &ir.Workflow{}, "", iterlog.Nop(), nil, nil)
			if err != nil {
				t.Fatalf("executorSpec: %v", err)
			}
			if got := spec.Vars[store.ForgePublishTokenVar]; got != tc.wantToken {
				t.Errorf("the executor's %s = %q, want %q", store.ForgePublishTokenVar, got, tc.wantToken)
			}
			if got := spec.Vars[store.ForgePublishURLVar]; got != tc.wantURL {
				t.Errorf("the executor's %s = %q, want %q", store.ForgePublishURLVar, got, tc.wantURL)
			}
			if got, replays := spec.Vars["pr_url"]; replays {
				t.Errorf("the executor's pr_url = %q: an input of the workflow's own is the engine's to re-resolve, never replayed here", got)
			}
		})
	}
}

// unreadableRunStore answers every read of a run with an error, as a store
// that is up but cannot serve does.
type unreadableRunStore struct {
	*store.FilesystemRunStore
}

func (s *unreadableRunStore) LoadRun(context.Context, string) (*store.Run, error) {
	return nil, errors.New("store: unavailable")
}

// ObserveRunDataHeader is a read too: the store that cannot serve answers it
// with the same error.
func (s *unreadableRunStore) ObserveRunDataHeader(context.Context, string) (store.RunDataHeader, error) {
	return store.RunDataHeader{}, errors.New("store: unavailable")
}

// A resume whose record cannot be read is refused: to run on would be a run
// that publishes no gate status and says nothing about it. A record that does
// not exist yet is the other case — a sub-bot child's executor is built before
// its document — and carries no grant.
func TestAResumeWhoseRecordCannotBeReadIsRefused(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	r := &Runner{cfg: Config{Store: &unreadableRunStore{st}, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: "run-unreadable", WorkflowName: "wf", Resume: &queue.ResumeSpec{}}

	_, _, err = r.executorSpec(context.Background(), msg, &ir.Workflow{}, "", iterlog.Nop(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "read the recorded launch vars of a resume") {
		t.Fatalf("executorSpec error = %v, want the refusal that names the read", err)
	}
}
