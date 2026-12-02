package runner

import (
	"context"
	"errors"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/envtrust"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The production incident this file guards: a bot pushed as a platform
// override used builtins the runner's evaluator did not have. It COMPILED
// (a function call parses generically), then died at its first evaluation,
// and the auto-resume looped on a verdict that could never change.
//
// The runner now reads the bundle's declared engine floor before any node
// executes, and refuses terminally.

// bundleRequiring writes a minimal bundle dir whose manifest carries the
// given `requires:` block (empty = none) and opens it.
func bundleRequiring(t *testing.T, requires string) *bundle.Bundle {
	t.Helper()
	dir := t.TempDir()
	manifest := "name: probe\nversion: 1.6.0\n"
	if requires != "" {
		manifest += "requires:\n  iterion: \"" + requires + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(dir, bundle.MainBotFile), []byte("workflow main:\n  entry: done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, bundle.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.OpenDir(dir)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	return b
}

// pinEngineBuild pins the build the guard compares against. `go test`
// binaries carry appinfo.Version = "dev", which is deliberately unorderable,
// so without this the guard would be permanently inconclusive under test.
func pinEngineBuild(t *testing.T, v string) {
	t.Helper()
	prev := engineBuild
	engineBuild = func() string { return v }
	t.Cleanup(func() { engineBuild = prev })
}

func requirementRun(t *testing.T, id string) store.RunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), id, "main", nil); err != nil {
		t.Fatal(err)
	}
	return st
}

// A bundle whose manifest names an engine floor above this build is refused
// before any node executes, with the typed TERMINAL verdict on the run — not
// a generic execution failure a redelivery would replay.
func TestGuardEngineRequirement_RefusesABundleRequiringANewerEngine(t *testing.T) {
	pinEngineBuild(t, "v3.112.7+abc123def456")
	st := requirementRun(t, "run-req")
	ctx := context.Background()
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	msg := &queue.RunMessage{RunID: "run-req", WorkflowName: "main", BotID: "needy"}

	err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
	if !errors.Is(err, ErrBotRequiresNewerEngine) {
		t.Fatalf("guard err = %v, want ErrBotRequiresNewerEngine", err)
	}
	if !strings.Contains(err.Error(), ">= 3.112.14") || !strings.Contains(err.Error(), "3.112.7") {
		t.Fatalf("err = %q, want both the floor and the running build named", err)
	}

	run, _ := st.LoadRun(ctx, "run-req")
	if run.Status != store.RunStatusFailed {
		t.Fatalf("status = %q, want failed (NOT failed_resumable: an automatic resume re-queues onto the same fleet and re-reads the same manifest)", run.Status)
	}
	if run.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("failure code = %q, want BOT_REQUIRES_NEWER_ENGINE", run.FailureCode)
	}
	if !strings.Contains(run.Error, ">= 3.112.14") {
		t.Fatalf("final error = %q, want the floor it could not meet named", run.Error)
	}
	evs, _ := st.LoadEvents(ctx, "run-req")
	var found bool
	for _, ev := range evs {
		if ev.Type == store.EventRunFailed && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) {
			found = true
			if ev.Data["runner_version"] == nil || ev.Data["required"] != ">= 3.112.14" {
				t.Fatalf("run_failed must name the build and the requirement: %v", ev.Data)
			}
		}
	}
	if !found {
		t.Fatal("no run_failed {code: BOT_REQUIRES_NEWER_ENGINE}: the refusal is not readable from the run")
	}
}

// The negative case, without which the guard above proves nothing: a bundle
// whose requirement this build MEETS, and one that declares none, both reach
// the engine untouched. A guard that refuses everything is not a guard.
func TestGuardEngineRequirement_AdmitsWhatThisBuildCanRun(t *testing.T) {
	pinEngineBuild(t, "v3.112.14")
	for _, tc := range []struct{ name, requires string }{
		{"requirement met exactly", ">= 3.112.14"},
		{"requirement met with room", ">= 3.100.0"},
		{"no requirement at all", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := requirementRun(t, "run-ok")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-ok", WorkflowName: "main", BotID: "modest"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, tc.requires)); err != nil {
				t.Fatalf("guard refused a bundle this build can run: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-ok")
			if run.Status == store.RunStatusFailed {
				t.Fatalf("run was failed although %s", tc.name)
			}
		})
	}
}

