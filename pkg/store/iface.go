package store

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/SocialGouv/iterion/pkg/scripthost"
)

// Capabilities expose les caractéristiques optionnelles d'un backend
// pour permettre aux consommateurs (runview, server) de choisir le bon
// chemin de code (par exemple : utiliser fsnotify ou les change streams
// Mongo, demander un PID-file ou non).
//
// See cloud-ready plan §C.1.
type Capabilities struct {
	// LiveStream — true si le backend peut pousser les events en
	// temps-réel (filesystem fsnotify, Mongo change streams).
	LiveStream bool
	// CrossProcessLock — true si LockRun protège contre une autre
	// instance d'iterion accédant au même run (flock cross-process en
	// local, NATS KV en cloud).
	CrossProcessLock bool
	// PIDFile — true si le backend implémente PIDStore (filesystem
	// uniquement). Les call sites doivent type-asserter avant usage.
	PIDFile bool
	// GitWorktree — true si le backend supporte la finalisation de
	// worktree git. False en cloud (runner clone éphémère).
	GitWorktree bool
}

// RunStore est l'interface unique adoptée par les call sites externes.
// L'implémentation locale est *FilesystemRunStore (filesystem-backed,
// JSON sur disque). L'implémentation cloud sera *MongoRunStore (à
// venir, plan §F T-17).
//
// Toutes les méthodes I/O prennent un ctx context.Context pour
// permettre la cancellation/timeout côté cloud (Mongo+S3+NATS). Les
// implémentations filesystem ignorent ctx (ops synchrones disque)
// mais doivent quand même l'accepter pour respecter l'interface.
// Root() et Capabilities() sont des accesseurs déclaratifs et n'ont
// pas besoin de ctx.
type RunStore interface {
	// Lifecycle
	Root() string
	CreateRun(ctx context.Context, id, workflowName string, inputs map[string]any) (*Run, error)
	LoadRun(ctx context.Context, id string) (*Run, error)
	// SaveRun creates a version-zero document or replaces the loaded version.
	// A successful save advances r.CASVersion. ErrRunConflict means another
	// writer won; reload and reapply the edit rather than retrying the copy.
	// Of the store-owned identity it hands back r.CASVersion and r.BirthID,
	// never the execution epoch: the store mints one at a birth and renews
	// it on a status change or on a queued run's new queued_at without
	// reflecting it on r, so reload the run before building a
	// RunExecutionExpectation or RunOutcomeExpectation from it. Other fields
	// of r change in place: both twins clear what r's status does not carry
	// (failure code, end reason, pause pointer, await-answer waits), and
	// Mongo also restamps updated_at, the tenant and the format stamps and
	// adopts a live merge claim. Reload for the stored document.
	SaveRun(ctx context.Context, r *Run) error
	// ListRuns returns every run id in the store, oldest first. It is a
	// FULL SCAN on every backend — its cost follows the size of the store,
	// not the size of the answer (on Mongo: every run document read, seconds
	// of mongod CPU at ten thousand runs) — so it serves operator-driven
	// one-offs (inspect, migrate, bench), boot-time rebuilds, and the rare
	// request path that has no indexed question yet. The run listings have
	// one: they ask RunWindowObservingStore where the store implements it.
	// A periodic worker does not run it on its tick: it asks the store the
	// question it has (ListRunsBySourceIssue, ListDeliverableWatchers, …),
	// which an index answers; the two workers that still reach it do so on
	// a LOCAL store only — the orphan reconcile, which lists only with lock
	// authority, and pipeline admission, memoized and only while a ticket is
	// stuck. Ten replicas re-reading ten thousand run documents every twenty
	// seconds is what breaking that rule cost in production (#2636);
	// pkg/store's ListRuns caller ledger (listruns_callers_test.go) names
	// every caller with the reason its walk is acceptable.
	ListRuns(ctx context.Context) ([]string, error)

	// Run-tree reverse queries (T4b, refs #125). Both project run ids
	// only, sorted by created_at ascending (oldest first), and return
	// an empty slice (no error) when nothing matches.
	//
	// ListRunsBySourceIssue returns every run whose Source.IssueID equals
	// issueID — the card←run reverse edge, i.e. every run a native-kanban
	// card triggered. ListChildRuns returns every run whose ParentRunID
	// equals parentRunID — a run's shard/child subtree (child points UP
	// via ParentRunID; there is no children list on the parent).
	ListRunsBySourceIssue(ctx context.Context, issueID string) ([]string, error)
	ListChildRuns(ctx context.Context, parentRunID string) ([]string, error)

	// ListRunsBySchedule returns every run whose Source.ScheduleID
	// equals scheduleID — the schedule←run reverse edge the overlap
	// gate (pkg/schedgate) counts live runs through. Same projection
	// contract as the other reverse queries: ids only, created_at
	// ascending, empty slice (no error) when nothing matches or
	// scheduleID is empty.
	ListRunsBySchedule(ctx context.Context, scheduleID string) ([]string, error)

	// ListDeliverableWatchers returns every run carrying at least one
	// watched card (Run.WatchedIssueIDs non-empty) in a status a message
	// can be delivered to (WatchDeliverableStatuses) — the runs an issue
	// transition or an assistant sweep fans out to. Same projection
	// contract as the other reverse queries: ids only, created_at
	// ascending, empty slice (no error) when nothing matches. On the Mongo
	// backend a partial index over the runs that watch a card serves it, so
	// a sweep reads the live watchers alone — never every live run, never
	// the store (#2636); the filesystem backend scans, as it does for every
	// indexed question.
	ListDeliverableWatchers(ctx context.Context) ([]string, error)

	// ListRunsForPR returns every run whose `pr_url` input equals prURL —
	// the runs a forge webhook launched for one pull request, which the
	// hand-off between a reviewer bot and its fixer walks newest-first.
	// Same projection contract as the other reverse queries: ids only,
	// created_at ascending, empty slice (no error) when nothing matches or
	// prURL is empty. The match is EXACT on the stored input: a run a forge
	// webhook launched carries the forge's canonical URL, which is what the
	// forge sends again on the next event; a run launched by hand (studio,
	// API, CLI, board, the generic webhook) carries whatever pr_url its
	// caller typed, and is found only by that same string. Indexed on the
	// Mongo backend (#2636: this walk used to list every run of the tenant
	// once per webhook launch of a bot that consumes a hand-off).
	ListRunsForPR(ctx context.Context, prURL string) ([]string, error)

	// Credential-concurrency meter (secrets.ApiKey.MaxConcurrentRuns).
	//
	// SetRunCredStamp stamps the run with what its credential resolution
	// produced (RunCredStamp): the stable audit identities of the
	// credentials the publisher sealed for it — never secrets — the
	// capacity subjects they draw on, and when the earliest credential it
	// passed over reopens. Re-stamped on every resume: re-resolution may
	// pick different credentials, and a stale stamp would meter a key the
	// run no longer holds, or arm a retry on a credential that is no longer
	// the one it was refused.
	//
	// SetRunLLMIdle marks the run as executing no model-calling node
	// (idleSince set) or as spending again (nil) — see Run.LLMIdleSince: an
	// observability marker, not a slot release. SetRunCredStamp also clears
	// it: a re-resolution is a fresh attempt.
	//
	// CountAliveRunsWithCredFingerprint counts runs in the queued or
	// running states stamped with fingerprint — a credential's, or a
	// capacity subject (Run.CapacitySubjects) — model-idle or not
	// (Run.SpendsCredential), excluding excludeRunID (the run being
	// resolved is already persisted and must not count itself toward its
	// own ceiling). Deliberately NOT tenant-scoped: a platform key and a
	// shared gateway serve every tenant on one ceiling, and a tenant key's
	// runs all live in one tenant anyway.
	SetRunCredStamp(ctx context.Context, runID string, stamp RunCredStamp) error
	SetRunLLMIdle(ctx context.Context, runID string, idleSince *time.Time) error
	CountAliveRunsWithCredFingerprint(ctx context.Context, fingerprint, excludeRunID string) (int, error)

	// SetRunBudgetOverrides updates the persisted launch-time budget
	// ask on the run — the resume path's replay source. Called by
	// SubmitResume when the operator raises a cap on THIS resume, so
	// a subsequent unattended auto-retry keeps the raised cap rather
	// than reverting to the launch ask that already killed the run
	// (E4, #652 review round 1). Nil clears the field. Granular:
	// touches only budget_overrides + updated_at, no other field is
	// disturbed — SaveRun's whole-doc replace is unsafe here because
	// the resume has already CAS-transitioned the doc to `queued`.
	SetRunBudgetOverrides(ctx context.Context, runID string, o *RunBudgetOverrides) error

	// SetRunRecordedSource stamps the source a resume is about to execute —
	// the text `rewind --auto` diffs the current file against — TOGETHER
	// with the identity hash of that same compile. The two travel as one
	// write because they are one fact, and the engine's forced-resume path
	// clears a pair whose hash names a different revision, on purpose.
	//
	// Written by the cloud SubmitResume, the only holder of the text on
	// that path: the queue message carries the compiled IR and the hash,
	// never the files, so the runner's engine records nothing of its own
	// (restampWorkflowSource) and a forced cloud resume used to wipe the
	// pair — a run could be rewound once and never again.
	//
	// It writes all THREE keys every call, empty included: the caller states
	// a whole triple. Skipping an empty hash left the previous revision's
	// hash standing beside a restored older source — the mismatched pair
	// this write exists to prevent.
	//
	// Empty src with no files is a legal clear: the compile busted the
	// 1 MiB cap, which costs the run auto-targetability and the ability to
	// be forked WITH changed inputs (the fork gate reads its constraints
	// from this record).
	// Granular for the same reason as the budget setters: the resume has
	// already CAS-transitioned the doc to `queued`, so a whole-doc SaveRun
	// from the copy loaded before that would revert it.
	SetRunRecordedSource(ctx context.Context, runID, src string, files []WorkflowSourceFile, hash string) error

	// SetRunnerVersion records the iterion build that EXECUTED the run,
	// beside the launcher's own (Run.IterionVersion). In cloud the two are
	// separate deployments that move independently, and the pair is what
	// makes a version skew readable FROM THE RUN instead of by comparing
	// two healthz endpoints. Granular for the same reason as the budget
	// setters: the claiming runner's copy of the doc is stale by the time
	// it writes, and a whole-doc SaveRun from it would revert a cancel or a
	// peer's terminal write that landed in between.
	SetRunnerVersion(ctx context.Context, runID, version string) error

	// SetRunBudgetSnapshot updates the persisted EFFECTIVE caps
	// (Run.Budget, the studio Overview's denominator) — the display twin
	// of the ask above. Written by every resume surface that raises a
	// cap, right after its own status transition — so the doc stops
	// showing the launch-time figure before a pod even claims the
	// attempt — and by the engine itself once the attempt begins
	// (stampEffectiveBudget), which is the only reading that includes
	// the pod-side platform ceiling. Nil clears the field. Granular for the same reason as
	// SetRunBudgetOverrides: the doc copy a resume loaded at its top is
	// stale by the time the caps are known, and a whole-doc SaveRun from
	// it would revert any transition (a cancel, a runner's terminal
	// write, the sweeper's flip) that landed in between.
	SetRunBudgetSnapshot(ctx context.Context, runID string, b *RunBudget) error

	// PatchRunSteering persists the live-steering state (accumulated
	// loop grants + absolute budget raises) on the run record so a
	// resume re-applies them. nil map / nil raises leave the stored
	// field untouched (partial patch). Written by the engine goroutine
	// right after applying an override in memory.
	PatchRunSteering(ctx context.Context, runID string, loopOverrides map[string]int, budgetRaises *RunBudgetRaises) error

	// PatchRunPermissionGrants persists the `allow always` rules earned
	// at permission-gate pauses, keyed by the node that earned them, so a
	// later resume — which builds a fresh engine and a fresh runState —
	// still carries them. Replaces the stored map wholesale with the
	// caller's accumulated set; a nil map leaves it untouched. Kept
	// separate from PatchRunSteering because a grant is an authorization
	// the operator gave, not a steering knob an operator turned.
	PatchRunPermissionGrants(ctx context.Context, runID string, grants map[string][]string) error

	// RecordNodeServed persists the last (backend, model) that served
	// nodeID onto Run.NodesServed. Last write wins per node, so parallel
	// branches writing distinct keys do not clobber each other. Empty
	// nodeID is a no-op. Missing run → ErrRunNotFound.
	RecordNodeServed(ctx context.Context, runID, nodeID string, served NodeServed) error

	// PruneDeletionMarkers reaps the durable tombstones DeleteRun
	// leaves behind (the resurrection guard) once they are older than
	// cutoff — the marker must outlive any plausible late writer, not
	// live forever. Returns how many were reaped. `iterion runs prune`
	// is the designated caller.
	PruneDeletionMarkers(ctx context.Context, cutoff time.Time) (int, error)

	// Watch subscriptions (MVP3b) — the set of native-kanban issue IDs
	// this run is subscribed to. Concurrency-safe read-modify-write of
	// Run.WatchedIssueIDs (parallel branches' onNodeFinished hooks and
	// the watch API endpoints can mutate concurrently). Both return the
	// resulting deduped set.
	AddWatchedIssues(ctx context.Context, runID string, issueIDs []string) ([]string, error)
	RemoveWatchedIssues(ctx context.Context, runID string, issueIDs []string) ([]string, error)

	// SetAwaitAnswersWait records one active await_answers invocation. The
	// token isolates parallel/repeated invocations. Nil removes only that
	// token; additions require a running run. Both forms are granular writes
	// and fence stale SaveRun copies through the run version.
	SetAwaitAnswersWait(ctx context.Context, runID, token string, wait *AwaitAnswersWait) error

	// Subbot re-attach map (subbot restart-safety). SetSubbotChild records
	// childRunID under key in the parent run's SubbotChildren map;
	// ClearSubbotChild removes it. Both are atomic per-key writes so
	// concurrent fan-out branches (distinct keys) don't clobber each other.
	// key is the subbot node's execution key (node id + loop-iteration path
	// + branch id). A resumed parent looks the key up (via LoadRun) to
	// re-attach to an in-flight/finished child instead of spawning a fresh
	// one. Both no-op silently when key is empty.
	SetSubbotChild(ctx context.Context, parentRunID, key, childRunID string) error
	ClearSubbotChild(ctx context.Context, parentRunID, key string) error

	// Status & checkpoint. The Coded variants carry the typed
	// FailureCode (ADR-095) in the SAME write as the status — never a
	// separate read-modify-write; the plain forms delegate with an
	// empty (unknown) code. Every transition to a non-failure status
	// clears the code, which is the invariant that keeps a resumed run
	// from lying about a past failure.
	UpdateRunStatus(ctx context.Context, id string, status RunStatus, runErr string) error
	UpdateRunStatusCoded(ctx context.Context, id string, status RunStatus, runErr string, code FailureCode) error
	// UpdateRunStatusIf is a compare-and-set on the status field: the
	// write only lands when the current status is in expectedFrom.
	// Returns changed=true when the write applied, false when the
	// status had drifted (different goroutine racing — e.g. a Cancel
	// firing concurrently with a Resume republish). Used by the
	// cloud publisher to avoid stomping on raced state transitions.
	UpdateRunStatusIf(ctx context.Context, id string, status RunStatus, runErr string, expectedFrom []RunStatus) (changed bool, err error)
	UpdateRunStatusIfCoded(ctx context.Context, id string, status RunStatus, runErr string, code FailureCode, expectedFrom []RunStatus) (changed bool, err error)
	// UpdateRunOutcome is the typed status transition: UpdateRunStatusIf
	// plus the outcome metadata (failure classification + continuation
	// ownership) persisted atomically with it. nil expectedFrom makes
	// the write unconditional. This is the RUNNER-side choke point that
	// stops the class of "the run document says failed_resumable and
	// nothing else" — a consumer reads WHY and WHO owns the continuation
	// from the document, not from event-prose archaeology. Engine paths
	// keep the code-only writers below (the engine cannot know the queue
	// topology, so it never states a continuation — F3 of the
	// adversarial gate).
	UpdateRunOutcome(ctx context.Context, id string, status RunStatus, runErr string, meta RunOutcomeMeta, expectedFrom []RunStatus) (changed bool, err error)
	// ClaimMerge is the compare-and-set entry to the merge state
	// machine: it flips MergeStatus to "merging" and stamps
	// MergeClaimedAt, iff the current status is claimable — "",
	// "pending", "failed", "skipped" or "conflicted", or a "merging"
	// whose MergeClaimedAt is before staleBefore or unset (the previous
	// claimant crashed; a wedged claim must not block the run forever).
	// Returns the status the run held before the claim so an aborted
	// attempt can restore it, plus the claim token (the exact
	// MergeClaimedAt stamp written — pass it as ExpectClaimedAt on
	// every exit so a stolen claim cannot consume its successor's), and
	// claimed=false (with the current status) when someone else holds a
	// fresh claim or the run is already merged. expect anchors the claim
	// to the run its caller loaded: a successor recreated under the same
	// ID is never claimed — (false, "", zero, ErrRunDataIdentityChanged).
	// A zero expect skips the check.
	ClaimMerge(ctx context.Context, id string, staleBefore time.Time, expect ExpectedBirth) (claimed bool, prior MergeStatus, claimToken time.Time, err error)
	// UpdateRunMergeIf is the compare-and-set exit from the merge state
	// machine: it persists upd's merge fields iff the current
	// MergeStatus is in expectedFrom (empty string matches an unset
	// field). Returns changed=false when the state drifted — the caller
	// lost its claim or raced another writer — in which case nothing
	// was written. A checked upd.ExpectBirth that differs from the stored
	// birth answers ErrRunDataIdentityChanged and writes nothing.
	UpdateRunMergeIf(ctx context.Context, id string, upd RunMergeUpdate, expectedFrom []MergeStatus) (changed bool, err error)
	SaveCheckpoint(ctx context.Context, id string, cp *Checkpoint) error
	PauseRun(ctx context.Context, id string, cp *Checkpoint) error
	FailRunResumable(ctx context.Context, id string, cp *Checkpoint, runErr string, code FailureCode) error
	// FailRunTerminal is FailRunResumable's terminal counterpart: status
	// failed (no auto-resume) but the checkpoint is kept so the run stays
	// rewindable on an explicit operator action.
	FailRunTerminal(ctx context.Context, id string, cp *Checkpoint, runErr string, code FailureCode) error

	// Events (append-only, monotonic seq per run)
	AppendEvent(ctx context.Context, runID string, evt Event) (*Event, error)
	LoadEvents(ctx context.Context, runID string) ([]*Event, error)
	LoadEventsRange(ctx context.Context, runID string, from, to int64, limit int) ([]*Event, error)
	ScanEvents(ctx context.Context, runID string, visit func(*Event) bool) error

	// Artifacts (versionnés)
	WriteArtifact(ctx context.Context, a *Artifact) error
	LoadArtifact(ctx context.Context, runID, nodeID string, version int) (*Artifact, error)
	LoadLatestArtifact(ctx context.Context, runID, nodeID string) (*Artifact, error)
	ListArtifactVersions(ctx context.Context, runID, nodeID string) ([]ArtifactVersionInfo, error)

	// Interactions
	WriteInteraction(ctx context.Context, i *Interaction) error
	LoadInteraction(ctx context.Context, runID, interactionID string) (*Interaction, error)
	ListInteractions(ctx context.Context, runID string) ([]string, error)

	// User-message inbox — operator-typed chat messages queued
	// against a running agent and drained cooperatively at safe
	// boundaries (between agent-loop iterations for claw, at the
	// next human pause for claude_code / codex). Persisted as a
	// JSONL transition log; the live state of each message is the
	// last status seen for its ID. See user_messages.go.
	AppendQueuedMessage(ctx context.Context, runID string, msg QueuedUserMessage) error
	UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status QueuedMessageStatus, expectedFrom ...QueuedMessageStatus) error
	LoadPendingQueuedMessages(ctx context.Context, runID string) ([]QueuedUserMessage, error)
	ListQueuedMessages(ctx context.Context, runID string) ([]QueuedUserMessage, error)

	// Attachments — binary inputs declared by `attachments:` in the
	// workflow and uploaded at launch. Streaming I/O keeps large
	// uploads off the heap. Implementations persist bytes in their
	// native storage (filesystem dir, S3 object) and reflect the
	// metadata into Run.Attachments.
	WriteAttachment(ctx context.Context, runID string, rec AttachmentRecord, body io.Reader) error
	OpenAttachment(ctx context.Context, runID, name string) (io.ReadCloser, AttachmentRecord, error)
	ListAttachments(ctx context.Context, runID string) ([]AttachmentRecord, error)
	// RemoveAttachment deletes a single attachment by name, including
	// its metadata in Run.Attachments. Used for transactional rollback
	// of partial multi-attachment writes (cf. promoteStaged).
	RemoveAttachment(ctx context.Context, runID, name string) error
	DeleteRunAttachments(ctx context.Context, runID string) error
	// PresignAttachment returns a URL the caller can hand to a third
	// party (browser, agent's HTTP fetch) to retrieve the bytes
	// without going through this process. Local backends emit an
	// HMAC-signed `/api/runs/<id>/attachments/<name>` URL; cloud
	// backends emit a presigned S3 URL. ttl bounds the URL's
	// validity. The URL form is opaque to callers.
	PresignAttachment(ctx context.Context, runID, name string, ttl time.Duration) (string, error)

	// Locks (advisory ; cross-process en local via flock,
	// distribué en cloud via NATS KV)
	LockRun(ctx context.Context, runID string) (RunLock, error)

	// DeleteRun permanently removes a run and ALL of its data (the run
	// document, events, seq counter, interactions, queued user-messages,
	// artifacts and attachments). Backs the DELETE /api/runs/{id} admin
	// action. Idempotent: deleting an already-gone run is a no-op, not an
	// error. Tenant-scoped when the ctx carries a tenant.
	DeleteRun(ctx context.Context, id string) error

	// Capabilities — déclarées par chaque impl pour que les
	// consommateurs (runview, server) puissent brancher le bon code.
	Capabilities() Capabilities
}

