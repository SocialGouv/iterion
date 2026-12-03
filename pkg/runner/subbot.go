package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runtime/recovery"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/subbotcontracts"
)

// maxSubbotDepth bounds nested subbot recursion on a pod, as runview does
// in-process: a child that (directly or through its own children) reaches
// its parent again would otherwise recurse until the pod dies.
const maxSubbotDepth = 8

type subbotDepthKey struct{}

// realOrClean is a path's absolute symlink-resolved form, or its lexically
// cleaned form when it does not resolve — a catalogue root absent from this
// pod is legitimate, and a path that does not resolve holds nothing anyway.
func realOrClean(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		if abs, err := filepath.Abs(resolved); err == nil {
			return abs
		}
	}
	return filepath.Clean(p)
}

// childPath joins a relative child source onto its parent's directory the way
// every other reader of a `subbot source:` does (bundle.ChildPath), so a pod
// names the same file the laptop does. A parent directory that does not
// resolve leaves the lexical join, which is what the caller's own "not found
// beside the parent" message should quote.
func childPath(parentDir, source string) string {
	if resolved, err := bundle.ChildPath(parentDir, source); err == nil {
		return resolved
	}
	return filepath.Clean(filepath.Join(parentDir, source))
}

// resolveSubbotSource locates the child .bot a `subbot` node names, for a
// run executing on a pod.
//
// A child is declared relative to its PARENT's bundle — `../golden-master/extend.bot`
// from bots/modernize/main.bot. Two places can hold it on a pod, tried in
// order: beside the parent, when the parent is a baked catalogue bot; and
// the baked catalogue itself, when the parent was materialised from a stored
// bundle (team-authored or platform override) into a directory that holds no
// sibling — the sibling is the deployment's, not the tenant's. A child found
// in neither is a typed error naming both places: a bot declaring a subbot
// it cannot reach must fail at the node, in words, not at the pod.
//
// The name is a RELATIVE path into one of those two places and nothing else:
// an absolute path, or a `..` chain that climbs out of the parent's bundle
// collection and out of every catalogue root, is refused — a subbot names a
// bundle, not a file on the pod.
func resolveSubbotSource(source, parentDir string, botsPaths []string) (string, error) {
	if filepath.IsAbs(source) {
		return "", fmt.Errorf("subbot source %q: an absolute path is not served on a pod — name the child relative to its parent bundle", source)
	}
	roots := make([]string, 0, 1+len(botsPaths))
	if parentDir != "" {
		// The parent's bundle COLLECTION, not the bundle itself: a sibling
		// bundle (`../golden-master/…`) is the designed shape of a child.
		//
		// In BOTH spellings, because a catalogue may ship its `<slug>`
		// directories as links while the catalogue itself is a real
		// directory: the parent is then `/app/bots/modernize ->
		// /opt/bundles/modernize`, a climbing source lands beside the link's
		// TARGET, and no written root names `/opt/bundles`.
		roots = append(roots, filepath.Dir(filepath.Clean(parentDir)))
		if resolved := filepath.Dir(realOrClean(parentDir)); resolved != filepath.Dir(filepath.Clean(parentDir)) {
			roots = append(roots, resolved)
		}
	}
	for _, bp := range botsPaths {
		if bp != "" {
			roots = append(roots, filepath.Clean(bp))
		}
	}
	// A candidate is held by a root in EITHER namespace: as both were
	// written, or as both resolve. Two shapes need the two arms, and each is
	// a deployment that works today.
	//
	// The written arm: a catalogue whose `<slug>` directories are symlinks —
	// `/app/bots/golden-master -> /opt/…`. Resolved, the candidate leaves the
	// root it is plainly inside.
	//
	// The resolved arm: a catalogue reached THROUGH a link —
	// `/srv/bots -> /opt/catalogue`. A climbing source now joins onto the
	// resolved parent, so the candidate is `/opt/catalogue/…` while the root
	// is still spelled `/srv/bots`; compared lexically it looks outside a
	// collection it has never left.
	//
	// Either arm accepting is enough, which keeps this strictly more
	// permissive than a lexical-only comparison: nothing that resolves today
	// stops resolving.
	contained := func(p string) bool {
		holds := func(root, candidate string) bool {
			rel, err := filepath.Rel(root, candidate)
			return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		}
		for _, root := range roots {
			if holds(root, p) || holds(realOrClean(root), realOrClean(p)) {
				return true
			}
		}
		return false
	}
	beside := "(no parent bundle directory)"
	if parentDir != "" {
		beside = childPath(parentDir, source)
		if _, err := os.Stat(beside); err == nil {
			if !contained(beside) {
				return "", fmt.Errorf("subbot source %q: resolves to %s, outside the parent's bundle collection and every catalogue root %v — a child is named relative to its parent bundle, not by a path across the pod", source, beside, botsPaths)
			}
			return beside, nil
		}
	}
	// Catalogue fallback: `../<slug>/<file>` names the baked bundle <slug>.
	parts := strings.Split(filepath.ToSlash(filepath.Clean(source)), "/")
	i := 0
	for i < len(parts) && parts[i] == ".." {
		i++
	}
	if i < len(parts)-1 && len(botsPaths) > 0 {
		slug, file := parts[i], filepath.Join(parts[i+1:]...)
		// The catalogue's layout first (<bots>/<slug>/<file>), then the
		// registry's tolerant name match (kebab/snake/case) for a slug spelled
		// differently from its directory. A <file> that climbs back out of
		// the bundle is refused by the same containment.
		for _, bp := range botsPaths {
			cand := filepath.Clean(filepath.Join(bp, slug, file))
			if _, err := os.Stat(cand); err == nil && contained(cand) {
				return cand, nil
			}
		}
		if mainFile, err := botregistry.ResolveBotPath(slug, botsPaths); err == nil {
			cand := filepath.Clean(filepath.Join(filepath.Dir(mainFile), file))
			if _, err := os.Stat(cand); err == nil && contained(cand) {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("subbot source %q: not found beside the parent (%s) nor in the baked catalogue %v — a child bot must ship with its parent or in the catalogue the pod carries", source, beside, botsPaths)
}

// subbotRunnerFor builds the runtime.SubbotRunner a pod's engine invokes for
// `subbot` nodes. Before this the runner wired none: every `subbot` node on a
// cloud run died with "no SubbotRunner is wired" — the CLI and studio paths
// were covered, the one surface that runs unattended was not, so a net's
// extension and re-anchor subbots, and a supervisor's per-lot child, existed
// locally only. Mirrors runview.subbotRunnerFor: resolve the child .bot,
// compile it, build a child executor under the SAME message (credentials,
// sandbox and run-level stamps travel; the model override rows are the root
// run's launch rows over its routing policy, folded again for the child's own
// bot), run it in the
// parent's EFFECTIVE workdir (the per-run worktree, when the parent swapped
// to one), and hand back the child's terminal output. Children carry the parent linkage so the studio
// folds them into the parent's card, re-attach across a pod restart through
// the same records runview keeps, and are charged like any attempt.
func (r *Runner) subbotRunnerFor(msg *queue.RunMessage, parentDir, workDir string, runLogger *iterlog.Logger, snapshotRoot ...string) runtime.SubbotRunner {
	return r.subbotRunnerUnder(nil, msg, parentDir, workDir, runLogger, snapshotRoot...)
}

// subbotRoot is what the run the queue delivered — the root of a subbot
// tree — froze at launch: its routing-policy snapshot and its own raw launch
// rows, read from its document (runview.SubbotRootLaunchRows, a document
// that predates the raw rows included). Every child of the tree folds them
// for its own bot (runview.FoldForSubbotChild); they travel down the
// recursion, so a grandchild reads the root's, never its parent's.
type subbotRoot struct {
	policy     *store.RunLLMRoutePolicy
	launchRows []store.RunModelOverride
}

// subbotRunnerUnder is subbotRunnerFor below a known root; tree is nil at the
// top of the tree, where msg is the root run's message.
func (r *Runner) subbotRunnerUnder(tree *subbotRoot, msg *queue.RunMessage, parentDir, workDir string, runLogger *iterlog.Logger, snapshotRoot ...string) runtime.SubbotRunner {
	if runLogger == nil {
		runLogger = r.cfg.Logger
	}
	return func(ctx context.Context, req runtime.SubbotRequest) (_ map[string]any, retErr error) {
		depth, _ := ctx.Value(subbotDepthKey{}).(int)
		if depth >= maxSubbotDepth {
			return nil, fmt.Errorf("subbot recursion too deep (>%d) at %q — possible cycle", maxSubbotDepth, req.Source)
		}
		// A child keeps the parent's original intention; a reload is not its source.
		if err := store.RequireRunValueFormat(ctx, req.ParentRunID); err != nil {
			return nil, err
		}

		// Every store call below is tenant-scoped; the parent's ctx carries
		// the identity, and re-stamping it costs nothing where its absence
		// panics deep inside SaveRun.
		ctx = store.WithIdentity(ctx, msg.TenantID, msg.OwnerID)

		// Re-attach across a pod restart through the records runview keeps
		// (ADR-084). A child left `running` by a pod that died mid-child is
		// parked on until the orphan sweeper flips it — no pod resumes a
		// child by itself, it rides its parent's delivery — after which the
		// next parent resume spawns a FRESH child; the child's own
		// checkpoint is not resumed. Same contract as in-process.
		if out, aerr, handled := runview.ReattachSubbotChild(ctx, r.cfg.Store, req, runLogger); handled {
			return out, aerr
		}
		// Only a fresh child needs a birth capability; existing-child reads
		// remain available to an exact parent with its original binding.
		if _, err := runview.CheckSubbotBirthInvocation(ctx, req.ParentRunID); err != nil {
			return nil, err
		}

		var childPath string
		var err error
		if len(snapshotRoot) > 0 && snapshotRoot[0] != "" {
			childPath, err = bundle.ResolveSnapshotSource(req.Source, parentDir, snapshotRoot[0])
		} else {
			childPath, err = resolveSubbotSource(req.Source, parentDir, r.cfg.BotsPaths)
		}
		if err != nil {
			return nil, err
		}
		// The child works in the parent's effective workdir when the parent
		// passed one, else the parent's own. Resolved BEFORE the compile so
		// the plugin `{{workspace}}` placeholders expand against the tree the
		// child's engine roots at (runtime.WithWorkDir below), never the
		// child .bot's directory (#1800) — and so the child's fallback screen
		// probes the directory its engine gets, not the pod's cwd.
		childWorkDir := req.WorkDir
		if childWorkDir == "" {
			childWorkDir = workDir
		}
		// The child compiles the way every path does: a bundle's main.bot
		// promoted to its bundle, prompts/*.md in scope, the bundle's hash —
		// for the parent's trust, which the child inherits on the wire
		// (child := *msg below) and the child engine is launched with.
		childWf, hash, childBundle, err := runview.CompileWorkflowPath(childPath, childWorkDir, msg.Trust)
		if err != nil {
			return nil, fmt.Errorf("compile child %q: %w", req.Source, err)
		}
		// A landing intent the child cannot act on never fires — its own
		// `worktree: none` declaration, a parent sandbox it would adopt (the
		// sandbox mounts one tree whatever the child declares), or this
		// deployment's plane (the runner's store has no filesystem root:
		// every child runs in place and no bank ever writes a child's
		// branch): refused here, before any child run is recorded — the
		// class C329 closes at the parent's compile, one level down.
		if err := runtime.RefuseUnlandableSubbotLanding(req, childWf.Worktree, r.cfg.Store.Root()); err != nil {
			return nil, err
		}
		// The deployment's multitenant ceiling (ITERION_CLOUD_MAX_*) clamps
		// the child exactly as executeRun clamps the parent: a tenant bot
		// could otherwise declare its spend in a child and leave the cap
		// behind. The parent's own launch overrides are NOT replayed — a
		// child budgets itself from its .bot, as it does in-process.
		applyCloudBudgetCeiling(childWf, runLogger)
		// The child's override rows: the root run's launch rows over its
		// routing policy folded for the child's own bot, both read from the
		// root's document, screened before any child run is recorded. The
		// parent's rows (msg.ModelOverrides) folded the policy for the
		// parent's bot: they never reach the child.
		childBotID, childBot := runview.SubbotChildBotIdentity(childPath, childBundle)
		root := tree
		if root == nil {
			rootRun, lerr := readRun(ctx, r.cfg.Store, msg.RunID)
			if lerr != nil {
				return nil, fmt.Errorf("subbot %q: %w: the routing policy of root run %q cannot be read, so child bot %q cannot fold it: %w", req.Source, store.ErrChildParentUnreadable, msg.RunID, childBotID, lerr)
			}
			root = &subbotRoot{policy: rootRun.LLMRoutePolicy, launchRows: runview.SubbotRootLaunchRows(rootRun, runLogger)}
		}
		childRows, err := runview.FoldForSubbotChild(childWf, root.policy, root.launchRows, childBot, msg.Permission, runLogger)
		if err != nil {
			return nil, fmt.Errorf("subbot %q (bot %q): %w", req.Source, childBotID, err)
		}
		// The launch's credential walk reads no subbot child's site (a subbot
		// node is unattributed to it), so a fold that puts a child's site on
		// the gateway seals the team's gateway key only when a route the walk
		// reads uses it too, or on a runner pool. Without that key in the
		// run's sealed credentials the child's gateway call rides the runner's
		// environment gateway: said here, where it happens.
		if pinned := gatewayPinnedSites(childWf, childRows); len(pinned) > 0 {
			if creds, _ := secrets.CredentialsFromContext(ctx); creds.APIKeyForRoute(secrets.ProviderOpenAICompatible) == "" {
				runLogger.Warn("subbot %q (bot %q): the routing fold puts site %s on the OpenAI-compatible gateway, but the launch's credential walk seals no gateway key for a subbot child and the run's sealed credentials hold none — the call rides the runner's environment gateway (a parent route on the gateway, or a runner pool, seals the team's key)", req.Source, childBotID, strings.Join(pinned, ", "))
			}
		}
		childRunID, err := store.GenerateRunID()
		if err != nil {
			return nil, err
		}

		// The child runs under the parent's message — same credentials, same
		// sandbox decision, same run-level stamps — as its own run: the doc
		// the engine creates below is the child's, linked to the parent, and
		// its override rows are its own fold.
		child := *msg
		child.RunID = childRunID
		child.ParentRunID = msg.RunID
		child.BotID = childBotID
		child.ModelOverrides = wireModelOverrides(childRows)
		child.WorkflowHash = hash
		child.Vars = req.Vars
		child.Resume = nil
		child.BotBundle = nil
		// The parent's places are the parent's: a child resumed in this
		// process re-asserts none of them.
		child.Capacity = nil
		childContext := msg.ExecutionContext.Clone()
		if childContext != nil {
			// A child keeps the policy and store/business-store declarations,
			// but its workflow revision and lineage are authority-owned facts.
			childContext.Workflow = store.WorkflowContext{}
			childContext.Lineage = store.LineageContext{}
		}
		resolvedContext, contextErr := runview.ResolveExecutionContext(ctx, r.cfg.Store, childRunID, runview.LaunchSpec{
			FilePath:         childPath,
			WorkDir:          req.WorkDir,
			ParentRunID:      req.ParentRunID,
			ParentNodeID:     req.NodeID,
			ExecutionContext: childContext,
		}, childWf, hash, store.ContextPolicyLegacy, "")
		if contextErr != nil {
			return nil, contextErr
		}
		childContext = resolvedContext
		childContext.LaunchSurface = "runner-subbot"
		child.ExecutionContext = childContext

		// The parent's original format stays the child's lease context: the
		// read is bound (readRun), the context it returns is not handed on —
		// the child's birth and writes carry no data binding of the parent's.
		if parent, err := readRun(ctx, r.cfg.Store, req.ParentRunID); err == nil {
			parentCtx, berr := store.BindRunValueFormat(ctx, parent)
			if berr != nil {
				return nil, berr
			}
			ctx = parentCtx
		} else if !errors.Is(err, store.ErrRunNotFound) {
			return nil, err
		}
		lease, err := runview.AcquireSubbotLease(ctx, r.cfg.Store, req.ParentRunID, childRunID, runview.SubbotLeaseOptions{HeartbeatInterval: r.cfg.HeartbeatInterval, OnRefreshError: func(err error) {
			if r.cfg.Metrics != nil {
				r.cfg.Metrics.RunnerHeartbeatErrors.Inc()
			}
			r.cfg.Logger.Error("runner: subbot child lease lost: %v", err)
		}})
		if err != nil {
			return nil, err
		}
		defer func() { _ = lease.Release() }()
		invocation, err := lease.PrepareInvocation(lease.Context, r.cfg.Store, store.RunCreateSpec{ID: childRunID, WorkflowName: childWf.Name, Inputs: req.Vars, Status: store.RunStatusRunning})
		childValueCtx := ctx
		if invocation.Context != nil {
			childValueCtx = invocation.Context
		}
		if err != nil {
			return nil, runtime.RetirePreparedRun(childValueCtx, r.cfg.Store, invocation, err)
		}
		engineHandoff := false
		defer func() {
			if !engineHandoff {
				retErr = runtime.RetirePreparedRun(childValueCtx, r.cfg.Store, invocation, retErr)
			}
		}()
		runview.RecordSubbotChild(ctx, r.cfg.Store, req, childRunID, runLogger)

		parkCtx, err := runview.SubbotParkContext(ctx, invocation)
		if err != nil {
			return nil, err
		}

		// The child's own run.log — the studio's per-node Logs tab reads the
		// CHILD's persisted log, and the parent's logger would fold every
		// line into the parent's. Same shape as the parent's writer, and a
		// FORK either way: a subbot is a run of its own, with its own guard,
		// and buildExecutor sets that guard on the handle it is given — on
		// the parent's handle it would replace the PARENT's matcher with a
		// child's, which holds other values (iterion#2822).
		childLogger := runLogger.WithOwnRedactor()
		if ls := store.AsRunLogStore(r.cfg.Store); ls != nil {
			idCtx := store.WithIdentity(context.WithoutCancel(childValueCtx), msg.TenantID, msg.OwnerID)
			seed, serr := ls.RunLogSize(idCtx, childRunID)
			if serr != nil {
				runLogger.Warn("subbot %s: seed log offset: %v — starting at 0", childRunID, serr)
			}
			w := newRunLogWriter(idCtx, ls, childRunID, seed, r.cfg.Logger)
			defer func() { _ = w.Close() }()
			r.registerLogWriter(childRunID, w)
			defer r.unregisterLogWriter(childRunID)
			childLogger = childLogger.WithWriter(io.MultiWriter(r.cfg.Logger.Writer(), w))
		}

		// childWorkDir was resolved before the compile, so the {{workspace}}
		// placeholders and the engine option below name the same tree.

		// The child's rotation loops register on the CHILD's guard (#2756):
		// the handle is created before buildExecutor fills it.
		childGuard := &runSecretGuard{}
		childExec, childUsage, err := r.buildExecutor(childValueCtx, &child, childWf, childWorkDir, childLogger, nil, childGuard)
		if err != nil {
			return nil, err
		}

		childClosed := false
		closeChild := func() {
			if childClosed {
				return
			}
			childClosed = true
			closeExecutor(childExec)
		}
		defer closeChild()

		defer r.recordOrgSpend(childValueCtx, &child, childUsage)

		// Capture what the child emits — the terminal-node output a
		// contractless subbot returns, plus the per-node outputs a contract's
		// projection reads (#1280). The callback fires concurrently when the
		// child fans out parallel branches, so the capture is mutex-guarded.
		var capture runview.SubbotOutputCapture
		// Sandbox-run observer: the mid-run credential refreshers write
		// rotated tokens THROUGH into the child's container, and file
		// secrets refresh — a child that outlives a token (a per-lot child
		// of a supervisor runs for hours) would otherwise push with a dead
		// one, exactly the parent's #99.
		sbObsCtx, stopSbObs := context.WithCancel(childValueCtx)
		defer stopSbObs()
		defer r.unregisterSandboxRun(childRunID)

		opts := []runtime.EngineOption{
			runtime.WithLogger(childLogger),
			runtime.WithWorkflowHash(hash),
			runtime.WithExecutionContext(childContext),
			runtime.WithFilePath(childPath),
			runtime.WithWorkDir(childWorkDir),
			runtime.WithSandboxRunObserver(r.sandboxRunObserver(sbObsCtx, sandboxObserverOpts{
				runID: childRunID, tenantID: msg.TenantID, ownerID: msg.OwnerID,
				secretRefs:  r.sandboxFileSecretRefs(ctx, childWf),
				secretGuard: childGuard,
				// No second checkpoint loop: a shared child is handed its
				// parent's sandbox, and the parent's loop already preserves
				// the one workspace they both work in.
			})),
			runtime.WithSandboxDefault(r.cfg.SandboxDefault),
			runtime.WithSandboxDefaultImage(msg.SandboxImage),
			runtime.WithSandboxHostStateDefault(r.cfg.SandboxHostState),
			runtime.WithSandboxOverride(r.cfg.SandboxOverride),
			runtime.WithLoopBudgetGuard(msg.LoopBudgetGuard),
			runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
			runtime.WithParentRunID(req.ParentRunID),
			// The wire carries these (child := *msg); the DOCUMENT is built
			// from a named field list and would otherwise read as trusted.
			runtime.WithTrust(child.Trust, child.RepoSHAExpected),
			// The tier the parent's launch resolved (#1959): the child
			// message is a struct copy of the parent's, so the fact already
			// rides the wire — this stamps the child's DOCUMENT, whose named
			// field list would otherwise read as the operator's own and
			// disarm the floor for exactly the nested launches a team bot
			// controls the text of.
			runtime.WithBotSourceTier(child.BotSourceTier),
			// Same trap for the frozen pool stamp: the child's document must
			// name the pool its message claims. Nothing compares the pair
			// YET — D4's admission guard will, and a doc left unmapped would
			// fail every subbot node of a pool-team run the day it ships.
			// (The runner MAIN loop will need the same option then.)
			runtime.WithRunnerPool(child.RunnerPool),
			// Same carriage for the frozen gateway stamp: the child's
			// document must name the credential that funds it, replayed from
			// the wire, never re-derived at the child.
			runtime.WithContentBoundary(child.ContentBoundary),
			runtime.WithParentNodeID(req.NodeID),
			// The node's `isolated:` assertion: the child keeps a worktree of
			// its own instead of working in the tree this request lends it.
			runtime.WithIsolatedChild(req.Isolated),
			// The node's landing intent: the child's run doc records it at
			// creation (the same block the resume replay reads), and the
			// child's own worktree finalization performs the landing. The
			// in-place shapes are refused above (the child's own
			// `worktree: none`, an adopted parent sandbox, a store with no
			// filesystem root): no child ever runs here without a worktree
			// of its own, so a recorded intent always has a finalization to
			// fire it.
			runtime.WithAutoMerge(req.AutoMerge),
			runtime.WithMergeInto(req.MergeInto),
			runtime.WithMergeStrategy(req.MergeStrategy),
			// Recursive wiring: a child that declares subbot nodes resolves
			// its own children relative to ITS directory.
			runtime.WithSubbotRunner(r.subbotRunnerUnder(root, &child, filepath.Dir(childPath), childWorkDir, childLogger, snapshotRoot...)),
			runtime.WithEventObserver(childUsage.observe),
			runtime.WithOnNodeFinished(func(_ context.Context, runID, nodeID string, out map[string]any) {
				capture.Record(nodeID, out)
			}),
		}
		// The child executes in the PARENT's sandbox when the parent has one:
		// on a copy-based driver a pod of its own would be a second copy of
		// the workspace, and its commits would die with that pod.
		if req.ParentSandbox != nil {
			opts = append(opts, runtime.WithSharedSandbox(req.ParentSandbox))
		}
		// The sandboxed host-MCP transport (#2632): a child with a sandbox of
		// its own gets the listener; a child sharing the parent's sandbox
		// inherits the endpoint through WithSharedSandbox. The per-node token
		// comes from buildExecutor's BoardRegister (executorSpec), pinned to
		// the child's tenant via its message copy. Scoped WITHOUT the
		// connector facade, like the main loop's engine: the pod's mux
		// serves board + runs only.
		if r.boardMCP != nil {
			opts = append(opts, runtime.WithBoardMCPScoped(r.boardMCP, false))
		}
		// The child's document stamps the rows it runs with, as a launch's
		// does: the studio shows them and a resume of the child replays them.
		if len(childRows) > 0 {
			opts = append(opts, runtime.WithModelOverrides(runview.RunModelOverrides(childRows)))
		}
		// …and what the root froze: a resume of the child on its own replays
		// the root's providers allowlist and seals under the root's policy, as
		// the child's first pass ran under the root's message, and the
		// child's own children fold the root's snapshot and launch rows when
		// the resumed child is the top of their tree.
		opts = append(opts, runtime.WithLLMRoutePolicy(root.policy), runtime.WithLaunchModelOverrides(root.launchRows))
		// One bundle identity: the engine receives exactly what compiled.
		opts = append(opts, runtime.WithBundle(childBundle))
		// Plugin/library skills the LAUNCHING instance resolved: the pod's
		// iterion home is empty, so without the payload the child would
		// silently find only the compiled-in builtins. A missing payload is an
		// anomaly (see contributionsEngineOptions) and is never read as
		// "nothing enabled".
		opts = append(opts, contributionsEngineOptions(msg.Contributions, childLogger)...)

		childEng := runtime.New(childWf, r.cfg.Store, childExec, opts...)
		r.registerRunEngine(childRunID, childEng)
		defer r.unregisterRunEngine(childRunID)

		childCtx := context.WithValue(childValueCtx, subbotDepthKey{}, depth+1)
		runErr := func() error {
			defer func() { _ = lease.Release() }()
			defer closeChild()
			engineHandoff = true
			return childEng.RunPrepared(childCtx, childRunID, req.Vars, invocation)
		}()
		if runErr != nil {
			// A human gate inside the child pauses the CHILD run; that is not
			// a parent failure. Park until the operator answers and the child
			// reaches a terminal state, then pick up its output.
			if errors.Is(runErr, runtime.ErrRunPaused) || errors.Is(runErr, runtime.ErrRunPausedOperator) {
				// Parked on the PARENT's ctx: the child's was cancelled the
				// moment its engine returned (that cancel is the heartbeat's
				// stop signal), and a park on it returns at once with
				// `context canceled` — a gate meant to wait for a human read
				// as a parent failure 20 ms in.
				out, aerr := runview.AwaitSubbotTerminal(parkCtx, r.cfg.Store, childRunID, runLogger)
				if aerr == nil {
					runview.ClearSubbotChild(ctx, r.cfg.Store, req)
				}
				return out, aerr
			}
			// Leave the re-attach record for the resume path.
			return nil, runErr
		}
		runview.ClearSubbotChild(ctx, r.cfg.Store, req)
		if contract := childWf.Contract; contract != nil {
			return subbotcontracts.ProjectOutput(contract, capture.ByNode()), nil
		}
		return capture.Terminal(), nil
	}
}

// gatewayPinnedSites lists, quoted and in model.CallSites order, the
// child's model-calling sites the fold puts on the OpenAI-compatible
// gateway: a leg of the site that, under the folded rows, sends the gateway
// hint (a chain's step included) or a gateway model the same leg of the
// authored site — the site under no row — does not send. The judge is the
// resolution at the site, as dispatch reads it, never a row alone: a row
// another row outranks there decides nothing and names nothing, and a site
// authored on the gateway that no row moves stays the authored workflow's.
func gatewayPinnedSites(wf *ir.Workflow, rows []runview.ModelOverrideEntry) []string {
	if wf == nil || len(rows) == 0 {
		return nil
	}
	authored := map[string]model.CallSite{}
	for _, s := range model.CallSites(model.RouteView{Workflow: wf}, nil) {
		authored[s.ID] = s
	}
	gatewayHint := func(h string) bool {
		return strings.EqualFold(strings.TrimSpace(h), llmroute.ProviderOpenAICompatible)
	}
	var out []string
	for _, s := range model.CallSites(model.RouteView{Workflow: wf, Overrides: runview.ModelOverridesFromRun(runview.RunModelOverrides(rows))}, nil) {
		was := authored[s.ID]
		for i, leg := range s.Legs {
			var wasHint string
			if i < len(was.Legs) {
				wasHint = was.Legs[i].Provider
			}
			spec := s.LegSpec(i, s.Model)
			if (gatewayHint(leg.Provider) && !gatewayHint(wasHint)) || (llmroute.IsGatewayModel(spec) && spec != was.LegSpec(i, was.Model)) {
				out = append(out, strconv.Quote(s.ID))
				break
			}
		}
	}
	return out
}

func closeExecutor(exec runtime.NodeExecutor) {
	if c, ok := any(exec).(io.Closer); ok {
		_ = c.Close()
	}
}
