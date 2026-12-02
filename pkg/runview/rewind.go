package runview

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ErrRewindNotRewindable is returned when the run's status forbids an
// in-place rewind. Callers map it to 409.
var ErrRewindNotRewindable = errors.New("runview: rewind: run is not in a rewindable status")

// ErrRewindNodeNotReached is returned when the requested pivot node has
// no recorded output and is not the current checkpoint anchor — i.e. the
// run never got there, so there is nothing to rewind to. Callers map it
// to 400.
var ErrRewindNodeNotReached = errors.New("runview: rewind: node was never reached by this run")

// ErrRewindScopeUnavailable is returned when the requested restore scope
// cannot be honoured for this run's shape. Callers map it to 400: the
// request is well-formed but inapplicable, and the fix is to pick another
// scope. Deliberately an error rather than a silent widening — see the
// check in Rewind.
var ErrRewindScopeUnavailable = errors.New("runview: rewind: restore scope unavailable for this run")

// ArtifactLabelRewound marks the marker version appended over a
// published artifact whose producing node was invalidated by a rewind.
const ArtifactLabelRewound = "rewound"

// RestoreScope is how much of the workspace a rewind puts back. It is an
// ordered dial, safest first, in the shape the repo uses elsewhere
// (`compress: on|ultra|off`, `permission: off|ask|deny`).
type RestoreScope string

const (
	// RestoreScopeNone leaves the workspace exactly as it stands. The
	// checkpoint is still re-anchored, so the replayed node runs against
	// the files that are there now — "replay this node against the
	// current tree".
	RestoreScopeNone RestoreScope = "none"
	// RestoreScopeProduced restores only the paths this run is RECORDED
	// to have changed after the pivot started, and is the DEFAULT for a
	// run with no isolated worktree.
	//
	// That default exists because of what such a run's workspace is: the
	// operator's live checkout. A rewind's documented loop is "edit the
	// .bot, THEN rewind, then resume" — `--auto` cannot work any other
	// way, since it derives the pivot by diffing the edited source — so
	// at the instant of every rewind the tree holds human work BY
	// CONSTRUCTION. Putting the whole tree back therefore does not merely
	// risk reverting the operator's files, it reverts the very edit the
	// rewind was launched to test. Protecting the `.bot` alone conceded
	// the principle and drew the line at one file.
	//
	// What it cannot do: attribute a change no boundary recorded. A node
	// that dies before its boundary is written and an operator editing in
	// another terminal leave identical evidence. iterion reports that set
	// instead of guessing (FileRevertResult.LeftInPlace / .Overwritten).
	RestoreScopeProduced RestoreScope = "produced"
	// RestoreScopeFull forces every VERSIONED path back to the snapshot —
	// ignored, protected and never-captured paths are still untouched, so
	// it is "the whole snapshot", not "the whole disk". The default for a
	// `worktree: auto` run, whose workspace iterion owns outright.
	RestoreScopeFull RestoreScope = "full"
)

// ParseRestoreScope validates an operator-supplied value. The empty
// string is the caller declining to choose, which resolves per run shape
// (see orDefault) rather than to a fixed value.
func ParseRestoreScope(v string) (RestoreScope, error) {
	switch RestoreScope(v) {
	case "", RestoreScopeNone, RestoreScopeProduced, RestoreScopeFull:
		return RestoreScope(v), nil
	}
	return "", fmt.Errorf("invalid restore scope %q: want none, produced or full", v)
}

// orDefault resolves "the caller did not choose" against the default for
// the run shape at hand. Deliberately not a package-level default: the
// right answer differs between a live checkout and iterion's own
// worktree, and collapsing them is how a worktree run would silently
// inherit a scoping rule written for a workspace iterion does not own.
func (sc RestoreScope) orDefault(def RestoreScope) RestoreScope {
	if sc == "" {
		return def
	}
	return sc
}

// RewindSpec describes an IN-PLACE rewind — "I misconfigured the bot,
// back up and replay from here" — as opposed to Fork's
// "create-an-alternative-future", which mints a new run id.
//
// The run keeps its id, name, inputs, lineage, and budget accounting.
// Only its checkpoint anchor and the state produced at or after NodeID
// are invalidated, and it is parked in a resumable status. The caller
// issues Resume separately (with --force when the .bot source was edited
// in between, which is the whole point of the operation).
type RewindSpec struct {
	// RunID is the run to rewind. Required.
	RunID string
	// NodeID is the pivot: the already-executed node the run will
	// re-execute from. Required unless Auto is set.
	NodeID string
	// Auto derives the pivot by diffing the workflow source this run
	// executed against the source on disk now, and picking the earliest
	// executed node the edit affects.
	//
	// This is the bot-development loop in one step: edit the .bot, rewind
	// --auto, resume. Without it the operator has to translate "I changed
	// implement's prompt" into "--node implement" on every iteration, and
	// an edited edge or shared prompt has no obvious answer at all.
	//
	// Requires the run to carry Run.WorkflowSource (captured at launch).
	// An explicit NodeID always wins. Auto implicitly acknowledges
	// source-derived contract differences for this rewind because detecting a
	// source edit is its purpose; the subsequent resume still requires Force.
	Auto bool
	// Force acknowledges that retained artifacts may have source-derived
	// contract metadata from the workflow revision being repaired. Persisted
	// version and dependency integrity are still enforced.
	Force bool
	// KeepFiles opts OUT of restoring the workspace.
	//
	// Deprecated: it is exactly RestoreScope == RestoreScopeNone, and is
	// kept so existing API callers and scripts keep working. When set it
	// wins over RestoreScope, since a caller asking for no restore at all
	// cannot be served by any breadth.
	KeepFiles bool
	// RestoreScope selects how much of the workspace the rewind puts
	// back. The zero value defers to the run's shape: `produced` for a
	// run with no isolated worktree (the operator's live checkout),
	// `full` for a `worktree: auto` run (iterion's own tree).
	//
	// By default a rewind undoes what the dropped nodes PRODUCED, not
	// merely what they declared: for a bot whose real product is files —
	// docs, code — the output map is only a summary, so rewinding the
	// checkpoint alone would leave the half-written tree in place and the
	// replayed node would build on top of itself.
	//
	// The state at the instant of the rewind is banked first, so nothing
	// becomes unreachable either way.
	RestoreScope RestoreScope
	// SourcePath overrides the workflow source to compute the graph
	// from. Empty resolves the run's persisted FilePath (via the bot
	// catalog when needed), exactly like the studio's workflow view.
	//
	// The graph is needed to decide what "downstream of NodeID" means.
	// Note this compiles the source AS IT IS NOW — deliberately: the
	// operator rewinds precisely because they edited it, and the resume
	// that follows executes the new graph too.
	SourcePath string
	// CurrentSourcePath names where the source as it is NOW lives, when that
	// is NOT where SourcePath resolves. It supersedes SourcePath for
	// EVERYTHING that means "the program as it is now" — the compile that
	// yields the graph and its revision, and the --auto diff — and for
	// nothing else.
	//
	// It exists for the cloud shape: a run served by a STORED bot tier has
	// no current source on this filesystem, and resolveWorkflowPath answers
	// such a run with the BAKED catalog twin, a fallback written so the
	// studio's diagram view has something compilable to draw. A caller that
	// HAS materialized the bot's current version (the server, from the
	// botsource row) names it here.
	//
	// It is deliberately NOT SourcePath, because that name carries a second
	// job: it is handed to the workspace revert as a file to leave alone.
	// Pointing that at a temporary materialization would quietly change what
	// a restore protects. The two roles coincide for a local run and
	// diverge for a stored-bot one, which is the whole reason for a second
	// field — and why redirecting only HALF of the first role (the diff,
	// leaving the compile on the baked twin) produced a pivot computed in
	// one program and applied to another: measured at both an under-drop
	// (stale downstream output survives) and an over-drop (an UPSTREAM
	// node's artifact tombstoned), both reported with auto_targeted true.
	CurrentSourcePath string
	// ExpectedPivot is an optional host-side guard evaluated after auto
	// resolution and fan-out promotion, immediately before mutation.
	ExpectedPivot string
	// ReceiptID correlates this mutation with a durable assistant mission.
	ReceiptID string
	// ExpectOrigin is the origin a checked surface admitted for RunID: the
	// run Rewind loads is verified against it before anything is claimed or
	// written. The zero value is unchecked.
	ExpectOrigin ActionOrigin
}