// RunBudgetOverridesPatcher is the narrow atomic seam used when a paused
// conversational run activates a monotonic budget policy between turns. It
// avoids a LoadRun+SaveRun full-document replacement racing a status/checkpoint
// update. Older/wrapped stores may omit it; callers that already own LockRun
// can safely fall back to SaveRun.
type RunBudgetOverridesPatcher interface {
	PatchRunBudgetOverrides(ctx context.Context, runID string, overrides *RunBudgetOverrides) error
}

func AsRunBudgetOverridesPatcher(s RunStore) RunBudgetOverridesPatcher {
	return capability[RunBudgetOverridesPatcher](s)
}

// QueuedAttemptStore is the optional atomic guard used when a queue delivery
// is about to terminally fail a run before the runner has claimed it. Status
// alone is not enough to identify that delivery: an operator resume creates a
// NEW queued attempt for the same run id, and a stale delivery must not fail
// that newer attempt. Both production stores implement this capability.
type QueuedAttemptStore interface {
	// FailQueuedRunIfAttempt moves a queued run to failed_resumable only when
	// its current QueuedAt is not newer than the delivery's PublishedAt. The
	// comparison and status transition are one atomic store operation.
	//
	// meta is the typed WHY of the flip, persisted with it exactly like
	// UpdateRunOutcome's: the queue's admission park is a DLQ park
	// (FailureDLQParked, ContinuationFinal — nothing wakes the run but an
	// operator's replay), and every reader of the code must see the same
	// value whichever of the two DLQ writers flipped the doc.
	FailQueuedRunIfAttempt(ctx context.Context, id, runErr string, publishedAt time.Time, meta RunOutcomeMeta) (changed bool, err error)
}

