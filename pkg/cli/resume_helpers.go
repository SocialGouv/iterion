package cli

import (
	"context"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// buildResumeAnswers merges --answers-file and --answer flag entries
// into a single map suitable for [runtime.Engine.Resume]. The CLI
// flags win over the file (callers can patch a single answer without
// re-editing the JSON). Returns an error when no answers are provided
// for a paused-waiting-human resume; failed-resumable resumes don't
// require answers since the engine just re-executes the failing node.
func buildResumeAnswers(opts ResumeOptions, resumingFromFailure bool) (map[string]any, error) {
	answers := make(map[string]any)
	if opts.AnswersFile != "" {
		fileAnswers, err := ParseAnswersFile(opts.AnswersFile)
		if err != nil {
			return nil, err
		}
		for k, v := range fileAnswers {
			answers[k] = v
		}
	}
	for k, v := range opts.Answers {
		answers[k] = v
	}
	if !resumingFromFailure && len(answers) == 0 {
		return nil, fmt.Errorf("no answers provided; use --answers-file or --answer key=value")
	}
	return answers, nil
}

// resumeOpenWorkflow re-materialises the workflow source for a resume
// session. When the run was launched from a `.botz` archive or
// directory, the bundle is re-opened so prompts/skills/attachments
// flow back into the resumed engine; the returned iterFile is then
// the in-bundle .bot path. Otherwise the .bot file is compiled
// directly from disk.
//
// A shared dependency whose identity changed is not refused here: the
// engine, handed the bundle, refuses it after the scratch and the lineage,
// so their refusal names it and every consent the resume needs is shown at
// once.
//
// The caller MUST defer the returned cleanup (no-op on the
// non-bundle path).
func resumeOpenWorkflow(r *store.Run, iterFile string) (*ir.Workflow, string, string, *bundle.Bundle, func() error, error) {
	cleanup := func() error { return nil }
	// The resumed engine roots the run at the workspace the run RECORDED;
	// the plugin `{{workspace}}` placeholders expand against that same
	// directory, never against the recompiled file's (#1800).
	// The catalog is resolved for the run's RECORDED trust too: a resumed
	// fork run is still a fork run.
	workspace := ""
	trust := store.RunTrustDefault
	if r != nil {
		workspace = r.WorkDir
		trust = r.Trust
	}
	if r != nil && r.BundlePath != "" {
		bundleHandle, bundleCleanup, openErr := openResumeBundle(r.BundlePath)
		if openErr != nil {
			return nil, "", iterFile, nil, cleanup, openErr
		}
		if bundleHandle != nil {
			cleanup = bundleCleanup
			bundleWorkflowPath, _, resolveErr := runtime.ResumeBundleWorkflow(r, bundleHandle, iterFile)
			if resolveErr != nil {
				return nil, "", iterFile, bundleHandle, cleanup, resolveErr
			}
			wf, hash, compileErr := runview.CompileBundleWorkflow(bundleWorkflowPath, bundleHandle, workspace, trust)
			if compileErr != nil {
				return nil, "", bundleWorkflowPath, bundleHandle, cleanup, compileErr
			}
			return wf, hash, bundleWorkflowPath, bundleHandle, cleanup, nil
		}
	}
	// A bare <bundle>/main.bot named by --file is promoted to its bundle the
	// way every other surface promotes it, so the hash compared against the
	// run's is the bundle's, and the engine gets the handle for its skills.
	wf, hash, promoted, compileErr := runview.CompileWorkflowPath(iterFile, workspace, trust)
	if compileErr != nil {
		return nil, "", iterFile, nil, cleanup, compileErr
	}
	if promoted != nil {
		return wf, hash, promoted.IterPath, promoted, cleanup, nil
	}
	return wf, hash, iterFile, nil, cleanup, nil
}

// openResumeBundle re-opens a previously-launched bundle by path,
// distinguishing archive (.botz) from extracted directory layouts.
// Returns (nil, no-op, nil) when the path is neither — the caller
// then falls back to a plain .bot compile.
func openResumeBundle(path string) (*bundle.Bundle, func() error, error) {
	opened, _, kind, cleanup, err := openBundleOrFile(path)
	if err != nil {
		switch kind {
		case bundle.KindBundle:
			return nil, cleanup, fmt.Errorf("resume: re-open bundle %s: %w (original archive may have moved — re-supply with --file)", path, err)
		case bundle.KindBundleDir:
			return nil, cleanup, fmt.Errorf("resume: re-open bundle dir %s: %w", path, err)
		default:
			return nil, cleanup, fmt.Errorf("resume: re-detect bundle: %w", err)
		}
	}
	return opened, cleanup, nil
}

// buildResumeExecutor constructs the default ClawExecutor for the
// resume path unless opts.Executor already supplies one. The
// executor's `vars` map is re-seeded from the run's stored Inputs so
// prompt templates can still resolve `{{vars.X}}` after resume —
// without this, the executor's vars map starts nil and references
// render as the literal `{{vars.X}}` string, silently breaking any
// prompt that points at a workspace_dir/scope_notes/etc. The engine
// reloads vars from the checkpoint into rs.vars, but the executor
// keeps its own copy for prompt rendering.
// resumeSandboxOverride is the CLI-strength sandbox tier a resume runs
// under: this attempt's flag when given, else the one the launch
// recorded. The engine and the executor both read it HERE rather than
// each computing it, so the mode the executor predicts is the mode the
// engine resolves.
func resumeSandboxOverride(opts ResumeOptions, r *store.Run) string {
	if r == nil {
		return opts.Sandbox
	}
	return pickString(opts.Sandbox, r.SandboxOverride)
}

func buildResumeExecutor(
	ctx context.Context,
	opts ResumeOptions,
	wf *ir.Workflow,
	s store.RunStore,
	storeDir string,
	logger *iterlog.Logger,
	r *store.Run,
	hookObservers []func(store.Event),
) (runtime.NodeExecutor, error) {
	if opts.Executor != nil {
		return opts.Executor, nil
	}
	modelOverrides, err := model.ParseModelOverrides(opts.ModelFor, opts.BackendFor, opts.EffortFor)
	if err != nil {
		return nil, err
	}
	runFallback, err := ir.ParseRunFallbackFlag(opts.Fallback)
	if err != nil {
		return nil, err
	}
	// Inherit the model the run was LAUNCHED with, then let this attempt's
	// flags win per field. Without the inheritance a resume silently drops
	// back to the .bot's own model:/backend:/reasoning_effort:, so an
	// operator's launch-time choice would last exactly one node — and the
	// detached studio path resumes through this same CLI.
	if r != nil {
		modelOverrides = modelOverrides.MergeOver(runview.ModelOverridesFromRun(r.ModelOverrides))
	}
	localStore, localSealer, err := localSecretsForRun(len(wf.Secrets) > 0, storeDir, logger)
	if err != nil {
		return nil, err
	}
	// The connectors resolve for the trust the run RECORDED, the one
	// resumeOpenWorkflow compiled it for: a resumed fork run is still a fork
	// run.
	connectors, connectorClient, err := localConnectorsForRun(wf, storeDir, logger, runview.ConnectorTrustOfRun(r))
	if err != nil {
		return nil, err
	}
	exec, err := runview.BuildExecutor(runview.ExecutorSpec{
		Ctx:      ctx,
		Workflow: wf,
		// A resume passes no launch vars; the run's minted grant (its forge
		// publish bearer and endpoints) is replayed from its record, where the
		// engine reads every other input.
		Vars:     store.MintedLaunchVarsOfRun(r),
		Store:    s,
		RunID:    opts.RunID,
		Logger:   logger,
		StoreDir: storeDir,
		// The resumed engine's repository, for the fallback screen's sandbox
		// probe — the same helper the studio's resume answers with, so one
		// precedence serves both. WorkDir stays unset: Claw's file tools keep
		// resolving against the process workspace.
		SandboxProbeWorkDir: runview.ResumeProbeWorkDir(r),
		// Backend-hook events (assistant_text, tool_*, llm_*) fire only
		// this seam — the declared-supervisor hub rides it (run.go's
		// executor does the same).
		EventObservers: hookObservers,
		// Mirror the run path's inbox wiring: without these binders a
		// resumed CLI run never DRAINS queued messages, so supervisor
		// steering (and operator chat) would sit `queued` forever.
		Inbox:           &model.StoreInboxBinder{Store: s},
		AsyncAsk:        &model.StoreAsyncAskBinder{Store: s},
		Permission:      opts.Permission,
		PermissionAllow: opts.PermissionAllow,
		PermissionAsk:   opts.PermissionAsk,
		PermissionDeny:  opts.PermissionDeny,
		// The same two tiers the resumed ENGINE resolves from
		// (resume.go: pickString(opts.Sandbox, r.SandboxOverride) plus the
		// global default). A resumed run re-resolves its sandbox, so the
		// executor must predict from the same inputs — an executor that
		// answered "no sandbox" while the engine started one would arm the
		// MCP start policy against the run it is in.
		SandboxOverride:   resumeSandboxOverride(opts, r),
		SandboxDefault:    runtime.ResolveGlobalSandboxDefault(logger),
		SandboxTiersKnown: true,
		RunFallback:       []ir.Fallback{runFallback},
		AutoMemory:        opts.AutoMemory,
		AmbientContext:    opts.AmbientContext,
		Codemode:          opts.Codemode,
		CodemodeBounds:    opts.CodemodeBounds,
		// Same resolution the studio resume path uses, so the two surfaces
		// key a bot's memory identically.
		BotID:          runview.BotIDForRun(r),
		ModelOverrides: modelOverrides,
		LocalSecrets:   localStore,
		LocalSealer:    localSealer,
		// A resume rebuilds the resolver from scratch, like every other
		// launch-time resource: the connection a run used may have been
		// rotated, narrowed or revoked while it was parked, and re-reading is
		// what makes the resume honour that rather than the state at launch.
		Connectors:      connectors,
		ConnectorClient: connectorClient,
	})
	if err != nil {
		return nil, err
	}
	if r != nil && len(r.Inputs) > 0 {
		// The stored inputs are the launch's TEXT, undeclared names
		// included: SetLaunchVars reads them as the launch seed does.
		exec.SetLaunchVars(r.Inputs)
	}
	return exec, nil
}
