package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ErrBotRequiresNewerEngine marks a run whose bundle declares an engine floor
// (`requires.iterion`) this build is below. Deterministic for this pod AND for
// every other pod of the same image, so the delivery is acked, not naked: a
// redelivery reaches the same arithmetic, burns the delivery budget on it, and
// parks the run on the DLQ with the diagnosis overwritten by DLQ_PARKED.
//
// The shape it closes: a bot pushed as a platform override (or baked into a
// newer image than the runners run) used builtins the evaluator did not have.
// The workflow COMPILED — a function call parses generically — then failed at
// its first evaluation, seven pods in ten minutes.
var ErrBotRequiresNewerEngine = errors.New("the bot requires a newer iterion engine than this runner")

// ErrEngineBuildUnorderable marks a run refused because its bundle declares an
// engine floor and this runner's build carries no orderable version (a `dev`
// build, a prerelease such as 8.0.0-rc.1, a fork's naming scheme), so the
// floor cannot be held against it. It wraps ErrBotRequiresNewerEngine: the
// cure is the same (a build the floor can be checked against), and so is the
// delivery decision — every pod of the image reaches the same verdict, so the
// message is acked with the same terminal BOT_REQUIRES_NEWER_ENGINE code.
var ErrEngineBuildUnorderable = fmt.Errorf("%w: its build carries no orderable version, so the floor cannot be checked", ErrBotRequiresNewerEngine)

// AllowUnorderedBuildEnv is the one escape hatch from ErrEngineBuildUnorderable:
// set to a true boolean ("1", "true") on an explicit developer runner, it lets
// a floored bundle run on an unorderable build with a warning instead of a
// refusal. A process variable, operator-grade through envtrust's ITERION_RUNNER_
// prefix: neither a bot's stored variable nor a project dotenv file can set it.
const AllowUnorderedBuildEnv = "ITERION_RUNNER_ALLOW_UNORDERED_BUILD"

// engineBuild names the build a bundle's requirement is held against. A var so
// a test can pin it: `go test` binaries carry appinfo.Version = "dev", which is
// deliberately unorderable, so the guard would otherwise be refusing every
// floored bundle under test for a reason no assertion meant to exercise.
var engineBuild = appinfo.FullVersion

// allowUnorderedBuild reads AllowUnorderedBuildEnv. Unset or empty is false; a
// value that is not a boolean is an error the refusal reports, never a silent
// false an operator would read as the hatch being ignored.
func allowUnorderedBuild() (bool, error) {
	raw := strings.TrimSpace(os.Getenv(AllowUnorderedBuildEnv))
	if raw == "" {
		return false, nil
	}
	allowed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s=%q is not a boolean, so the escape hatch stays closed", AllowUnorderedBuildEnv, raw)
	}
	return allowed, nil
}

// guardEngineRequirement is the ONE point every bundle a run executes with
// passes through — stored (a `bot_bundle` ref rebuilt from the DB) or baked
// (the runner image's own catalog). It reads the bundle's declared engine
// floor and, when this build is below it or cannot be ordered against it,
// writes the terminal verdict on the run and returns the typed error.
//
// Three outcomes:
//   - met, or nothing declared → nil, silently;
//   - BELOW the floor → refused here, before any node executes, so nothing
//     half-done is left behind and the operator reads the arithmetic instead
//     of an expression error three nodes in;
//   - UNDECIDABLE (this build carries no orderable version) → refused the
//     same way with ErrEngineBuildUnorderable. A cloud fleet runs released
//     images, and passing here would silently disable every floor on a
//     prerelease or dev image. An explicit developer runner opts out with
//     AllowUnorderedBuildEnv, and then proceeds with a warning. The local lane
//     (pkg/runtime) keeps the warning without a hatch: a developer's own
//     binary is not a fleet.
func (r *Runner) guardEngineRequirement(ctx context.Context, msg *queue.RunMessage, b *bundle.Bundle) error {
	if b == nil || b.Manifest == nil {
		return nil
	}
	build := engineBuild()
	verdict, reason := bundle.CheckManifestEngine(b.Manifest, build)
	switch verdict {
	case bundle.EngineOK:
		return nil
	case bundle.EngineUnknown:
		allowed, hatchErr := allowUnorderedBuild()
		if allowed {
			r.cfg.Logger.Warn("runner: run %s: bot %q: %s — the run proceeds unchecked because %s is set", msg.RunID, msg.BotID, reason, AllowUnorderedBuildEnv)
			return nil
		}
		err := fmt.Errorf("%w: bot %q: %s", ErrEngineBuildUnorderable, msg.BotID, reason)
		if hatchErr != nil {
			err = fmt.Errorf("%w (%v)", err, hatchErr)
		}
		r.failBotRequiresNewerEngine(ctx, msg, b.Manifest, build, err)
		return err
	}
	err := fmt.Errorf("%w: bot %q: %s", ErrBotRequiresNewerEngine, msg.BotID, reason)
	r.failBotRequiresNewerEngine(ctx, msg, b.Manifest, build, err)
	return err
}

// failBotRequiresNewerEngine records the refusal on the run: a TERMINAL failed
// with the typed code, plus a run_failed event carrying the pair an operator
// needs to act — what the bot asked for, and what this pod is — and the
// remedy the cause calls for: an unorderable build (ErrEngineBuildUnorderable)
// is cured by a released image or the dev escape hatch, a build below the
// floor by a newer image or a relaxed requirement.
//
// Terminal rather than failed_resumable, unlike the IR-unloadable sibling: a
// resume re-queues onto the same fleet and re-reads the same manifest, so the
// only cures are a deploy or a bot edit, and after either the run is
// RE-LAUNCHED (the fixed bot's IR is not the one this run would resume with).
func (r *Runner) failBotRequiresNewerEngine(ctx context.Context, msg *queue.RunMessage, m *bundle.Manifest, build string, cause error) {
	required := ""
	if m.Requires != nil {
		required = m.Requires.Iterion
	}
	orderable := !errors.Is(cause, ErrEngineBuildUnorderable)
	hint := "the bundle declares requires.iterion above this runner's build; bump the runner image (docs/cloud-deployment.md § pinning), or relax the bot's requirement — then RE-LAUNCH (a resume lands on the same fleet)"
	if !orderable {
		hint = "this runner's build carries no orderable version, so the bundle's requires.iterion cannot be checked; run a released image (docs/cloud-deployment.md § pinning), or set " + AllowUnorderedBuildEnv + "=1 on an explicit dev runner — then RE-LAUNCH (a resume lands on the same fleet)"
	}
	r.recordPreEngineRefusal(ctx, msg, cause, preEngineVerdict{
		Phase: "engine_requirement", Code: store.FailureBotRequiresNewerEngine, Disposition: store.PreEngineFinalVerdict, FinalStatus: store.RunStatusFailed, RunnerVersion: build,
		Hint:    hint,
		Details: map[string]any{"bot": msg.BotID, "required": required, "build_orderable": orderable},
	})
}