// AsQueuedAttemptStore returns the attempt-aware status capability, or nil
// for third-party stores. Callers must fail safe when it is absent rather
// than falling back to a status-only write that can clobber a newer attempt.
func AsQueuedAttemptStore(s RunStore) QueuedAttemptStore {
	return capability[QueuedAttemptStore](s)
}

// QueuedResumeReleaser puts a resume nobody claimed back where it came from.
type QueuedResumeReleaser interface {
	// ReleaseQueuedRunIfAttempt moves a queued run to `to` — the status a
	// resume moved it from — only when its current QueuedAt is not newer
	// than the delivery's PublishedAt: the same attempt identity, in the
	// same atomic operation, as FailQueuedRunIfAttempt. runErr and meta
	// state why, under the transition discipline every status write
	// follows (a failure code only on the statuses that carry one; the
	// pause pointer kept on a paused status).
	ReleaseQueuedRunIfAttempt(ctx context.Context, id string, to RunStatus, runErr string, publishedAt time.Time, meta RunOutcomeMeta) (changed bool, err error)
}

// AsQueuedResumeReleaser returns the release capability, or nil for a store
// that has none: the run then stays queued, as it did before the capability.
func AsQueuedResumeReleaser(s RunStore) QueuedResumeReleaser {
	return capability[QueuedResumeReleaser](s)
}