// A cloud runner whose build carries no orderable version — a prerelease
// image, a `dev` build — cannot hold a declared floor against itself. Passing
// would silently disable every `requires.iterion` on that fleet, so the run is
// refused with the same terminal verdict and acked delivery as a build below
// the floor, and the refusal names the build and the floor.
func TestGuardEngineRequirement_RefusesAFlooredBundleOnAnUnorderableBuild(t *testing.T) {
	for _, build := range []string{"8.0.0-rc.1", "v8.0.0-rc.1+abc123def456", "dev", "vdev+docker-compose"} {
		t.Run(build, func(t *testing.T) {
			pinEngineBuild(t, build)
			t.Setenv(AllowUnorderedBuildEnv, "")
			st := requirementRun(t, "run-unordered")
			ctx := context.Background()
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-unordered", WorkflowName: "main", BotID: "needy"}

			err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("guard err = %v, want ErrEngineBuildUnorderable: an unorderable build ran a floored bundle unchecked", err)
			}
			if !errors.Is(err, ErrBotRequiresNewerEngine) {
				t.Fatalf("guard err = %v does not wrap ErrBotRequiresNewerEngine: the delivery would not be acked as the deterministic refusal it is", err)
			}
			if got := classifyExecResult(err, "r1"); got.action != actionAck || got.finalStatus != "bot_requires_newer_engine" {
				t.Fatalf("classified as %s/%v, want bot_requires_newer_engine/ack", got.finalStatus, got.action)
			}
			if !strings.Contains(err.Error(), ">= 3.112.14") || !strings.Contains(err.Error(), build) {
				t.Fatalf("err = %q, want both the floor and the running build named", err)
			}

			run, _ := st.LoadRun(ctx, "run-unordered")
			if run.Status != store.RunStatusFailed || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("run = %s/%s, want failed/BOT_REQUIRES_NEWER_ENGINE", run.Status, run.FailureCode)
			}
			// The run_failed hint is checked before run.Error, which embeds that
			// hint: a hint missing the escape hatch fails on the hint itself.
			evs, _ := st.LoadEvents(ctx, "run-unordered")
			var found bool
			for _, ev := range evs {
				if ev.Type == store.EventRunFailed && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) {
					found = true
					if ev.Data["runner_version"] != build || ev.Data["required"] != ">= 3.112.14" || ev.Data["build_orderable"] != false {
						t.Fatalf("run_failed must name the build, the requirement and that the build is unorderable: %v", ev.Data)
					}
					if hint, _ := ev.Data["hint"].(string); !strings.Contains(hint, AllowUnorderedBuildEnv) {
						t.Fatalf("run_failed hint = %q, want the escape hatch named", hint)
					}
				}
			}
			if !found {
				t.Fatal("no run_failed {code: BOT_REQUIRES_NEWER_ENGINE}: the refusal is not readable from the run")
			}
			if !strings.Contains(run.Error, AllowUnorderedBuildEnv) {
				t.Fatalf("final error = %q, want the escape hatch named for an operator on a dev runner", run.Error)
			}
		})
	}
}

// An unorderable build only matters when there is a floor to hold: a bundle
// that declares none, and a run with no bundle, still run on a prerelease or
// dev runner.
func TestGuardEngineRequirement_UnorderableBuildRunsWhatDeclaresNoFloor(t *testing.T) {
	for _, build := range []string{"8.0.0-rc.1", "dev"} {
		t.Run(build, func(t *testing.T) {
			pinEngineBuild(t, build)
			t.Setenv(AllowUnorderedBuildEnv, "")
			st := requirementRun(t, "run-nofloor")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-nofloor", WorkflowName: "main", BotID: "modest"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, "")); err != nil {
				t.Fatalf("guard refused a bundle declaring no floor: %v", err)
			}
			if err := r.guardEngineRequirement(context.Background(), msg, nil); err != nil {
				t.Fatalf("guard refused a run with no bundle: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-nofloor")
			if run.Status == store.RunStatusFailed {
				t.Fatal("run was failed although its bundle declares no floor")
			}
		})
	}
}

