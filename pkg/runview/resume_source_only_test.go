package runview

import (
	"context"
	"strings"
	"testing"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A source with no path resumes as it launches (#3924): a cloud launch may
// send its source alone, and the run then records no path. The preflight and
// Resume's own guard accept it, and the service submits the resume on that
// source. A resume with neither a path, a source nor a frozen program is
// still refused by both. Red when either guard asks for a path again.
func TestResume_ASourceWithNoPathResumesAsItLaunches(t *testing.T) {
	st, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	source := "workflow w:\n  entry: done\n  sandbox: none\n  worktree: none\n"
	_, cs, _, err := compileForLaunch("", source, "", "", t.TempDir(), store.RunTrustDefault)
	if err != nil {
		t.Fatalf("compile the source: %v", err)
	}
	if err := st.SaveRun(ctx, &store.Run{
		FormatVersion: store.RunFormatVersion, ID: "run-source-only", WorkflowName: "w", WorkflowHash: cs.Hash,
		FilePath: "", WorkflowSource: source, Status: store.RunStatusFailedResumable,
	}); err != nil {
		t.Fatal(err)
	}
	pub := &capturingPublisher{}
	svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithStore(st), WithLaunchPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}
	spec := ResumeSpec{RunID: "run-source-only", Source: source}
	if err := svc.PreflightResume(ctx, spec); err != nil {
		t.Fatalf("the preflight refuses a resume on a source with no path: %v", err)
	}
	if _, err := svc.Resume(ctx, spec); err != nil {
		t.Fatalf("Resume refuses a source with no path: %v", err)
	}
	if pub.resumeCalls != 1 || pub.spec.Source != source {
		t.Fatalf("the service submitted %d resume(s) (source %q), want one on the source", pub.resumeCalls, pub.spec.Source)
	}

	neither := ResumeSpec{RunID: "run-source-only"}
	if err := svc.PreflightResume(ctx, neither); err == nil || !strings.Contains(err.Error(), "file_path or source is required") {
		t.Fatalf("the preflight of a resume with neither path nor source = %v, want it refused", err)
	}
	if _, err := svc.Resume(ctx, neither); err == nil || !strings.Contains(err.Error(), "file_path or source is required") {
		t.Fatalf("Resume with neither path nor source = %v, want it refused", err)
	}
}