// QueuedFlip is a resume's flip of a run to queued: the attempt marker it
// stamped, and what the run was before it — what a resume refused before
// its publication puts back.
type QueuedFlip struct {
	// At is the QueuedAt the flip stamped (QueuedFlipAt): this flip's own
	// marker, which its revert matches so it never reverts another flip.
	At time.Time
	// Prior is what the flip replaced, read in the same atomic operation.
	Prior QueuedFlipPrior
}

// QueuedFlipPrior is what a flip to queued, and the resume behind it,
// replace on a run: its status, the previous attempt's marker, the outcome
// bookkeeping of the state it leaves — the failure, its code and end reason,
// the episode, the continuation and its transit instant, the end time — and
// the recorded source the resume stamps before its publication (the rewind
// baseline).
type QueuedFlipPrior struct {
	Status            RunStatus
	QueuedAt          *time.Time
	Error             string
	FailureCode       FailureCode
	EndReason         RunEndReason
	OutcomeSeq        int64
	ContinuationState ContinuationState
	ContinuationUntil *time.Time
	FinishedAt        *time.Time
	WorkflowSource    string
	WorkflowSources   []WorkflowSourceFile
	WorkflowHash      string
}

// QueuedFlipAt is the attempt marker a flip stamps at t: UTC, to the
// millisecond — the precision every store reads back exactly as it wrote
// it, so a revert's match on it is exact.
func QueuedFlipAt(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }

// NextQueuedAt is the marker a newly queued attempt takes: its flip's
// instant, but never at or before the attempt it replaces — the first
// millisecond a run's prior marker occupies is that attempt's, and a
// revert's match on its own marker can then never match a later flip's.
// The marker keeps QueuedFlipAt's precision; prior is the marker being
// replaced, nil when the run has none.
func NextQueuedAt(at time.Time, prior *time.Time) time.Time {
	m := QueuedFlipAt(at)
	if prior != nil {
		if next := prior.Truncate(time.Millisecond).Add(time.Millisecond); next.After(m) {
			m = next
		}
	}
	return m
}

// MatchesExactQueuedAt tests an optional exact attempt fence. The precision
// check keeps sub-millisecond inputs from matching only on Mongo.
func MatchesExactQueuedAt(stored *time.Time, exact time.Time) bool {
	return exact.IsZero() || (exact.Equal(QueuedFlipAt(exact)) && stored != nil && stored.Equal(exact))
}

// PublishAt is a message's published_at for an attempt whose identity
// instant is notBefore — the run's marker, or the instant the lease its
// grant opened was acquired: now, but never inside notBefore's
// millisecond. What the publication follows is then strictly earlier at
// the precision every store keeps, and the identity comparisons that read
// the pair — a delivery against its run's marker, a spend report against
// its lease — never meet a tie.
func PublishAt(now, notBefore time.Time) time.Time {
	if floor := notBefore.Truncate(time.Millisecond).Add(time.Millisecond); floor.After(now) {
		return floor
	}
	return now
}

// QueuedFlipper flips a run to queued for a resume, and undoes that flip —
// that one only — when the resume is refused before its publication.
type QueuedFlipper interface {
	// FlipToQueued moves the run from `from` to queued, its attempt marker
	// stamped at NextQueuedAt(at, the marker it replaces), and returns what
	// the run was before, read in the same atomic operation. changed=false
	// when the run is not `from`. The same write sets
	// Run.CredAdmissionPending: the resume's credential-slot admission is
	// still to come.
	FlipToQueued(ctx context.Context, id string, from RunStatus, at time.Time) (flip QueuedFlip, changed bool, err error)
	// RevertQueuedFlip puts flip.Prior back — only while the run is still
	// queued with flip.At as its marker: a run claimed, cancelled, or queued
	// again by another resume since is left alone. Only a publication makes
	// a queue attempt, so a delivery of the previous attempt still in flight
	// must not read as superseded by a flip nothing published, and the run's
	// episode and continuation are the prior state's, not a new outcome.
	// runErr, when not empty, replaces the prior error: why the resume was
	// refused. The revert clears Run.CredAdmissionPending with the rest.
	RevertQueuedFlip(ctx context.Context, id string, flip QueuedFlip, runErr string) (changed bool, err error)
}

// RevisionQueuedFlipper binds a queue transition to the exact run revision
// whose pending interaction the publisher validated.
type RevisionQueuedFlipper interface {
	QueuedFlipper
	FlipRevisionToQueued(ctx context.Context, id string, from RunStatus, at time.Time, version int64) (QueuedFlip, bool, error)
	// FlipAcknowledgedRevisionToQueued is the forced-resume variant: the
	// operator has acknowledged an unresolved approved dispatch, so the
	// stale marker does not hold the flip. The revision CAS still does.
	FlipAcknowledgedRevisionToQueued(ctx context.Context, id string, from RunStatus, at time.Time, version int64) (QueuedFlip, bool, error)
}

func AsRevisionQueuedFlipper(s RunStore) RevisionQueuedFlipper {
	return capability[RevisionQueuedFlipper](s)
}

// AsQueuedFlipper returns the flip capability, or nil for a store that has
// none.
func AsQueuedFlipper(s RunStore) QueuedFlipper {
	return capability[QueuedFlipper](s)
}

// QueuedAttemptClaimer claims a queued run for one delivery's attempt.
type QueuedAttemptClaimer interface {
	// ClaimQueuedRunIfAttempt moves a queued run to running — a resume's
	// claim — only when its current QueuedAt is not newer than the
	// delivery's PublishedAt: the same attempt identity, in the same atomic
	// operation, as ReleaseQueuedRunIfAttempt. A run queued again after the
	// delivery was published is the newer delivery's, with its own
	// parameters.
	ClaimQueuedRunIfAttempt(ctx context.Context, id string, publishedAt time.Time) (changed bool, err error)
}

// AsQueuedAttemptClaimer returns the claim capability, or nil for a store
// that has none.
func AsQueuedAttemptClaimer(s RunStore) QueuedAttemptClaimer {
	return capability[QueuedAttemptClaimer](s)
}

// CodemodeQuotaResumeClaim pins a direct resume to its observed row or a
// queued resume to the publication's exact attempt marker.
type CodemodeQuotaResumeClaim struct {
	ExpectedStatus  RunStatus
	ExpectedVersion int64
	QueuedAt        time.Time
	PauseHandoff    *ResumePauseHandoff
}

func (c CodemodeQuotaResumeClaim) Validate(quota CodemodeScratchLimits) error {
	replay := quota == (CodemodeScratchLimits{})
	if quota.Entries < 0 || quota.Bytes < 0 {
		return fmt.Errorf("invalid codemode resume quota (entries=%d, bytes=%d)", quota.Entries, quota.Bytes)
	}
	if c.ExpectedStatus == RunStatusQueued || replay {
		if c.QueuedAt.IsZero() || !c.QueuedAt.Equal(QueuedFlipAt(c.QueuedAt)) {
			return fmt.Errorf("queued codemode resume requires an exact queue marker at millisecond precision")
		}
	} else if !c.QueuedAt.IsZero() {
		return fmt.Errorf("direct codemode resume claim must not carry a queue marker")
	}
	if c.ExpectedStatus == RunStatusQueued {
		if replay {
			return fmt.Errorf("queued codemode resume requires at least one positive quota dimension")
		}
	} else if !c.ExpectedStatus.CanOperatorResume() || c.ExpectedVersion < 0 {
		return fmt.Errorf("invalid codemode resume claim (status=%q, version=%d)", c.ExpectedStatus, c.ExpectedVersion)
	}
	return nil
}