// The escape hatch: an explicit developer runner sets AllowUnorderedBuildEnv,
// and a floored bundle then proceeds — with a warning naming the unchecked
// floor and the variable that let it through, never in silence.
func TestGuardEngineRequirement_EscapeHatchLetsAnUnorderableBuildProceedWithAWarning(t *testing.T) {
	for _, value := range []string{"1", "true"} {
		t.Run(value, func(t *testing.T) {
			pinEngineBuild(t, "dev")
			t.Setenv(AllowUnorderedBuildEnv, value)
			var logged strings.Builder
			st := requirementRun(t, "run-dev")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelWarn, &logged)}}
			msg := &queue.RunMessage{RunID: "run-dev", WorkflowName: "main", BotID: "needy"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, ">= 3.112.14")); err != nil {
				t.Fatalf("the escape hatch is set and the run was refused: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-dev")
			if run.Status == store.RunStatusFailed {
				t.Fatal("the escape hatch is set and the run was failed")
			}
			if !strings.Contains(logged.String(), "3.112.14") || !strings.Contains(logged.String(), AllowUnorderedBuildEnv) {
				t.Fatalf("the unchecked requirement left no trace naming the floor and the hatch: %q", logged.String())
			}
		})
	}
}

// The hatch closes on anything but a true boolean: "0" and "false" keep the
// refusal, and a value that is not a boolean is reported in the refusal
// rather than read as a silent no.
func TestGuardEngineRequirement_EscapeHatchStaysClosedOnAnythingButTrue(t *testing.T) {
	for _, value := range []string{"0", "false", "yes"} {
		t.Run(value, func(t *testing.T) {
			pinEngineBuild(t, "dev")
			t.Setenv(AllowUnorderedBuildEnv, value)
			st := requirementRun(t, "run-closed")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-closed", WorkflowName: "main", BotID: "needy"}
			err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("%s=%q: guard err = %v, want ErrEngineBuildUnorderable", AllowUnorderedBuildEnv, value, err)
			}
			if value == "yes" && !strings.Contains(err.Error(), "is not a boolean") {
				t.Fatalf("err = %q, want the malformed hatch value reported", err)
			}
		})
	}
}

// The hatch is a process variable on the runner pod: operator-grade, so a
// bot's stored variable and a project dotenv file can never open it.
func TestAllowUnorderedBuildEnvIsOperatorGrade(t *testing.T) {
	if !envtrust.InfraGradeName(AllowUnorderedBuildEnv) {
		t.Fatalf("%s is not operator-grade in internal/envtrust: a stored bot variable could lift the engine-floor refusal", AllowUnorderedBuildEnv)
	}
	if !envtrust.OperatorGradeRefused(AllowUnorderedBuildEnv) {
		t.Fatalf("%s is not refused to a project dotenv file: a repository could lift the engine-floor refusal", AllowUnorderedBuildEnv)
	}
}

// A refused RESUME on an unorderable build is not a terminal failure: the
// guard leaves it queued for the release, which puts the run back where it
// came from with the unorderable cause in its error (and, back to
// failed_resumable, the BOT_REQUIRES_NEWER_ENGINE code), as it does for a
// build below the floor.
func TestGuardEngineRequirement_UnorderableBuildReleasesARefusedResume(t *testing.T) {
	for _, from := range []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman} {
		t.Run(string(from), func(t *testing.T) {
			pinEngineBuild(t, "v8.0.0-rc.1+abc123def456")
			t.Setenv(AllowUnorderedBuildEnv, "")
			ctx := store.WithIdentity(context.Background(), "team-1", "u1")
			st, msg := queuedResume(t, from, from)
			msg.BotID = "needy"
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}

			err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("guard err = %v, want ErrEngineBuildUnorderable", err)
			}
			if run, _ := st.LoadRun(ctx, msg.RunID); run.Status != store.RunStatusQueued {
				t.Fatalf("the guard moved a resume to %s before the release", run.Status)
			}
			if n := runFailedEvents(t, st, msg.RunID); n != 0 {
				t.Fatalf("the guard announced %d failure(s) for a resume left to the release", n)
			}
			if got := r.releaseRefusedResume(msg, err, iterlog.Nop()); got != from {
				t.Fatalf("released to %q, want %q", got, from)
			}
			run, _ := st.LoadRun(ctx, msg.RunID)
			if !strings.Contains(run.Error, "no orderable version") {
				t.Fatalf("released run error = %q, want the unorderable build named", run.Error)
			}
			if from == store.RunStatusFailedResumable && run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("released failure code = %q, want BOT_REQUIRES_NEWER_ENGINE", run.FailureCode)
			}
			r.recordDeliveryEnd(msg, err, classifyExecResult(err, msg.RunID).finalStatus, from)
			evs, _ := st.LoadEvents(ctx, msg.RunID)
			var skipped bool
			for _, ev := range evs {
				skipped = skipped || (ev.Type == store.EventRunRetrySkipped && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) && ev.Data["status"] == string(from))
			}
			if !skipped {
				t.Fatalf("no run_retry_skipped {code: BOT_REQUIRES_NEWER_ENGINE, status: %s} on the released resume: %v", from, evs)
			}
		})
	}
}