// RewindPivot is the non-mutating, final pivot selected for a rewind. NodeID
// already includes fan-out promotion and is therefore safe to persist as an
// expected value for a later guarded Rewind call.
type RewindPivot struct {
	NodeID       string       `json:"node_id"`
	EntryNodeID  string       `json:"entry_node_id"`
	PromotedFrom string       `json:"promoted_from,omitempty"`
	AutoTargeted bool         `json:"auto_targeted,omitempty"`
	Changes      []DeclChange `json:"changes,omitempty"`
}

// ResolveRewindPivot performs the graph/source checks needed to choose a
// rewind pivot without claiming or modifying the run.
func (s *Service) ResolveRewindPivot(ctx context.Context, spec RewindSpec) (*RewindPivot, error) {
	if spec.RunID == "" {
		return nil, errors.New("runview: rewind: run_id is required")
	}
	if spec.NodeID == "" && !spec.Auto {
		return nil, errors.New("runview: rewind: node_id is required (or set auto to derive it from the source diff)")
	}
	run, err := s.store.LoadRun(ctx, spec.RunID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if !isRewindableStatus(run.Status) {
		return nil, fmt.Errorf("%w: %s (rewindable: %s)", ErrRewindNotRewindable, run.Status, joinStatuses(rewindableStatuses))
	}
	cp := run.Checkpoint
	if cp == nil {
		return nil, fmt.Errorf("runview: rewind: run %s has no checkpoint — nothing to rewind", spec.RunID)
	}
	sourcePath := spec.SourcePath
	if sourcePath == "" {
		sourcePath = resolveWorkflowPath(run)
	}
	if sourcePath == "" {
		return nil, fmt.Errorf("runview: rewind: run %s has no workflow source path — pass one explicitly", spec.RunID)
	}
	// ONE resolution of "the program as it is now", shared by the compile
	// below and the --auto diff. They must be the same artifact: a pivot
	// named in one program and applied to another drops the wrong nodes.
	currentPath := currentSourcePath(spec, sourcePath)
	wf, _, err := CompileWorkflowWithHash(currentPath, run.WorkDir, run.Trust)
	if err != nil {
		return nil, fmt.Errorf("compile workflow %s (needed to resolve what is downstream of %q): %w", currentPath, spec.NodeID, err)
	}
	executed := map[string]bool{}
	for id := range cp.Outputs {
		executed[id] = true
	}
	if cp.Parallel != nil {
		for _, branch := range cp.Parallel.Branches {
			if branch != nil {
				for id := range branch.Outputs {
					executed[id] = true
				}
			}
		}
	}
	if cp.NodeID != "" {
		executed[cp.NodeID] = true
	}
	pivot := spec.NodeID
	var changes []DeclChange
	autoTargeted := false
	if pivot == "" {
		pivot, changes, err = resolveAutoPivotForRun(run, currentPath, spec.SourcePath != "" || spec.CurrentSourcePath != "", wf, executed)
		if err != nil {
			return nil, err
		}
		autoTargeted = true
	}
	if _, ok := wf.Nodes[pivot]; !ok {
		return nil, fmt.Errorf("runview: rewind: node %q is not in workflow %s", pivot, currentPath)
	}
	if !executed[pivot] {
		return nil, fmt.Errorf("%w: %q (reached: %s)", ErrRewindNodeNotReached, pivot, joinSorted(setKeys(executed)))
	}
	promotedFrom := ""
	if router := fanOutRouterFor(wf, pivot); router != "" && router != pivot {
		promotedFrom, pivot = pivot, router
	}
	return &RewindPivot{NodeID: pivot, EntryNodeID: wf.Entry, PromotedFrom: promotedFrom, AutoTargeted: autoTargeted, Changes: changes}, nil
}

// RewindResult is the response shape returned to HTTP / CLI callers.
type RewindResult struct {
	RunID string `json:"run_id"`
	// FromNode is the checkpoint anchor the run carried before the
	// rewind ("" when it had no checkpoint).
	FromNode string `json:"from_node,omitempty"`
	// NodeID is the new checkpoint anchor — the node resume re-executes.
	NodeID string `json:"node_id"`
	// DroppedNodes lists the nodes whose outputs were invalidated,
	// sorted. Always contains NodeID.
	DroppedNodes []string `json:"dropped_nodes"`
	// TombstonedArtifacts lists the dropped nodes whose published
	// artifact was superseded by a `rewound` marker version, sorted.
	TombstonedArtifacts []string `json:"tombstoned_artifacts,omitempty"`
	// OrphanedChildRuns lists child run ids the dropped subbot nodes had
	// spawned and were still pointing at. The pointer is released so the
	// replay launches a fresh child; the runs themselves are left alone
	// (an in-flight one keeps going — cancel it if it is burning budget).
	OrphanedChildRuns []string `json:"orphaned_child_runs,omitempty"`
	// Files reports the workspace half of the rewind: whether it was
	// restored, to which snapshot, the revert commit, the backup ref
	// banking the pre-revert state, and — importantly — why it was
	// skipped when it was.
	Files *FileRevertResult `json:"files,omitempty"`
	// Status is the run's status after the rewind (always resumable).
	Status string `json:"status"`
	// AutoTargeted reports that NodeID was derived from the source diff
	// rather than supplied by the caller.
	AutoTargeted bool `json:"auto_targeted,omitempty"`
	// PromotedFrom is set when the requested pivot sat inside a fan-out
	// body and NodeID was promoted to the router orchestrating it, so
	// every parallel execution of that node replays instead of one.
	PromotedFrom string `json:"promoted_from,omitempty"`
	// Changes lists the workflow-source differences that selected the
	// pivot. Populated only for an --auto rewind — it is what lets the
	// operator confirm the tool understood the edit.
	Changes []DeclChange `json:"changes,omitempty"`
}

// rewindableStatuses are the statuses an in-place rewind accepts. A
// `running` run is deliberately excluded: its engine owns the checkpoint
// and would overwrite the rewind at its next node boundary. Cancel or
// pause it first.
//
// `failed` is included: a run that reached the DSL fail node is terminal
// (no auto-resume — the graph deliberately abandoned it, which is not the
// same as "it crashed"), but its checkpoint is preserved, so an explicit
// operator rewind can still recover it. Runs failed BEFORE that
// preservation existed carry no checkpoint and are rejected one check
// later with "nothing to rewind".
var rewindableStatuses = []store.RunStatus{
	store.RunStatusFailed,
	store.RunStatusFailedResumable,
	store.RunStatusCancelled,
	store.RunStatusPausedOperator,
	store.RunStatusPausedWaitingHuman,
	store.RunStatusQueued,
}

// IsRewindableRun reports the recovery capability exposed by Rewind. Keep
// this separate from RunStatus.IsTerminal and Resume eligibility: a DSL fail
// node intentionally stops execution, but its checkpoint can still be moved
// to an earlier node. Callers use this to avoid presenting `failed` as
// irrecoverable merely because a bare Resume would be rejected.
func IsRewindableRun(run *store.Run) bool {
	return run != nil && run.Checkpoint != nil && isRewindableStatus(run.Status)
}

// Rewind re-anchors an existing run's checkpoint on an already-executed
// node and invalidates every output downstream of it, so the next Resume
// re-executes from there without replaying the upstream nodes that were
// already paid for.
//
// It is the iteration counterpart of Fork: same "restart at node N"
// effect, but on the SAME run id, because the operator is fixing a
// misconfiguration rather than exploring an alternative. See
// docs/resume.md § Rewind.
//
// A successful rewind parks the run in `paused_operator` with an
// explicit-resume marker. The runner drops stale cloud launch deliveries while
// that marker is set, so the normal paused state does not race the operator's
// .bot edit; a real Resume consumes it when it claims the run as running.
//
// SCOPE: this rewinds ENGINE state (checkpoint outputs), the store
// artifacts those nodes published, their subbot child pointers, and — for
// a run with an isolated worktree — the workspace files, reverted to the
// state the pivot started from. It does NOT undo external effects (board
// cards, forge comments, pushed commits, already-launched child runs).
//
// A run WITHOUT a worktree keeps its files: its workspace is the
// operator's live tree, which iterion deliberately does not snapshot
// (doing so would stage the operator's own work through `git add -A`).
// Those runs get a populated Files.SkipReason rather than silence.
func (s *Service) Rewind(ctx context.Context, spec RewindSpec) (*RewindResult, error) {
	if spec.RunID == "" {
		return nil, errors.New("runview: rewind: run_id is required")
	}
	if spec.NodeID == "" && !spec.Auto {
		return nil, errors.New("runview: rewind: node_id is required (or set auto to derive it from the source diff)")
	}
	// Validated HERE, before anything is claimed or written, not only at
	// the CLI and HTTP edges. An unrecognised value would otherwise fall
	// through every equality test and land on the full restore — the
	// widest blast radius, chosen by a typo, on the run shape where the
	// workspace is the operator's own checkout.
	if _, perr := ParseRestoreScope(string(spec.RestoreScope)); perr != nil {
		return nil, perr
	}
	run, err := s.store.LoadRun(ctx, spec.RunID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if err := spec.ExpectOrigin.Verify(run); err != nil {
		return nil, fmt.Errorf("runview: rewind: %w", err)
	}
	if run.Worktree && spec.RestoreScope == RestoreScopeProduced && !spec.KeepFiles {
		// Refused UP FRONT, before anything is claimed or written. git is
		// the mechanism for a worktree run and it has exactly one breadth
		// — `read-tree --reset` plus `clean -fd` is the whole tree — so
		// this request cannot be honoured, and quietly substituting the
		// MAXIMAL blast radius for a request to narrow it is the one
		// behaviour this feature must not have.
		//
		// Failing beats proceeding with the file half skipped: the
		// checkpoint would be re-anchored and the artifacts invalidated
		// while the worktree still held the node's own production, which
		// is exactly the replay-on-top-of-itself a rewind exists to
		// prevent. Both inputs are known here, so the operator can pick
		// again with nothing to undo.
		return nil, fmt.Errorf(
			"%w: --restore-scope produced is not available for a run with an isolated worktree — "+
				"git reverts the whole tree or none of it; use --restore-scope full to revert it, or none to leave it",
			ErrRewindScopeUnavailable)
	}
	if !isRewindableStatus(run.Status) {
		return nil, fmt.Errorf("%w: %s (rewindable: %s)",
			ErrRewindNotRewindable, run.Status, joinStatuses(rewindableStatuses))
	}
	// A paused run is rewindable because no engine holds it; one its runner
	// keeps warm (ADR-183) still has a live sandbox behind it. Its runner
	// parks it first, and the rewind reads the run the park left.
	if run.WarmHoldLive(time.Now()) {
		if run, err = s.parkWarmBeforeMutation(ctx, run); err != nil {
			return nil, fmt.Errorf("runview: rewind: %w", err)
		}
		if err := spec.ExpectOrigin.Verify(run); err != nil {
			return nil, fmt.Errorf("runview: rewind: %w", err)
		}
		if run.WarmHoldLive(time.Now()) {
			return nil, fmt.Errorf("runview: rewind: %w: run %s is held warm again", ErrRunHeldWarm, run.ID)
		}
		if !isRewindableStatus(run.Status) {
			return nil, fmt.Errorf("%w: %s (rewindable: %s)",
				ErrRewindNotRewindable, run.Status, joinStatuses(rewindableStatuses))
		}
	}
	cp := run.Checkpoint
	if cp == nil {
		return nil, fmt.Errorf("runview: rewind: run %s has no checkpoint — nothing to rewind", spec.RunID)
	}
	// Compile the CURRENT source to learn the topology. Deliberately no
	// workflow-hash check: rewinding after editing the .bot is the
	// primary use case, and the hash guard belongs to resume (--force),
	// which is where the operator asserts the edit is compatible.
	sourcePath := spec.SourcePath
	if sourcePath == "" {
		sourcePath = resolveWorkflowPath(run)
	}
	if sourcePath == "" {
		return nil, fmt.Errorf("runview: rewind: run %s has no workflow source path — pass one explicitly", spec.RunID)
	}
	// ONE resolution of "the program as it is now", shared by this compile,
	// its revision and the --auto diff below. sourcePath keeps its OTHER
	// job — the file the workspace revert must leave alone — and the two
	// diverge exactly when a stored bot's current version had to be
	// materialized somewhere else.
	currentPath := currentSourcePath(spec, sourcePath)
	wf, currentRevision, _, err := CompileWorkflowPath(currentPath, run.WorkDir, run.Trust)
	if err != nil {
		return nil, fmt.Errorf("compile workflow %s (needed to resolve what is downstream of %q): %w",
			currentPath, spec.NodeID, err)
	}
	// Nodes this run actually executed — the search space for --auto and
	// the validity domain for an explicit --node.
	executed := map[string]bool{}
	for id := range cp.Outputs {
		executed[id] = true
	}
	// Branch outputs have not reached cp.Outputs before convergence. Include
	// every durable branch cursor so an in-flight body node is a valid explicit
	// or --auto pivot; fanOutRouterFor below still promotes it to the router and
	// applyRewind discards the whole Parallel checkpoint before replay.
	if cp.Parallel != nil {
		for _, branch := range cp.Parallel.Branches {
			if branch == nil {
				continue
			}
			for id := range branch.Outputs {
				executed[id] = true
			}
		}
	}
	if cp.NodeID != "" {
		executed[cp.NodeID] = true
	}

	pivot := spec.NodeID
	var changes []DeclChange
	autoTargeted := false
	if pivot == "" {
		pivot, changes, err = resolveAutoPivotForRun(run, currentPath, spec.SourcePath != "" || spec.CurrentSourcePath != "", wf, executed)
		if err != nil {
			return nil, err
		}
		autoTargeted = true
	}

	if _, ok := wf.Nodes[pivot]; !ok {
		return nil, fmt.Errorf("runview: rewind: node %q is not in workflow %s", pivot, currentPath)
	}
	// The pivot must be a node the run actually reached. Without this a
	// typo silently parks the run on a node that never ran, and the
	// resume then fails deep in the engine with a much worse message.
	//
	// Checked BEFORE the fan-out promotion below: a router does not always
	// record an output of its own, so validating the promoted anchor would
	// reject a perfectly good rewind. The body node having executed is
	// proof enough that its router did.
	if !executed[pivot] {
		return nil, fmt.Errorf("%w: %q (reached: %s)",
			ErrRewindNodeNotReached, pivot, joinSorted(setKeys(executed)))
	}
	// A pivot inside a fan-out body is promoted to the router that
	// orchestrates it. The checkpoint keeps one output per node id, so N
	// parallel executions of a body node collapse to a single entry;
	// anchoring on the node would replay it once, linearly, with no `each`
	// context — testing one iteration instead of all of them, silently.
	// Re-running every instance is only expressible as "re-run the
	// fan-out".
	promotedFrom := ""
	if router := fanOutRouterFor(wf, pivot); router != "" && router != pivot {
		promotedFrom, pivot = pivot, router
		if s.logger != nil {
			s.logger.Info("rewind: %q is inside the fan-out of %q — anchoring on the router so every parallel execution replays",
				promotedFrom, pivot)
		}
	}
	if spec.ExpectedPivot != "" && pivot != spec.ExpectedPivot {
		return nil, fmt.Errorf("runview: rewind pivot changed: got %q, expected %q", pivot, spec.ExpectedPivot)
	}

	dropped, invalidated := downstreamOf(wf, pivot, cp.Outputs)
	fromNode := cp.NodeID

	// Validate only the artifacts that survive this rewind. Checking the
	// pivot/downstream artifacts would make a changed publish name or schema
	// block the very recovery operation that tombstones them. Retained
	// artifacts still fail closed under enforce unless the operator supplied
	// the explicit source-change override.
	ignoredArtifacts := make(map[string]bool, len(invalidated))
	for _, id := range invalidated {
		ignoredArtifacts[id] = true
	}
	// applyRewind always discards the in-flight parallel invocation. Validate
	// the checkpoint that will actually survive, otherwise a branch removed by
	// the edited workflow can block the operation on provenance that is about
	// to be deleted. Retained trunk revisions remain fail-closed.
	validationRun := *run
	validationCheckpoint := *cp
	validationCheckpoint.Parallel = nil
	validationRun.Checkpoint = &validationCheckpoint
	if err := runtime.ValidateCheckpointArtifactAvailabilityExcept(ctx, s.store, &validationRun, ignoredArtifacts); err != nil {
		return nil, err
	}
	if err := runtime.ValidateArtifactContractsExcept(ctx, s.store, &validationRun, wf, currentRevision, spec.Force || autoTargeted, ignoredArtifacts); err != nil {
		return nil, err
	}

	// Claim the run BEFORE touching anything, the workspace included. The
	// CAS exists to make a concurrent resume safe; reverting first defeats
	// it, because the restore would already have run inside a workspace an
	// engine is actively writing to before we discovered we lost the race.
	// The original justification for going second — "a revert failure
	// leaves engine state untouched" — holds here too: `cancelled`
	// preserves the checkpoint, so a revert failure after the claim leaves
	// a resumable run carrying its pre-rewind state.
	// Claim the exact document we inspected, not merely a status shared by
	// several attempts. The successful save advances run.CASVersion for the
	// final write, so a concurrent cancel/resume or metadata edit is detected.
	run.Status = store.RunStatusCancelled
	run.Error = ""
	run.FailureCode = ""
	now := time.Now().UTC()
	run.UpdatedAt = now
	run.FinishedAt = &now
	if err := s.store.SaveRun(ctx, run); err != nil {
		return nil, fmt.Errorf("claim run for rewind: %w", err)
	}
	if err := runtime.RestoreReclaimedWorktree(ctx, s.store, run); err != nil {
		return nil, err
	}

	scope := spec.RestoreScope
	if spec.KeepFiles {
		scope = RestoreScopeNone
	}
	files := &FileRevertResult{Scope: string(RestoreScopeNone), SkipReason: "restore scope is \"none\" — the workspace was left exactly as it stands"}
	if scope != RestoreScopeNone {
		files, err = s.revertWorkspace(run, wf, cp, pivot, sourcePath, scope)
		if err != nil {
			return nil, err
		}
	}

	// Reserve the tombstone versions BEFORE persisting the checkpoint,
	// but write the artifacts AFTER. WriteArtifact updates
	// Run.ArtifactIndex inside run.json, so writing first and saving the
	// run second would clobber that index with our stale in-memory copy.
	tombstones := s.planArtifactTombstones(ctx, run.ID, cp, invalidated)

	// Release the subbot child pointers of the dropped nodes. Without
	// this the rewind is silently a no-op for subbots: ReattachSubbotChild
	// consults ONLY run.SubbotChildren and the child's status — never the
	// parent's checkpoint (ADR-084 rejected the checkpoint as its home,
	// since a parked subbot node has not finished) — and it runs before
	// the child .bot is even compiled. So a re-executed subbot node would
	// adopt the pre-rewind child and its output, and the edited child
	// workflow would never run.
	//
	// The happy path already cleared the pointer when the child finished;
	// what survives is exactly the interesting case — a child still
	// parked on a human gate, or in flight.
	orphaned := detachSubbotChildren(run, invalidated)

	// Capture persist blobs to delete AFTER the checkpoint lands
	// without those refs (ADR-089).
	dropSessionRefs, dropPauseRef := collectDroppedSessionRefs(cp, dropped, invalidated)

	applyRewind(cp, wf, pivot, dropped, invalidated)
	runtime.CompactCheckpointArtifactValues(cp)
	for _, ts := range tombstones {
		// The engine writes a node's next artifact at
		// ArtifactVersions[node] and then increments
		// (pkg/runtime/engine_exec.go), so the tombstone must reserve its
		// slot — otherwise re-execution overwrites the marker and the
		// "supersede" silently becomes a delete.
		cp.ArtifactVersions[ts.nodeID] = ts.version + 1
	}

	retiredCorrections := retireOutputCorrections(run, invalidated, time.Now().UTC())
	run.Status = store.RunStatusPausedOperator
	run.ResumeRequiresExplicit = true
	// Clear the stale failure message AND its typed code: the run is no
	// longer "failed at verify", it is parked at the pivot awaiting a
	// fresh execution — a synthetic parking carries no failure
	// classification (ADR-095), and SaveRun below is a full-document
	// overwrite that would otherwise resurrect the pre-claim code.
	run.Error = ""
	run.FailureCode = ""
	run.Checkpoint = cp
	now = time.Now().UTC()
	run.UpdatedAt = now
	// Stamp the rewind epoch so the resume-side helper
	// advancePastAnsweredHumanNodeOnResume (pkg/runtime) refuses to reuse
	// an interaction whose AnsweredAt is older than this rewind — the
	// fact that gates a stale-answer replay of the pivot's human gate
	// (#1435 gate finding Rac891d). The retire step below is the sibling
	// layer: the answered blocking-pause interaction on the pivot is
	// marked retired so the check has TWO independent refusals to cross.
	run.LastRewindAt = &now
	// The claim stamped FinishedAt and advanced the version. SaveRun refuses
	// if another writer changed the run while the rewind was being prepared.

	// A successful rewind is parked, so clear the temporary claim timestamp.
	run.FinishedAt = nil
	if err := s.store.SaveRun(ctx, run); err != nil {
		return nil, fmt.Errorf("save rewound run: %w", err)
	}
	// SaveRun includes the checkpoint in its version-checked replacement.
	// A second, unconditional SaveCheckpoint would overwrite an engine
	// checkpoint written by a resume that starts after this save.
	if bss := store.AsBackendSessionStore(s.store); bss != nil {
		for _, ref := range dropSessionRefs {
			_ = bss.DeleteBackendSession(ctx, run.ID, ref)
		}
		if dropPauseRef != "" {
			_ = bss.DeleteBackendSession(ctx, run.ID, dropPauseRef)
		}
	}

	tombstoned := s.writeArtifactTombstones(ctx, run.ID, pivot, tombstones)

	// Retire the async questions the invalidated nodes posted. ADR-081's
	// pair is level-triggered against the STORE, so clearing the checkpoint
	// pointer alone leaves them live: the replayed await_answers would
	// park on the union of its new questions and these abandoned ones, or
	// fold pre-rewind answers into its output.
	//
	// Keyed on `invalidated`, not `dropped`: a node that posted questions
	// and then failed mid-execution — the canonical failed_resumable state
	// a rewind is invoked on — has no output, so the output-filtered set
	// would skip exactly the node whose questions are still pending. Same
	// argument detachSubbotChildren and the NodeAttempts clear rest on.
	retireNodes := map[string]bool{}
	for _, id := range invalidated {
		retireNodes[id] = true
	}
	// includeBlocking: rewind also retires the invalidated nodes'
	// answered blocking-pause interactions (Kind == "") — the sibling
	// layer of Run.LastRewindAt for the class the gate's Rac891d
	// finding named. Without this, a rewind onto a human gate would
	// leave its previously-answered interaction alive, and the resume-
	// side advance helper (pkg/runtime) would pick up the stale
	// answers on the very node the operator rewound to reconsider.
	if n, rerr := store.RetireInteractions(ctx, s.store, run.ID, retireNodes, true); rerr != nil {
		if s.logger != nil {
			s.logger.Warn("rewind: retire interactions for %s: %v", run.ID, rerr)
		}
	} else if n > 0 && s.logger != nil {
		s.logger.Info("rewind: retired %d abandoned question(s)", n)
	}

	// Append-only audit. events.jsonl is never truncated — the dropped
	// nodes' original records stay, and this marker explains why they
	// are about to appear a second time.
	if _, err := s.store.AppendEvent(ctx, run.ID, store.Event{
		Type:   store.EventRunRewound,
		RunID:  run.ID,
		NodeID: pivot,
		Data: map[string]any{
			"from_node":                  fromNode,
			"to_node":                    pivot,
			"dropped_nodes":              dropped,
			"tombstoned_artifacts":       tombstoned,
			"orphaned_child_runs":        orphaned,
			"retired_output_corrections": retiredCorrections,
			"promoted_from":              promotedFrom,
			"files_reverted":             files.Reverted,
			"files_ref":                  files.Ref,
			"files_revert_commit":        files.RevertCommit,
			"files_backup_ref":           files.BackupRef,
			"files_skip_reason":          files.SkipReason,
			// The audit trail has to answer "what did that rewind take
			// from me". A remote or agent-driven rewind never sees the
			// CLI's stderr, so counts that live only in the printer are
			// counts nobody can go back to.
			"files_restore_scope": files.Scope,
			"files_scope_count":   files.ScopeCount,
			"files_overwritten":   files.OverwrittenCount,
			"files_left_in_place": files.LeftInPlaceCount,
			// The NAMES too, not only the tallies: "3 files were
			// overwritten" is not an answer to "what did that rewind take
			// from me", and the CLI's stderr — where the names do appear —
			// never runs for an API- or agent-driven rewind. Capped at
			// ReportPathCap, the counts above stay exact.
			"files_overwritten_paths":   files.Overwritten,
			"files_left_in_place_paths": files.LeftInPlace,
			"receipt_id":                spec.ReceiptID,
		},
	}); err != nil && s.logger != nil {
		// Best-effort: the state mutation already landed and is the
		// authority. Losing the marker degrades the audit trail, it
		// does not corrupt the run.
		s.logger.Warn("rewind: append run_rewound event for %s: %v", run.ID, err)
	}
	if s.logger != nil {
		s.logger.Info("rewind: run %s re-anchored %q → %q, dropped %d node output(s), superseded %d artifact(s), released %d child run(s)",
			run.ID, fromNode, pivot, len(dropped), len(tombstoned), len(orphaned))
	}

	return &RewindResult{
		RunID:               run.ID,
		FromNode:            fromNode,
		NodeID:              pivot,
		DroppedNodes:        dropped,
		TombstonedArtifacts: tombstoned,
		OrphanedChildRuns:   orphaned,
		Files:               files,
		Status:              string(store.RunStatusPausedOperator),
		AutoTargeted:        autoTargeted,
		PromotedFrom:        promotedFrom,
		Changes:             changes,
	}, nil
}

// retireOutputCorrections removes correction episodes owned by nodes whose
// execution is explicitly discarded. Keeping those terminal ledgers live
// would make the replay inherit an exhausted/unchanged verdict from the old
// execution. The archived copy preserves paid-call accounting and diagnostics.
func retireOutputCorrections(run *store.Run, invalidated []string, retiredAt time.Time) int {
	if run == nil || len(run.OutputCorrections) == 0 || len(invalidated) == 0 {
		return 0
	}
	nodes := make(map[string]bool, len(invalidated))
	for _, nodeID := range invalidated {
		nodes[nodeID] = true
	}
	keys := make([]string, 0, len(run.OutputCorrections))
	for key, episode := range run.OutputCorrections {
		if nodes[episode.NodeID] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		episode := run.OutputCorrections[key]
		episode.RetiredAt = &retiredAt
		episode.RetiredReason = "rewind"
		run.OutputCorrectionHistory = append(run.OutputCorrectionHistory, episode)
		delete(run.OutputCorrections, key)
	}
	return len(keys)
}

// applyRewind mutates cp in place: re-anchor on nodeID and invalidate
// the dropped nodes' state.
//
// What is deliberately NOT reset, and why:
//   - Budget counters (tokens / cost / iterations / elapsed) and
//     CostUSDTotal: resume never resets them either. A rewind that
//     refunded spend would make "rewind + resume" an unbounded way
//     around max_cost_usd. Raise the cap on the resume instead.
//   - LoopCounters: same argument for max_iterations. An exhausted loop
//     stays exhausted; grant more with resume's --max-iterations.
//   - LoopPreviousOutput / LoopCurrentOutput: the pivot may legitimately
//     read {{loop.<name>.previous_output}} on its first re-execution.
//   - SelectedIncoming and SettledIncoming of the PIVOT: the last visit's
//     selected edges — and the floor a stabilized fan-out left it — are what
//     the re-execution should rebuild from. Every INVALIDATED node below it
//     is cleared, including the ones that never produced an output and so
//     never appear in `dropped`. A graph edit that invalidates the pivot's
//     identities is handled at resolve time (untracked fallback for the
//     selection, per-edge revalidation for the floor).
func applyRewind(cp *store.Checkpoint, wf *ir.Workflow, nodeID string, dropped, invalidated []string) {
	cp.NodeID = nodeID
	// From this point the checkpoint's (possibly empty) revision map is an
	// explicit post-rewind snapshot. Do not let a later resume resurrect
	// invalidated producers through the run-level ArtifactIndex fallback.
	if cp.ArtifactVersions == nil {
		cp.ArtifactVersions = map[string]int{}
	}
	// `invalidated`, not `dropped`, and never the pivot. `dropped` is the
	// REPORTING set — it is filtered on "has an output" and it always
	// contains the pivot, so using it here did the exact opposite of what
	// the contract above promises: it erased the pivot's own incoming state
	// (which the re-execution rebuilds from) while leaving behind the state
	// of every downstream node the run never reached.
	for _, id := range invalidated {
		if id == nodeID {
			continue
		}
		delete(cp.SelectedIncoming, id)
		delete(cp.SettledIncoming, id)
	}
	if !cp.ArtifactsKnown {
		cp.Artifacts = make(map[string]map[string]any)
		cp.ArtifactOwners = make(map[string]string)
		nodeIDs := make([]string, 0, len(cp.Outputs))
		for id := range cp.Outputs {
			nodeIDs = append(nodeIDs, id)
		}
		sort.Strings(nodeIDs)
		for _, id := range nodeIDs {
			if node, present := wf.Nodes[id]; present {
				if logicalRef := ir.NodePublish(node); logicalRef != "" {
					cp.Artifacts[logicalRef] = cp.Outputs[id]
					cp.ArtifactOwners[logicalRef] = id
				}
			}
		}
		newestRevision := make(map[string]int)
		for _, revision := range cp.ArtifactRevisions {
			if version, present := newestRevision[revision.NodeID]; !present || revision.Version > version {
				newestRevision[revision.NodeID] = revision.Version
			}
		}
		for logicalRef, revision := range cp.ArtifactRevisions {
			// Outputs contains only the producer's newest value. Older logical
			// aliases require their immutable body and cannot safely be rebuilt
			// from that value during a legacy rewind.
			if revision.Version != newestRevision[revision.NodeID] {
				continue
			}
			if output, present := cp.Outputs[revision.NodeID]; present {
				cp.Artifacts[logicalRef] = output
				cp.ArtifactOwners[logicalRef] = revision.NodeID
				revision.Unverified = true
				cp.ArtifactRevisions[logicalRef] = revision
			}
		}
	} else {
		if cp.Artifacts == nil {
			cp.Artifacts = make(map[string]map[string]any)
		}
		if cp.ArtifactOwners == nil {
			cp.ArtifactOwners = make(map[string]string)
		}
		for logicalRef, revision := range cp.ArtifactRevisions {
			if _, present := cp.Artifacts[logicalRef]; present && cp.ArtifactOwners[logicalRef] == "" {
				cp.ArtifactOwners[logicalRef] = revision.NodeID
			}
		}
		nodeIDs := make([]string, 0, len(cp.Outputs))
		for id := range cp.Outputs {
			nodeIDs = append(nodeIDs, id)
		}
		sort.Strings(nodeIDs)
		publisherOwners := make(map[string]string)
		ambiguousPublishers := make(map[string]bool)
		for _, id := range nodeIDs {
			if node, present := wf.Nodes[id]; present {
				logicalRef := ir.NodePublish(node)
				if logicalRef == "" {
					continue
				}
				if publisherOwners[logicalRef] != "" {
					ambiguousPublishers[logicalRef] = true
					continue
				}
				publisherOwners[logicalRef] = id
			}
		}
		for logicalRef, owner := range publisherOwners {
			if _, exposed := cp.Artifacts[logicalRef]; exposed && cp.ArtifactOwners[logicalRef] == "" && !ambiguousPublishers[logicalRef] {
				cp.ArtifactOwners[logicalRef] = owner
			}
		}
		// A short-lived checkpoint format persisted artifact values before it
		// persisted ownership. Recover only unique value matches while all node
		// outputs are still present, so invalidation cannot retain a stale value.
		for logicalRef, artifact := range cp.Artifacts {
			if cp.ArtifactOwners[logicalRef] != "" {
				continue
			}
			owner := ""
			matches := 0
			for id, output := range cp.Outputs {
				if !runtime.ArtifactValuesEqual(artifact, output) {
					continue
				}
				matches++
				if matches > 1 {
					break
				}
				owner = id
			}
			if matches == 1 {
				cp.ArtifactOwners[logicalRef] = owner
			}
		}
	}
	invalidatedNodes := make(map[string]bool, len(invalidated))
	for _, id := range invalidated {
		invalidatedNodes[id] = true
	}
	removedLogicalRefs := make(map[string]bool)
	// If a compatibility checkpoint has neither ownership nor exact revision
	// metadata, duplicate output values make ownership inference ambiguous. A
	// value that could have come from an invalidated node must be discarded:
	// keeping it would let resume re-attribute stale work to a retained node.
	for logicalRef, artifact := range cp.Artifacts {
		if cp.ArtifactOwners[logicalRef] != "" {
			continue
		}
		if _, exact := cp.ArtifactRevisions[logicalRef]; exact {
			continue
		}
		for _, id := range invalidated {
			output, present := cp.Outputs[id]
			if !present || !runtime.ArtifactValuesEqual(artifact, output) {
				continue
			}
			delete(cp.Artifacts, logicalRef)
			delete(cp.ArtifactOwners, logicalRef)
			delete(cp.ArtifactRevisions, logicalRef)
			removedLogicalRefs[logicalRef] = true
			break
		}
	}
	for logicalRef, owner := range cp.ArtifactOwners {
		if invalidatedNodes[owner] {
			delete(cp.Artifacts, logicalRef)
			delete(cp.ArtifactOwners, logicalRef)
			removedLogicalRefs[logicalRef] = true
		}
	}
	for _, id := range invalidated {
		for logicalRef, revision := range cp.ArtifactRevisions {
			if revision.NodeID == id {
				delete(cp.Artifacts, logicalRef)
				delete(cp.ArtifactOwners, logicalRef)
				delete(cp.ArtifactRevisions, logicalRef)
				removedLogicalRefs[logicalRef] = true
			}
		}
	}
	for _, id := range dropped {
		delete(cp.Outputs, id)
	}
	// If the invalidated node shadowed another retained publisher of the same
	// logical artifact, expose the surviving upstream value for the replay.
	// Its physical revision is unknown because the checkpoint stores only the
	// selected binding, so ownership is restored without inventing provenance.
	retainedNodeIDs := make([]string, 0, len(cp.Outputs))
	for id := range cp.Outputs {
		retainedNodeIDs = append(retainedNodeIDs, id)
	}
	sort.Strings(retainedNodeIDs)
	for _, id := range retainedNodeIDs {
		node, present := wf.Nodes[id]
		if !present {
			continue
		}
		logicalRef := ir.NodePublish(node)
		if logicalRef == "" || !removedLogicalRefs[logicalRef] {
			continue
		}
		cp.Artifacts[logicalRef] = cp.Outputs[id]
		cp.ArtifactOwners[logicalRef] = id
		delete(cp.ArtifactRevisions, logicalRef)
	}
	cp.ArtifactRevisionsKnown = true
	cp.ArtifactsKnown = true
	// Recovery budgets clear over the UNFILTERED set: a node that failed
	// has attempts recorded and no output, so keying this on `dropped`
	// would leave the budget of the very node that failed untouched.
	for _, id := range invalidated {
		// A re-executed node gets a fresh recovery budget: it is being
		// replayed because the WORKFLOW changed, so attempts spent
		// against the old definition should not count against it — nor
		// the streak of identical failures its old command left.
		delete(cp.NodeAttempts, id)
		delete(cp.NodeFailureStreaks, id)
	}
	// Any pending interaction belonged to the node the run was parked
	// on, which is at or downstream of the pivot. Carrying it over would
	// make the resume try to answer a question the rewound run never
	// asked.
	cp.InteractionID = ""
	cp.InteractionQuestions = nil
	// A pivot inside a fan-out is promoted to its router so every branch is
	// replayed as one unit. Keeping its durable branch cursors would turn that
	// replay into an immediate cache hit (and could retain an obsolete human
	// interaction), so rewind always starts a fresh parallel invocation.
	cp.Parallel = nil
	// Drop backend rehydration so the pivot restarts from a clean
	// conversation. Fork pins these from a turn checkpoint because it
	// resumes mid-turn; a rewind wants the node re-run from scratch
	// against the edited prompt — replaying the old conversation would
	// carry the very context the operator is trying to change.
	cp.BackendName = ""
	cp.BackendSessionID = ""
	cp.BackendSessionFingerprint = ""
	cp.BackendConversation = nil
	cp.BackendPermissionInput = nil
	cp.BackendPendingToolUseID = ""
	cp.BackendSessionStranded = false
	cp.BackendSessionStateRef = ""
	if cp.NodeSessions != nil {
		for _, id := range dropped {
			delete(cp.NodeSessions, id)
		}
		for _, id := range invalidated {
			delete(cp.NodeSessions, id)
		}
	}
}

func collectDroppedSessionRefs(cp *store.Checkpoint, dropped, invalidated []string) ([]string, string) {
	if cp == nil {
		return nil, ""
	}
	drop := map[string]bool{}
	for _, id := range dropped {
		drop[id] = true
	}
	for _, id := range invalidated {
		drop[id] = true
	}
	var refs []string
	for id, slot := range cp.NodeSessions {
		if drop[id] && slot.StateRef != "" {
			refs = append(refs, slot.StateRef)
		}
	}
	return refs, cp.BackendSessionStateRef
}

// detachSubbotChildren removes, from the run's in-memory SubbotChildren
// map, every entry belonging to a dropped node, and returns the child
// run ids released (sorted, deduped). The caller persists the run
// afterwards, so the removal rides the same SaveRun as the rest of the
// rewind rather than racing it through ClearSubbotChild.
//
// Key shape is the engine's (pkg/runtime/special_node.go:subbotReattachKey):
//
//	sanitize(<node id>[@<loop=iter;…>][#<branch id>])
//
// so a node's entries are its sanitized id alone, or that id followed by
// the '@' / '#' delimiter. Matching on the delimiter — not a bare prefix
// — is what keeps node "run" from stealing node "run_child"'s entries.
func detachSubbotChildren(run *store.Run, dropped []string) []string {
	if len(run.SubbotChildren) == 0 {
		return nil
	}
	prefixes := make(map[string]bool, len(dropped))
	for _, id := range dropped {
		prefixes[sanitizeSubbotKey(id)] = true
	}
	seen := map[string]bool{}
	var released []string
	for key, childID := range run.SubbotChildren {
		head := key
		if i := strings.IndexAny(key, "@#"); i >= 0 {
			head = key[:i]
		}
		if !prefixes[head] {
			continue
		}
		delete(run.SubbotChildren, key)
		if childID != "" && !seen[childID] {
			seen[childID] = true
			released = append(released, childID)
		}
	}
	if len(run.SubbotChildren) == 0 {
		run.SubbotChildren = nil
	}
	sort.Strings(released)
	return released
}

// sanitizeSubbotKey mirrors the engine's subbotKeySanitizer: '.' and '$'
// are illegal in a Mongo field name and the key becomes a map key on the
// parent run doc. Group-instantiated nodes carry dotted ids
// ("pr.check"), so this is load-bearing, not cosmetic.
var subbotKeyReplacer = strings.NewReplacer(".", "_", "$", "_")

func sanitizeSubbotKey(nodeID string) string { return subbotKeyReplacer.Replace(nodeID) }

// artifactTombstone is one reserved marker-version write.
type artifactTombstone struct {
	nodeID     string
	version    int
	supersedes int
}

// planArtifactTombstones decides which invalidated nodes have a published
// artifact that must be superseded, and reserves the version each marker
// will occupy.
//
// Why supersede rather than delete: Run.ArtifactIndex is what
// LoadLatestArtifact reads, and three consumers read through it — the
// run-completion webhook payload (pkg/notify), a parent reading a
// subbot's outputs back (pkg/runview/subbot.go), and the pipeline board's
// progress projection (pkg/server). Leaving the index pointing at the
// pre-rewind artifact makes those three serve output the checkpoint has
// already invalidated. Appending a marker version fixes that while
// keeping every earlier version on disk and readable, which is the same
// append-only contract events.jsonl follows.
func (s *Service) planArtifactTombstones(ctx context.Context, runID string, cp *store.Checkpoint, invalidated []string) []artifactTombstone {
	var out []artifactTombstone
	for _, id := range invalidated {
		latest, err := s.store.LoadLatestArtifact(ctx, runID, id)
		if err != nil || latest == nil {
			// No artifact published by this node — nothing to supersede.
			continue
		}
		if isRewoundArtifact(latest) {
			// Already superseded by an earlier rewind that was never
			// resumed; a second marker would add noise, not information.
			continue
		}
		next := cp.ArtifactVersions[id]
		if next <= latest.Version {
			next = latest.Version + 1
		}
		out = append(out, artifactTombstone{nodeID: id, version: next, supersedes: latest.Version})
	}
	return out
}

// writeArtifactTombstones performs the reserved writes and returns the
// node ids that were successfully superseded, sorted. Best-effort: the
// checkpoint is the authority and has already landed, so a failed marker
// write is logged rather than failing the whole rewind.
func (s *Service) writeArtifactTombstones(ctx context.Context, runID, pivot string, tombstones []artifactTombstone) []string {
	var done []string
	for _, ts := range tombstones {
		a := &store.Artifact{
			RunID:   runID,
			NodeID:  ts.nodeID,
			Version: ts.version,
			Labels:  []string{ArtifactLabelRewound},
			Data: map[string]any{
				"_rewound":     true,
				"_rewound_to":  pivot,
				"_supersedes":  ts.supersedes,
				"_rewound_at":  time.Now().UTC().Format(time.RFC3339),
				"_explanation": fmt.Sprintf("superseded by a rewind to %q; version %d holds the pre-rewind output", pivot, ts.supersedes),
			},
			WrittenAt: time.Now().UTC(),
		}
		if err := s.store.WriteArtifact(ctx, a); err != nil {
			if s.logger != nil {
				s.logger.Warn("rewind: supersede artifact %s/%s v%d: %v", runID, ts.nodeID, ts.version, err)
			}
			continue
		}
		done = append(done, ts.nodeID)
	}
	sort.Strings(done)
	return done
}

// isRewoundArtifact reports whether an artifact is a rewind marker.
func isRewoundArtifact(a *store.Artifact) bool {
	for _, l := range a.Labels {
		if l == ArtifactLabelRewound {
			return true
		}
	}
	return false
}

// downstreamOf computes the set of node ids whose outputs a rewind to
// pivot must invalidate, restricted to nodes that actually have a
// recorded output.
//
// The rule is `{pivot} ∪ (forward-reachable(pivot) \ backward-reachable(pivot))`.
//
// Subtracting the ancestors is what makes this correct in the presence
// of loops. In `implement -> verify -> implement as fix(3)`, `verify` is
// BOTH downstream and upstream of `implement`: it is reachable forward
// (implement→verify) and it can reach implement (the back-edge). Its
// output is exactly what `implement` reads back via
// {{loop.fix.previous_output}} / {{outputs.verify}} on re-entry, so
// dropping it would break the first re-execution with a missing
// reference. A node that can reach the pivot always ran before it and
// must survive.
//
// Over-dropping is as harmful as under-dropping here: a node whose
// output is deleted but which does not re-execute before something
// reads it resolves to nil, not to a re-run.
func downstreamOf(wf *ir.Workflow, pivot string, outputs map[string]map[string]any) (dropped, invalidated []string) {
	fwd := reachable(pivot, adjacency(wf, false))
	bwd := reachable(pivot, adjacency(wf, true))

	drop := map[string]bool{pivot: true}
	for id := range fwd {
		if !bwd[id] {
			drop[id] = true
		}
	}
	for id := range drop {
		invalidated = append(invalidated, id)
		// `dropped` is the REPORTING set: a downstream node the run never
		// reached has no output to drop, and listing it would
		// misrepresent the blast radius in the audit event.
		//
		// It is deliberately NOT the set used for cleanup. State that
		// outlives a node's output — a parked subbot child, a recovery
		// attempt counter — belongs precisely to nodes that did NOT
		// complete, so filtering on "has an output" would skip exactly
		// the ones that need clearing.
		if _, ok := outputs[id]; ok || id == pivot {
			dropped = append(dropped, id)
		}
	}
	sort.Strings(dropped)
	sort.Strings(invalidated)
	return dropped, invalidated
}

// adjacency builds the successor (or, reversed, predecessor) map of the
// workflow graph. Loop and foreach back-edges are included: they are
// real execution paths, and the ancestor subtraction in downstreamOf —
// not edge filtering — is what keeps cycles from over-dropping.
func adjacency(wf *ir.Workflow, reverse bool) map[string][]string {
	adj := make(map[string][]string, len(wf.Nodes))
	for _, e := range wf.Edges {
		if e == nil {
			continue
		}
		from, to := e.From, e.To
		if reverse {
			from, to = to, from
		}
		adj[from] = append(adj[from], to)
	}
	return adj
}

// reachable returns every node reachable from start, EXCLUDING start
// itself unless a cycle leads back to it.
func reachable(start string, adj map[string][]string) map[string]bool {
	seen := map[string]bool{}
	queue := append([]string(nil), adj[start]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		queue = append(queue, adj[id]...)
	}
	return seen
}

func isRewindableStatus(s store.RunStatus) bool {
	for _, ok := range rewindableStatuses {
		if s == ok {
			return true
		}
	}
	return false
}

func joinStatuses(ss []store.RunStatus) string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, string(s))
	}
	return strings.Join(out, ", ")
}

func setKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, present := range m {
		if present {
			out = append(out, k)
		}
	}
	return out
}

func joinSorted(ss []string) string {
	sort.Strings(ss)
	if len(ss) == 0 {
		return "none"
	}
	return strings.Join(ss, ", ")
}