// CodemodeQuotaResumeClaimer restates the nonzero quota dimensions in the
// same CAS that claims the run and consumes any persisted pause pointer.
// A nil result and nil error means the claim lost without changing the row.
// A winning claim returns the merged durable bounds.
type CodemodeQuotaResumeClaimer interface {
	ClaimResumeWithCodemodeQuota(ctx context.Context, id string, claim CodemodeQuotaResumeClaim, quota CodemodeScratchLimits) (*scripthost.Limits, error)
}

// AsCodemodeQuotaResumeClaimer finds the atomic quota claim through decorators.
func AsCodemodeQuotaResumeClaimer(s RunStore) CodemodeQuotaResumeClaimer {
	return capability[CodemodeQuotaResumeClaimer](s)
}

// PIDStore is an optional interface implemented only by
// FilesystemRunStore (Capabilities.PIDFile == true). Cloud (Mongo)
// stores deliberately do not implement it: detached/reattach is a
// filesystem-only feature. Callers go through AsPIDStore so a nil
// return cleanly disables the feature.
type PIDStore interface {
	PIDFilePath(runID string) string
	WritePIDFile(runID string, pid int) error
	ReadPIDFile(runID string) (int, error)
	RemovePIDFile(runID string) error
}

// AsPIDStore returns s as PIDStore when the backend supports PID
// files, or nil otherwise. Always check the return for nil before
// dereferencing — local stores satisfy it, cloud stores do not.
func AsPIDStore(s RunStore) PIDStore {
	return capability[PIDStore](s)
}

// ContextPIDStore supplies PID operations for an existing bound invocation.
// Every method requires its original format in ctx and compares it under the
// metadata lock. It does not grant execution authority. Legacy PIDStore remains
// available for historical orphan-sidecar callers. Cloud stores have neither.
type ContextPIDStore interface {
	WritePIDFileContext(context.Context, string, int) error
	ReadPIDFileContext(context.Context, string) (int, error)
	RemovePIDFileContext(context.Context, string) error
	RemovePIDFileIfContext(context.Context, string, int) (bool, error)
}

// AsContextPIDStore discovers the contextual capability through decorators.
// A bound invocation must not fall back to PIDStore when it is absent.
func AsContextPIDStore(s RunStore) ContextPIDStore {
	return capability[ContextPIDStore](s)
}

// QueuedRunCreator is the optional interface for stores that can persist
// a run document directly in the `queued` state (so it surfaces on the
// pipeline board's TODO lane while it waits for a local concurrency
// slot). Cloud stores already create runs queued via CreateRun; only the
// filesystem store — which creates runs `running` — needs this extra
// entry point. The local pipeline-concurrency queue reaches it through
// AsQueuedRunCreator, so a store that does not implement it cleanly
// disables the persisted-queue behaviour (the run then starts eagerly).
type QueuedRunCreator interface {
	// CreateQueuedRun persists a new run with status "queued", stamping
	// the file path + bot id so the board can render it and the local
	// scheduler can start it later via the engine's queued→running
	// pickup. No-clobber, like CreateRun.
	CreateQueuedRun(ctx context.Context, id, workflowName, filePath, botID string, inputs map[string]any) (*Run, error)
}

// AsQueuedRunCreator returns s as QueuedRunCreator when the backend can
// persist queued run docs, or nil otherwise. Check for nil before use.
func AsQueuedRunCreator(s RunStore) QueuedRunCreator {
	return capability[QueuedRunCreator](s)
}

// ParentedRunCreator is the optional interface for stores that can persist
// a child run's ParentRunID in the SAME write as the run document. Without
// it, spawnRun must CreateRun then SaveRun(ParentRunID) as two writes: if
// the second fails, the child doc is already `running` with no goroutine
// attached to it, and only the orphan reconciler eventually cleans it up.
// CreateChildRun collapses the two writes into one exclusive create, so
// there is no such window. Both production stores (filesystem, mongo)
// implement it; a store that does not cleanly degrades to the two-write
// path.
type ParentedRunCreator interface {
	// CreateChildRun persists a new run stamping ParentRunID atomically.
	// Same no-clobber contract as CreateRun (a reused run ID fails). The
	// filesystem store creates it `running`, the cloud store `queued`,
	// exactly like their CreateRun.
	CreateChildRun(ctx context.Context, id, workflowName, parentRunID string, inputs map[string]any) (*Run, error)
}

// AsParentedRunCreator returns s as ParentedRunCreator when the backend can
// persist ParentRunID in the create write, or nil otherwise. Check for nil
// before use.
func AsParentedRunCreator(s RunStore) ParentedRunCreator {
	return capability[ParentedRunCreator](s)
}

// RunFilesStore is an optional interface implemented by stores that
// can host arbitrary tool-produced files alongside a run. Tools running
// inside the sandbox write into a per-run scratch directory bind-mounted
// from the host (see ITERION_ARTIFACT_FILES_DIR in the runtime sandbox
// wiring); iterion surfaces the contents via the studio's Artifacts
// panel + the /api/runs/<id>/artifact-files endpoints.
//
// FilesystemRunStore implements it because it owns a real on-disk
// runs/<id>/ tree — its EnsureRunFilesDir directory IS the read source.
//
// The Mongo (cloud) store also implements it, but its WRITE target and
// READ source differ: EnsureRunFilesDir returns a runner-local scratch
// dir (bind-mounted into the sandbox on the runner pod), while
// ListRunFiles/OpenRunFile read from the S3 blob backend the server pod
// serves. The runner bridges the two after the run via the optional
// RunFilesUploader seam (UploadRunFiles walks the scratch dir → S3). So
// cloud artifact files become visible at run completion, not streamed
// live. AsRunFilesStore returns nil for stores that don't implement this
// interface — callers MUST nil-check.
type RunFilesStore interface {
	// EnsureRunFilesDir creates the per-run files area if missing
	// and returns its absolute path on the local filesystem. Called
	// at run-start, BEFORE the sandbox container is created so the
	// bind-mount source exists.
	EnsureRunFilesDir(ctx context.Context, runID string) (string, error)
	// ListRunFiles enumerates files under the area recursively.
	// Returns an empty slice (no error) when the area doesn't exist
	// — i.e. the run never produced any artifact files.
	ListRunFiles(ctx context.Context, runID string) ([]RunFileInfo, error)
	// OpenRunFile returns a reader + metadata for a single file at
	// the given area-relative path. Implementations MUST reject
	// paths that escape the area (`..`, absolute paths, symlink
	// traversal) before opening. Errors out with a clean
	// "not found" when the path is invalid OR doesn't exist —
	// callers don't need to distinguish the two cases for the HTTP
	// surface (both 404 to the client).
	OpenRunFile(ctx context.Context, runID, path string) (io.ReadCloser, RunFileInfo, error)
}

