package runview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A resume hands its executor no launch vars. The run's forge publish grant
// is replayed from the record this spec already reads its sandbox, its tier
// and its overrides from: the guard is built with the executor, and it serves
// the bearer to a tool process only from the executor's own vars. An input of
// the workflow's own is not replayed — the engine re-resolves it.
func TestResumeExecutorSpec_CarriesTheRunsRecordedGrant(t *testing.T) {
	svc := &Service{}
	run := &store.Run{ID: "run-granted", Inputs: map[string]any{
		store.ForgePublishTokenVar: "tok-recorded",
		store.ForgePublishURLVar:   "https://iterion.example/api/v1/forge/publish-review",
		"pr_url":                   "https://github.com/org/repo/pull/7",
	}}

	spec := svc.resumeExecutorSpec(nil, run, iterlog.Nop(), "")

	if got := spec.Vars[store.ForgePublishTokenVar]; got != "tok-recorded" {
		t.Errorf("the resumed executor's %s = %q, want the run's recorded bearer: a publish node reads an empty one and posts no gate status", store.ForgePublishTokenVar, got)
	}
	if got := spec.Vars[store.ForgePublishURLVar]; got != "https://iterion.example/api/v1/forge/publish-review" {
		t.Errorf("the resumed executor's %s = %q, want the recorded endpoint, which scopes the bearer", store.ForgePublishURLVar, got)
	}
	if got, replays := spec.Vars["pr_url"]; replays {
		t.Errorf("the resumed executor's pr_url = %q: an input of the workflow's own is the engine's to re-resolve", got)
	}
}

// A run that holds no grant — a local run, an untrusted launch — and the
// absence of a record give the resumed executor no vars at all.
func TestResumeExecutorSpec_NoVarsWithoutARecordedGrant(t *testing.T) {
	svc := &Service{}

	ungranted := &store.Run{ID: "run-local", Inputs: map[string]any{"pr_url": "https://github.com/org/repo/pull/7"}}
	if got := svc.resumeExecutorSpec(nil, ungranted, iterlog.Nop(), "").Vars; got != nil {
		t.Errorf("the resumed executor of a run without a grant carries vars %v, want none", got)
	}
	if got := svc.resumeExecutorSpec(nil, nil, iterlog.Nop(), "").Vars; got != nil {
		t.Errorf("the resumed executor of a run without a record carries vars %v, want none", got)
	}
}

// The studio's resume builds the executor from this spec, then seeds it with
// the run's stored inputs (Service.Resume). The guard masks a server-minted
// var from the launch vars it is BUILT with: seeded afterwards with the raw
// bearer and built with none, the executor inlines the grant on the tool
// process's command line, where any co-resident process reads it. With the
// grant replayed, the bearer reaches the tool by environment and the command
// line carries a reference.
func TestAResumedServiceExecutorCarriesTheGrantByEnvironmentOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	const token = "tok-recorded-3909-service"
	tokenTxt := filepath.Join(t.TempDir(), "token.txt")
	// `$$` is the pid of the bash the executor starts, whose argv holds the
	// resolved command.
	cmdlineBin := filepath.Join(t.TempDir(), "cmdline.bin")
	source := "dsl: 2\n\n" +
		"vars:\n" +
		"  forge_publish_url: string = \"\"\n" +
		"  forge_publish_token: string = \"\"\n\n" +
		"schema out:\n" +
		"  ok: bool\n\n" +
		"tool publish:\n" +
		"  command: `cat /proc/$$/cmdline > " + cmdlineBin + "; printf %s {{vars.forge_publish_token}} > " + tokenTxt + "`\n" +
		"  output: out\n\n" +
		"workflow resumed:\n" +
		"  entry: publish\n" +
		"  publish -> done\n"
	cr := ir.Compile(parsertest.Parse("resumed.bot", source).File)
	for _, d := range cr.Diagnostics {
		if d.Severity == ir.SeverityError {
			t.Fatalf("fixture does not compile: %v", d)
		}
	}
	run := &store.Run{ID: "run-service-grant", Inputs: map[string]any{
		store.ForgePublishTokenVar: token,
		store.ForgePublishURLVar:   "https://iterion.example/api/v1/forge/publish-review",
	}}

	storeDir := t.TempDir()
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: run.ID, Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRun(bound, run); err != nil {
		t.Fatal(err)
	}
	svc := &Service{store: st, storeDir: storeDir}
	spec := svc.resumeExecutorSpec(cr.Workflow, run, iterlog.Nop(), "")
	spec.Ctx = bound
	executor, err := BuildExecutor(spec)
	if err != nil {
		t.Fatalf("BuildExecutor: %v", err)
	}
	executor.SetLaunchVars(run.Inputs)
	if _, err := executor.Execute(bound, cr.Workflow.Nodes["publish"], nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	cmdline, err := os.ReadFile(cmdlineBin)
	if err != nil {
		t.Fatalf("the tool process did not run: %v", err)
	}
	if argv := strings.ReplaceAll(string(cmdline), "\x00", " "); strings.Contains(argv, token) {
		t.Errorf("the tool process's cmdline carries the grant: %q", argv)
	}
	got, err := os.ReadFile(tokenTxt)
	if err != nil {
		t.Fatalf("the tool process wrote no token file: %v", err)
	}
	if string(got) != token {
		t.Fatalf("the resumed tool process received %q (%d bytes), want the run's recorded grant", string(got), len(got))
	}
}
