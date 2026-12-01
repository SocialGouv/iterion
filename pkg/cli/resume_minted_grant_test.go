package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A resumed CLI run reads its forge publish grant from its record. The guard
// that serves the bearer to a tool process's environment is built with the
// executor, so the grant has to be in the executor's launch vars at that
// moment: seeded afterwards with the run's other stored inputs, it arrives
// too late for the guard, and a publish node reads an empty bearer.
//
// Mutation: `Vars` back to nil in buildResumeExecutor — the tool process
// receives an empty bearer.
func TestAResumedCLIExecutorServesTheRunsRecordedGrantToItsTools(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	const token = "tok-recorded-3909-cli"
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
	storeDir := t.TempDir()
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	run := &store.Run{ID: "run-resumed-grant", Inputs: map[string]any{
		store.ForgePublishTokenVar: token,
		store.ForgePublishURLVar:   "https://iterion.example/api/v1/forge/publish-review",
	}}
	if err := st.SaveRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}

	ne, err := buildResumeExecutor(boundLegacySubbotFixture(t, t.Context(), run.ID), ResumeOptions{RunID: run.ID}, cr.Workflow, st, storeDir, nil, run, nil)
	if err != nil {
		t.Fatalf("buildResumeExecutor: %v", err)
	}
	e, ok := ne.(*model.ClawExecutor)
	if !ok {
		t.Fatalf("buildResumeExecutor returned %T, want *model.ClawExecutor", ne)
	}
	if _, err := e.Execute(t.Context(), cr.Workflow.Nodes["publish"], nil); err != nil {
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