// RunFileInfo is the metadata returned by RunFilesStore.ListRunFiles
// and OpenRunFile. Path is area-relative (e.g. "renovacy/dbug-1.0-to-
// 1.7.md"), never absolute, never starts with "/".
type RunFileInfo struct {
	Path       string    `json:"path" bson:"path"`
	Size       int64     `json:"size" bson:"size"`
	ModifiedAt time.Time `json:"modified_at" bson:"modified_at"`
}

// AsRunFilesStore returns s as RunFilesStore when the backend supports
// per-run file artifacts, or nil otherwise. Filesystem and Mongo (cloud)
// stores both satisfy it; third-party stores may not.
func AsRunFilesStore(s RunStore) RunFilesStore {
	return capability[RunFilesStore](s)
}

// RunFilesUploader is an optional companion to RunFilesStore implemented
// only by stores whose EnsureRunFilesDir WRITE target differs from their
// ListRunFiles/OpenRunFile READ source. The Mongo store's scratch dir
// lives on the runner pod's local disk (the sandbox bind-mount source);
// after the run the runner calls UploadRunFiles to copy the produced
// files to the durable S3 read source the server pod serves from.
//
// FilesystemRunStore does NOT implement it — its scratch dir already IS
// the read source, so no bridge is needed. Callers MUST nil-check via
// AsRunFilesUploader (a nil return means "no bridge required").
type RunFilesUploader interface {
	// UploadRunFiles copies every file under the run's local scratch dir
	// to the durable read backend, returning the count uploaded. A run
	// that produced no files (or has no scratch dir) returns (0, nil).
	// Idempotent: re-uploading replaces the prior bytes.
	UploadRunFiles(ctx context.Context, runID string) (int, error)
}

// AsRunFilesUploader returns s as RunFilesUploader when the backend needs
// a scratch→durable bridge for artifact files, or nil otherwise (the
// common case — filesystem stores serve straight from the scratch dir).
func AsRunFilesUploader(s RunStore) RunFilesUploader {
	return capability[RunFilesUploader](s)
}

// ToolBlobStore is an optional interface implemented by stores that
// host per-tool-call I/O blobs (the bytes the LLM sent to and received
// from a tool). Used by the studio's per-node Tools tab to render full
// command outputs / large inputs without materialising them in
// events.jsonl. Events carry a small inline preview plus a `ref` that
// names the (run_id, tool_use_id, kind) tuple; the studio fetches the
// rest from the server's paginated endpoint on demand.
//
// Filesystem stores satisfy it (`<root>/runs/<id>/tools/<toolUseID>/{input,output}`).
// The Mongo (cloud) store also satisfies it, backed by the S3 blob client
// at `tools/<runID>/<toolUseID>/<kind>` (tool bodies can exceed the 16 MiB
// BSON ceiling, so they live in S3, not Mongo) — see
// pkg/store/mongo/toolblobs.go. The hooks layer still falls back to
// inline-only persistence for any store that does NOT implement it.
type ToolBlobStore interface {
	// WriteToolBlob writes body under runs/<id>/tools/<toolUseID>/<kind>.
	// kind ∈ {"input", "output"}. Returns the total byte size written.
	// Idempotent: re-writing the same key replaces the prior bytes.
	WriteToolBlob(ctx context.Context, runID, toolUseID, kind string, body []byte) (int64, error)
	// ReadToolBlob reads up to `limit` bytes starting at `offset`.
	// limit == 0 means "all from offset". Returns the bytes read, the
	// full blob size, and eof=true when offset+len(data) == size. A
	// missing blob returns (nil, 0, true, error) with an os.IsNotExist-
	// compatible error.
	ReadToolBlob(ctx context.Context, runID, toolUseID, kind string, offset, limit int64) (data []byte, total int64, eof bool, err error)
}

// AsToolBlobStore returns s as ToolBlobStore when the backend supports
// per-tool-call blob persistence, or nil otherwise. Callers MUST
// nil-check (cloud stores return nil today).
func AsToolBlobStore(s RunStore) ToolBlobStore {
	return capability[ToolBlobStore](s)
}

// BackendSessionStore persists packed CLI session files for session: persist
// (ADR-089). Filesystem: runs/<id>/backend-sessions/<ref>. Cloud: S3 under
// sessions/<runID>/<ref>. Get must work on resume *before* the next Execute.
type BackendSessionStore interface {
	PutBackendSession(ctx context.Context, runID, ref string, blob []byte) error
	GetBackendSession(ctx context.Context, runID, ref string) ([]byte, error)
	DeleteBackendSession(ctx context.Context, runID, ref string) error
}

// AsBackendSessionStore returns s as BackendSessionStore, or nil.
func AsBackendSessionStore(s RunStore) BackendSessionStore {
	return capability[BackendSessionStore](s)
}

// ScratchBankStore keeps a parked run's scratch directory (ADR-106): one
// gzip'd tar per run, streamed both ways so a large scratch never sits in
// the runner's memory. Filesystem: runs/<id>/scratch-bank.tgz. Cloud: S3
// under sessions/<runID>/scratch.tgz, swept with the run's sessions.
// OpenScratchBank answers an error wrapping os.ErrNotExist when the run
// has no bank.
type ScratchBankStore interface {
	PutScratchBank(ctx context.Context, runID string, body io.Reader, size int64) error
	OpenScratchBank(ctx context.Context, runID string) (io.ReadCloser, error)
	DeleteScratchBank(ctx context.Context, runID string) error
}

// AsScratchBankStore returns s as ScratchBankStore, or nil.
func AsScratchBankStore(s RunStore) ScratchBankStore {
	return capability[ScratchBankStore](s)
}