// A nil bundle (a loose .bot, an unresolvable bot id) has no manifest and no
// requirement — the guard must not invent one.
func TestGuardEngineRequirement_NoBundleIsNoRequirement(t *testing.T) {
	pinEngineBuild(t, "v3.112.7")
	st := requirementRun(t, "run-none")
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	if err := r.guardEngineRequirement(context.Background(), &queue.RunMessage{RunID: "run-none"}, nil); err != nil {
		t.Fatalf("guard err = %v on a run with no bundle", err)
	}
}

// The WIRING, without which every test above certifies a helper nobody calls:
// executeRun, handed a message whose stored bundle names a newer engine,
// refuses before the engine runs and returns the typed error.
func TestExecuteRun_GuardsTheEngineRequirement(t *testing.T) {
	pinEngineBuild(t, "v3.112.7+abc123def456")
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, "run-wire", "main", nil); err != nil {
		t.Fatal(err)
	}
	mem := botsource.NewMemoryStore()
	created, err := mem.Create(store.WithTenant(ctx, botsource.PlatformTenantID), botsource.BotSource{
		TenantID: botsource.PlatformTenantID,
		Slug:     "needy",
		Files: map[string]string{
			botsource.MainBotFile: "workflow main:\n  entry: done\n",
			"manifest.yaml":       "name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n",
		},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	const src = "workflow main:\n  entry: a\n  a -> done\nagent a:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n  system: sys\nprompt sys:\n  hi\n"
	pr := parsertest.Parse("main.bot", src)
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, BotSources: mem, WorkDir: t.TempDir(), Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	msg := &queue.RunMessage{
		RunID: "run-wire", WorkflowName: "main", BotID: "needy", IRCompiled: body,
		BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: created.Version},
	}
	execErr := r.executeRun(ctx, msg, nil, nil)
	if !errors.Is(execErr, ErrBotRequiresNewerEngine) {
		t.Fatalf("executeRun err = %v, want ErrBotRequiresNewerEngine — the guard is not on the path a run takes", execErr)
	}
	run, _ := st.LoadRun(ctx, "run-wire")
	if run.Status != store.RunStatusFailed || run.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("run = %s/%s, want failed/BOT_REQUIRES_NEWER_ENGINE written before the return", run.Status, run.FailureCode)
	}
}

// The delivery decision: acked, never naked. A redelivery reaches the same
// image and the same arithmetic — that loop is the incident.
func TestClassifyExecResult_BotRequiresNewerEngineIsAcked(t *testing.T) {
	got := classifyExecResult(errors.New("runner: "+ErrBotRequiresNewerEngine.Error()), "r1")
	if got.action == actionAck && got.finalStatus == "bot_requires_newer_engine" {
		t.Fatal("classifyExecResult matched on the error TEXT — it must match the sentinel, or a reworded message silently re-opens the redelivery loop")
	}
	wrapped := errors.New("wrapped")
	got = classifyExecResult(errors.Join(ErrBotRequiresNewerEngine, wrapped), "r1")
	if got.action != actionAck || got.finalStatus != "bot_requires_newer_engine" {
		t.Fatalf("classified as %s/%v, want bot_requires_newer_engine/ack", got.finalStatus, got.action)
	}
}