// RunLogStore is an optional interface implemented by stores that
// persist the run's raw log byte stream (ADR-053). The filesystem
// store backs it with runs/<id>/run.log (the same file the local
// logger tee writes); the Mongo store backs it with the append-only
// run_logs chunk collection the cloud runner writes and the server
// pod's change-stream log source tails.
//
// Offsets are allocated by the single writer per run (locally the
// RunLogBuffer's running total, in cloud the runner's batching writer
// seeded from RunLogSize at claim time), so implementations treat a
// duplicate (run_id, offset) append as an idempotent redelivery.
type RunLogStore interface {
	// AppendRunLog persists one chunk of log bytes at the given
	// absolute byte offset.
	AppendRunLog(ctx context.Context, runID string, offset int64, data []byte) error
	// ReadRunLogRange returns bytes [from, until); until <= 0 means
	// "to the current end". A missing log yields (nil, nil) — the run
	// simply produced no log yet.
	ReadRunLogRange(ctx context.Context, runID string, from, until int64) ([]byte, error)
	// RunLogSize returns the total persisted byte count — i.e. the
	// offset the next append should use. 0 for a run with no log.
	RunLogSize(ctx context.Context, runID string) (int64, error)
}

// AsRunLogStore returns s as RunLogStore when the backend persists run
// logs, or nil otherwise. Callers MUST nil-check.
func AsRunLogStore(s RunStore) RunLogStore {
	return capability[RunLogStore](s)
}

// TurnStore is an optional interface implemented by stores that
// persist per-LLM-turn checkpoints. The interactivity feature set
// (operator pause, fork-from-here, per-node timeline) anchors on
// these — without a TurnStore, a fork has no place to load its
// session-id / messages snapshot from.
//
// FilesystemRunStore satisfies it (writes under
// runs/<id>/turns/<node>/<iter>/<turn>.json plus a per-node
// index.json for fast O(1) "latest turn" lookups). The Mongo (cloud)
// store also satisfies it via the tenant-stamped, TTL-parity
// `run_turns` collection (one doc per (run_id, node_id, loop_iter,
// turn_index), messages blob inline), so fork-from-turn + the per-node
// timeline work identically in cloud (see pkg/store/mongo/turns.go).
// Callers MUST still nil-check via AsTurnStore for third-party stores.
type TurnStore interface {
	// WriteTurn persists a TurnCheckpoint under
	// runs/<runID>/turns/<NodeID>/<LoopIter>/<TurnIndex>.json. The
	// caller is responsible for setting WrittenAt; implementations
	// are free to overwrite it for monotonic-clock safety.
	//
	// The coordinate derives from the LLM step, not the node's
	// execution attempt, so a retried or resumed node re-derives the
	// coordinate its previous attempt wrote (#2806). Implementations
	// keep EVERY attempt: a write that differs from the coordinate's
	// incumbent supersedes it — the incumbent is preserved (fs:
	// <turn>.attempt-<n>.json; mongo: the doc's `prior` list), the new
	// write becomes the coordinate's latest record with Attempt
	// incremented — while a byte-identical redelivery is the
	// idempotent overwrite the seam has always had. WriteTurn owns
	// the Attempt/Superseded bookkeeping and stamps both on t.
	WriteTurn(ctx context.Context, t *TurnCheckpoint) error
	// LoadTurn returns the TurnCheckpoint at the exact
	// (NodeID, LoopIter, TurnIndex) coordinates — the coordinate's
	// LATEST attempt, the one a fork resumes — or a typed
	// not-found error.
	LoadTurn(ctx context.Context, runID, nodeID string, loopIter, turn int) (*TurnCheckpoint, error)
	// ListTurns enumerates all turns for one (NodeID, LoopIter)
	// in ascending (TurnIndex, Attempt) order — every attempt of a
	// coordinate, superseded ones included, so a reader summing the
	// node's usage (the bench reconciliation) counts every attempt's
	// spend. Returns an empty slice (no error) when no turns exist
	// for that node yet.
	ListTurns(ctx context.Context, runID, nodeID string, loopIter int) ([]*TurnCheckpoint, error)
	// LatestTurn returns the highest-indexed turn for a node across
	// all loop iterations, or a typed not-found error when none
	// exists. Used by Fork to default `turn_index` to "the last
	// completed turn".
	LatestTurn(ctx context.Context, runID, nodeID string) (*TurnCheckpoint, error)
	// LoadTurnAtIndex returns the turn at the given TurnIndex on the
	// highest loop iteration that has one (scanning all iterations).
	// Used by Fork for an explicit turn_index so a node that only ran
	// on a higher loop iteration still resolves instead of failing.
	LoadTurnAtIndex(ctx context.Context, runID, nodeID string, turn int) (*TurnCheckpoint, error)
	// LoadTurnMessages reads the sibling messages.json blob
	// referenced by a claw TurnCheckpoint.MessagesRef. Returns a
	// typed not-found error when the blob is missing (e.g. legacy
	// turn or non-claw backend).
	LoadTurnMessages(ctx context.Context, runID, nodeID string, loopIter, turn int) ([]byte, error)
}

// AsTurnStore returns s as TurnStore when the backend supports
// per-LLM-turn checkpointing, or nil otherwise.
func AsTurnStore(s RunStore) TurnStore {
	return capability[TurnStore](s)
}

// SpendStore is an optional interface implemented by stores that can
// persist a per-(store, UTC-day) LLM spend ledger backing the daily
// spend cap. FilesystemRunStore satisfies it (<root>/spend/<date>.json).
// Cloud (Mongo) stores currently do NOT — the daily cap is a local-mode
// feature for now; the spend-cap guard treats a nil SpendStore as
// "cap disabled". Callers MUST nil-check via AsSpendStore.
type SpendStore interface {
	// LoadDailySpend returns the ledger for a UTC day (YYYY-MM-DD),
	// or a zero-valued ledger (no error) when the day is absent.
	LoadDailySpend(ctx context.Context, date string) (*DailySpend, error)
	// AddSpend records a run's latest cumulative cost into the day's
	// ledger (idempotent) and returns the updated ledger.
	AddSpend(ctx context.Context, date, runID string, cumulativeRunCostUSD float64) (*DailySpend, error)
	// SetSpendOverride sets/clears the day's override flag and returns
	// the updated ledger.
	SetSpendOverride(ctx context.Context, date string, ov *SpendOverride) (*DailySpend, error)
}

// AsSpendStore returns s as SpendStore when the backend persists a daily
// spend ledger, or nil otherwise. Filesystem stores satisfy it; cloud
// (Mongo) stores currently do not.
func AsSpendStore(s RunStore) SpendStore {
	return capability[SpendStore](s)
}
