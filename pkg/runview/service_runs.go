package runview

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/store"
)

// resolveBundleName returns the bot/bundle label for display in the
// run list. Prefers the persisted manifest name; falls back to
// basename(bundlePath) stripped of `.botz` so legacy runs (persisted
// before BundleName existed) still surface a readable label. Returns
// "" for plain .bot runs with no bundle at all.
func resolveBundleName(bundleName, bundlePath string) string {
	if bundleName != "" {
		return bundleName
	}
	if bundlePath == "" {
		return ""
	}
	base := filepath.Base(strings.TrimRight(bundlePath, "/"))
	return strings.TrimSuffix(base, ".botz")
}

// LoadRun returns the persisted Run metadata for runID.
//
// Uses context.Background — does NOT carry caller identity. Cloud
// callers that need tenant-scoped lookup (e.g. authorize a WS
// subscription before upgrading) must use LoadRunCtx.
func (s *Service) LoadRun(runID string) (*store.Run, error) {
	return s.store.LoadRun(context.Background(), runID)
}

// LoadRunCtx is the tenant-aware variant of LoadRun: it propagates the
// caller's ctx so the mongo store applies the tenant_id filter
// stamped by requireAuth (store.WithIdentity). A cross-tenant ID
// resolves to not-found instead of leaking the run document.
func (s *Service) LoadRunCtx(ctx context.Context, runID string) (*store.Run, error) {
	return s.store.LoadRun(ctx, runID)
}

// RenameRunCtx replaces a run's friendly Name. The run id stays
// stable; only the human-readable label changes. The store is the
// source of truth — clients keep their per-runId state and the next
// snapshot push surfaces the new name.
func (s *Service) RenameRunCtx(ctx context.Context, runID, name string) (*store.Run, error) {
	r, err := s.store.LoadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if r.Name == name {
		return r, nil
	}
	r.Name = name
	if err := s.store.SaveRun(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// ErrRunNotDeletable is store.ErrRunNotDeletable, re-exported for the HTTP
// layer's 409 mapping — the guard itself lives in the store package so
// every delete authority (this service, `iterion runs prune`) crosses the
// same one.
var ErrRunNotDeletable = store.ErrRunNotDeletable

// DeleteRunCtx permanently removes a run and all of its data. It LoadRuns
// first so a run outside the caller's tenant scope surfaces as not-found
// (a tenant can only delete its own runs); the actual delete is then
// tenant-scoped by the store as well. Idempotent at the store layer.
//
// A run that is not TERMINAL is refused (store.RunDeletable): the delete
// tombstone is read everywhere as PROOF the run is gone (the board launch
// authorities admit a fresh run on it), so deleting a running/queued/
// paused run would mint a live sibling while the engine goroutine keeps
// burning. The studio already disables delete on those; this is the
// choke the HTTP handler and the MCP escape hatch cross, and prune
// crosses the same guard at its own delete.
func (s *Service) DeleteRunCtx(ctx context.Context, runID string) error {
	r, err := s.store.LoadRun(ctx, runID)
	if err != nil {
		return err
	}
	if err := store.RunDeletable(r); err != nil {
		return err
	}
	return s.store.DeleteRun(ctx, runID)
}

// List returns every run in the store filtered by f. The result is
// sorted by CreatedAt descending (newest first); Limit truncates after
// sort.
//
// Uses context.Background — does NOT carry caller identity. Cloud
// HTTP handlers must call ListCtx so the mongo tenant_id filter
// applies; CLI / system paths (single-tenant) can keep using this.
func (s *Service) List(f ListFilter) ([]RunSummary, error) {
	return s.ListCtx(context.Background(), f)
}

// ListRunRecordsCtx returns the persisted runs matching f. It is the
// tenant-aware, record-level counterpart to ListCtx: the caller's context is
// propagated to every store operation, including the event scan used by the
// Node filter. Results are sorted by CreatedAt descending, ties by ID
// descending, and truncated by Limit after sorting.
//
// A store with an indexed window (store.RunWindowObservingStore) answers the
// status, workflow and since filters — and the limit, when no other filter is
// set — in one read; the others are evaluated here on its answer. Any other
// store is listed id by id, each run as a listed record
// (store.ObserveListedRun). Either way every record is read under its own
// observation (ADR-181 D8), made without the binding ctx carries, so a
// protocol-1 run is listed and a listing made from inside a run lists every
// run; the node filter scans a run's events under that observation: a run
// born again under its ID since its record was read is left out, never
// judged on the successor's events.
//
// A run that cannot be read is skipped and reported (logSkippedRun) so one
// corrupt run document does not break the whole listing. Returning the
// records directly lets server-side projections consume the same filtered
// snapshot without listing summaries and loading every run a second time.
func (s *Service) ListRunRecordsCtx(ctx context.Context, f ListFilter) ([]*store.Run, error) {
	if observer := store.AsRunWindowObservingStore(s.store); observer != nil {
		return s.listRunRecordsWindow(ctx, observer, f)
	}
	ids, err := s.store.ListRuns(ctx)
	if err != nil {
		return nil, err
	}
	// The records a listing returns are LIGHT: the recorded workflow source is
	// the heaviest thing on a run document — the text of the unit it executed,
	// hundreds of kilobytes for real bots — and no consumer of a listing reads
	// it (they all become RunHeaders, which carry neither field). Loading it
	// here means holding every byte of every matching run for the length of the
	// request, on a path one caller invokes with no limit at all.
	//
	// Records come back with SourceOmitted set (store.ListingProjection), so a
	// reader that needs the source knows to ask for the whole run rather than
	// read an empty string as "this run recorded none".
	out := make([]*store.Run, 0, len(ids))
	for _, id := range ids {
		l, err := store.ObserveListedRun(ctx, s.store, id, store.ListingProjection())
		if err != nil {
			// A single corrupt run.json shouldn't break the whole listing.
			s.logSkippedRun(id, err)
			continue
		}
		if !matchesFilter(l.Run, f) {
			continue
		}
		// Node filter is more expensive (loads events.jsonl for each
		// candidate). Run it last so cheaper rejection criteria above
		// short-circuit first.
		if f.Node != "" && !s.listedRunTouchedNode(ctx, l, f.Node) {
			continue
		}
		out = append(out, l.Run)
	}
	sortNewestFirst(out)
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// listRunRecordsWindow is ListRunRecordsCtx over a store's indexed window.
// The store evaluates the filters it can; the ones only Go can evaluate
// (repo, bundle, match, node) thin its answer here, and while one is set the limit
// stays here too — pushed down, the store would stop at Limit rows this loop
// then drops, and the page would come back short.
func (s *Service) listRunRecordsWindow(ctx context.Context, observer store.RunWindowObservingStore, f ListFilter) ([]*store.Run, error) {
	w := store.RunWindow{Status: f.Status, Workflow: f.Workflow, Since: f.Since}
	goOnly := hasGoOnlyFilter(f)
	if !goOnly {
		w.Limit = f.Limit
	}
	listed, skipped, err := observer.ObserveRunWindow(ctx, w)
	if err != nil {
		return nil, err
	}
	for _, sk := range skipped {
		s.logSkippedRun(sk.ID, sk.Err)
	}
	out := make([]*store.Run, 0, len(listed))
	for _, l := range listed {
		if goOnly && !matchesGoOnlyFilter(l.Run, f) {
			continue
		}
		if f.Node != "" && !s.listedRunTouchedNode(ctx, l, f.Node) {
			continue
		}
		out = append(out, l.Run)
		if goOnly && f.Limit > 0 && len(out) == f.Limit {
			break
		}
	}
	return out, nil
}

// skipWarnRelogAfter bounds how often the same unreadable run is
// re-reported. A memoise-forever Warn would silence a genuinely corrupt
// document forever after ONE transient blip (mongo server-selection,
// EMFILE/EACCES) marked its id; re-logging on an interval keeps the
// diagnostic alive without letting a UI poll loop flood the log.
const skipWarnRelogAfter = 10 * time.Minute

// logSkippedRun reports a run id the listing had to skip, deduplicated
// per (id, category). ListRuns keeps returning ids whose document is
// gone (manual deletion, partial purge, migration), so without dedup
// every UI poll re-logs the same line: several WARN lines per second,
// indefinitely, drowning the instance log.
//
// A missing document (ErrRunNotFound) is a stale index entry, not a
// corrupt run: Debug, once — it cannot heal without the id leaving the
// listing anyway. Only an unreadable document rates a Warn, at most
// once per skipWarnRelogAfter.
func (s *Service) logSkippedRun(id string, err error) {
	if s.logger == nil {
		return
	}
	if store.RunAbsent(err) {
		// Never existed, or deleted and tombstoned between the list and
		// the load: gone either way, never an unreadable document.
		if _, dup := s.skipRunLogged.LoadOrStore("gone:"+id, struct{}{}); !dup {
			s.logger.Debug("runview: skip run %s (stale index entry, logged once): %v", id, err)
		}
		return
	}
	// A context error means the CALLER went away (or a deadline blew),
	// not that this document is unreadable — and the listing loop keeps
	// iterating, so ONE cancelled request would mark every remaining id
	// "corrupt" (the mongo store honours the caller's ctx; cloud mode is
	// exactly where the log flood was observed). Report it without
	// memoising.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.logger.Debug("runview: skip run %s (store call interrupted): %v", id, err)
		return
	}
	key := "corrupt:" + id
	if last, ok := s.skipRunLogged.Load(key); ok {
		if ts, ok := last.(time.Time); ok && time.Since(ts) < skipWarnRelogAfter {
			return
		}
	}
	s.skipRunLogged.Store(key, time.Now())
	s.logger.Warn("runview: skip run %s: %v", id, err)
}

// ListCtx is the tenant-aware variant of List: propagates the caller's
// ctx so mongo's tenant_id filter (stamped by requireAuth via
// store.WithIdentity) applies to both the ListRuns and per-id LoadRun
// calls. A cross-tenant caller sees an empty list instead of leaking
// other tenants' run summaries.
func (s *Service) ListCtx(ctx context.Context, f ListFilter) ([]RunSummary, error) {
	runs, err := s.ListRunRecordsCtx(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]RunSummary, 0, len(runs))
	for _, r := range runs {
		out = append(out, s.summarize(r))
	}
	return out, nil
}

// ListChildren returns the summaries of every run whose ParentRunID is
// parentRunID — a run's shard/child subtree (T4b, refs #125), ordered by
// created_at ascending (the store guarantees the ordering). Propagates
// the caller's ctx so the mongo tenant filter applies. Each child is read
// as a listed record (store.ObserveListedRun). A run that fails to load is
// skipped rather than failing the whole listing.
func (s *Service) ListChildren(ctx context.Context, parentRunID string) ([]RunSummary, error) {
	ids, err := s.store.ListChildRuns(ctx, parentRunID)
	if err != nil {
		return nil, err
	}
	out := make([]RunSummary, 0, len(ids))
	for _, id := range ids {
		l, err := store.ObserveListedRun(ctx, s.store, id)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("runview: skip child run %s: %v", id, err)
			}
			continue
		}
		out = append(out, s.summarize(l.Run))
	}
	return out, nil
}

// summarize projects a persisted Run into the lightweight RunSummary
// shape the run list + children endpoint return. Shared so every
// listing surface carries the same derived fields (source-kind
// classification, shard tuple, active flag).
func (s *Service) summarize(r *store.Run) RunSummary {
	return summarizeRun(r, s.manager.Active(r.ID))
}

// summarizeRun is the manager-free core of summarize: it projects a
// persisted Run into a RunSummary given a precomputed active flag. Shared
// by the Service (which knows liveness via its manager) and the cross-store
// read path (BuildChildrenFromStore, where runs are owned by another daemon
// and thus never active in this process).
func summarizeRun(r *store.Run, active bool) RunSummary {
	return RunSummary{
		ID:                r.ID,
		BirthID:           r.BirthID,
		Name:              r.Name,
		WorkflowName:      r.WorkflowName,
		BundleName:        resolveBundleName(r.BundleName, r.BundlePath),
		BundleDisplayName: r.BundleDisplayName,
		SourceKind:        deriveSourceKind(r),
		Source:            cloneRunSource(r.Source),
		TenantID:          r.TenantID,
		RunnerPool:        r.RunnerPool,
		Status:            r.Status,
		FilePath:          r.FilePath,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
		FinishedAt:        r.FinishedAt,
		Error:             r.Error,
		PreEngineRefusal:  clonePreEngineRefusal(r.PreEngineRefusal),
		FailureCode:       r.FailureCode,
		EndReason:         r.EndReason,
		Active:            active,
		FinalCommit:       r.FinalCommit,
		FinalBranch:       r.FinalBranch,
		FinalBranchError:  r.FinalBranchError,
		BankState:         r.BankState(),
		MergedInto:        r.MergedInto,
		MergedCommit:      r.MergedCommit,
		MergeStrategy:     r.MergeStrategy,
		MergeStatus:       r.MergeStatus,
		AutoMerge:         r.AutoMerge,
		WorkDir:           r.WorkDir,
		RepoRoot:          r.RepoRoot,
		ProjectPath:       r.ProjectPath,
		ParentRunID:       r.ParentRunID,
		ParentNodeID:      r.ParentNodeID,
		ShardIndex:        r.ShardIndex,
		ShardCount:        r.ShardCount,
		ShardLabel:        r.ShardLabel,
		RetryAfter:        retryAfterOf(r),
		RetryAttempts:     retryAttemptsOf(r),
	}
}

func clonePreEngineRefusal(source *store.PreEngineRefusal) *store.PreEngineRefusal {
	if source == nil {
		return nil
	}
	cloned := *source
	if source.QueuedAt != nil {
		at := *source.QueuedAt
		cloned.QueuedAt = &at
	}
	return &cloned
}

func cloneRunSource(source *store.RunSource) *store.RunSource {
	if source == nil {
		return nil
	}
	cloned := *source
	return &cloned
}

// retryAfterOf / retryAttemptsOf project the run's retry bookkeeping,
// tolerating every "not armed" shape (no state, no instant) so a caller
// never has to nil-walk two levels.
func retryAfterOf(r *store.Run) *time.Time {
	if r == nil || r.RetryState == nil {
		return nil
	}
	return r.RetryState.RetryAfter
}

func retryAttemptsOf(r *store.Run) int {
	if r == nil || r.RetryState == nil {
		return 0
	}
	return r.RetryState.Attempts
}

// BuildChildrenFromStore returns the shard/child subtree of a run read
// directly off an arbitrary store — the cross-store (?store=) counterpart
// to Service.ListChildren. Runs owned by another daemon are never active in
// this process, so their summaries carry Active=false. Each child is read
// as a listed record (store.ObserveListedRun). A child that fails to load is
// skipped rather than failing the whole listing.
func BuildChildrenFromStore(ctx context.Context, s store.RunStore, parentRunID string) ([]RunSummary, error) {
	ids, err := s.ListChildRuns(ctx, parentRunID)
	if err != nil {
		return nil, err
	}
	out := make([]RunSummary, 0, len(ids))
	for _, id := range ids {
		l, err := store.ObserveListedRun(ctx, s, id)
		if err != nil {
			continue
		}
		out = append(out, summarizeRun(l.Run, false))
	}
	return out, nil
}

// deriveSourceKind classifies how a run was triggered, for list grouping /
// filtering. Derived from the run's source/owner; not persisted. Trigger
// sources (dispatcher, webhook) take precedence over the structural ones
// (fork, shard); a plain human launch (CLI / studio / cloud API) is "manual".
func deriveSourceKind(r *store.Run) string {
	switch {
	case r.Source != nil && r.Source.Kind != "":
		return r.Source.Kind // "dispatcher"
	case strings.HasPrefix(r.OwnerID, "webhook:"):
		return "webhook"
	case r.ForkedFrom != "":
		return "fork"
	case r.ParentRunID != "":
		return "shard"
	default:
		return "manual"
	}
}

// listedRunTouchedNode reports whether the listed run l started nodeID
// (runTouchedNode), its events scanned under the observation its record was
// read under (store.ListedRun.Bind). A record whose observation cannot be
// bound is left out and reported (logSkippedRun).
func (s *Service) listedRunTouchedNode(ctx context.Context, l store.ListedRun, nodeID string) bool {
	bound, err := l.Bind(ctx)
	if err != nil {
		s.logSkippedRun(l.Run.ID, err)
		return false
	}
	return s.runTouchedNode(bound, l.Run.ID, nodeID)
}

// runTouchedNode returns true if the run's events.jsonl contains at
// least one node_started event for nodeID. Short-circuits on first
// match. A scan that fails before a match is treated as "didn't touch" —
// a run we can't read shouldn't surface as a hit — and reported
// (logSkippedRun). A match the scan delivered stands when the scan
// reports an error after it (a journal whose corrupt lines exceed the
// tolerated share): every event it delivered was read under ctx's
// observation.
//
// Streams events through ScanEvents instead of materialising the full
// slice via LoadEvents — long-running runs can have hundreds of MB of
// events.jsonl, and a list filter pass that calls this for every
// candidate run would otherwise be O(N*size) memory.
//
// ctx is the context the run's record was read under (a listed record's
// Bind): the scan reaches the incarnation that record belongs to, or is
// refused.
func (s *Service) runTouchedNode(ctx context.Context, runID, nodeID string) bool {
	hit := false
	if err := s.store.ScanEvents(ctx, runID, func(e *store.Event) bool {
		if e.Type == store.EventNodeStarted && e.NodeID == nodeID {
			hit = true
			return false
		}
		return true
	}); err != nil && !hit {
		s.logSkippedRun(runID, err)
		return false
	}
	return hit
}

func matchesFilter(r *store.Run, f ListFilter) bool {
	return matchesStoreFilter(r, f) && matchesGoOnlyFilter(r, f)
}

// matchesStoreFilter is the part of ListFilter a store.RunWindow carries —
// what an indexed window evaluates in the store.
func matchesStoreFilter(r *store.Run, f ListFilter) bool {
	if f.Status != "" && r.Status != f.Status {
		return false
	}
	if f.Workflow != "" && r.WorkflowName != f.Workflow {
		return false
	}
	if !f.Since.IsZero() && r.UpdatedAt.Before(f.Since) {
		return false
	}
	return true
}

// hasGoOnlyFilter reports whether f sets a filter no store evaluates: the
// repo, bundle and Match predicates and the node scan.
func hasGoOnlyFilter(f ListFilter) bool {
	return f.Repo != "" || f.Bundle != "" || f.Node != "" || f.Match != nil
}

// matchesGoOnlyFilter is the cheap part of the filters no store evaluates;
// the node scan, which reads events, runs after it.
func matchesGoOnlyFilter(r *store.Run, f ListFilter) bool {
	if f.Repo != "" && r.ProjectPath != f.Repo {
		return false
	}
	if f.Bundle != "" && !strings.EqualFold(resolveBundleName(r.BundleName, r.BundlePath), f.Bundle) {
		return false
	}
	if f.Match != nil && !f.Match(r) {
		return false
	}
	return true
}

// Snapshot returns the structured RunSnapshot for runID by folding the
// persisted events through the canonical reducer.
//
// Uses context.Background — does NOT carry caller identity. Use
// SnapshotCtx from cloud HTTP/WS handlers so the mongo tenant filter
// applies.
func (s *Service) Snapshot(runID string) (*RunSnapshot, error) {
	return s.SnapshotCtx(context.Background(), runID)
}

// SnapshotCtx is the tenant-aware variant of Snapshot.
func (s *Service) SnapshotCtx(ctx context.Context, runID string) (*RunSnapshot, error) {
	// Reconcile a still-"pending" run that was merged out-of-band (git CLI
	// / CI) so the run-view stops offering "Squash and merge" for a branch
	// already on the target. Best-effort, and only for "pending": "skipped"
	// is a deliberate branch-only outcome, and failed/conflicted have their
	// own UX.
	if r, err := s.store.LoadRun(ctx, runID); err == nil && r.MergeStatus == store.MergeStatusPending {
		// The guard above admits only merge_status=pending, so that is
		// the only state this CAS can exit from.
		_, _ = s.reconcileOutOfBandMerge(ctx, r, mergeRepoRoot(r), "",
			[]store.MergeStatus{store.MergeStatusPending})
	}
	return BuildSnapshot(ctx, s.store, runID)
}

// SnapshotWithoutReconcileCtx is SnapshotCtx without the out-of-band merge
// reconciliation, for a request that names the birth it expects: such a
// request is an observation and does not write. The reconciliation's merge
// write expects the birth it loaded, so a successor recreated after that
// load is refused rather than written; every other snapshot — a run
// socket's included — reconciles.
func (s *Service) SnapshotWithoutReconcileCtx(ctx context.Context, runID string) (*RunSnapshot, error) {
	return BuildSnapshot(ctx, s.store, runID)
}

// MaxEventsPerPage caps the number of events any single LoadEvents
// response materialises. The original 5000 was tuned for a world where
// tool I/O bodies (multi-MB Bash stdout, LLM thinking blocks) were
// inlined into events.jsonl, so a single page could easily exceed
// 100MB of allocation. The sidecar-blob migration moved those bodies
// out (preview ≤4KB stays inline; the rest lives in
// runs/<id>/tools/<tool_use_id>/{input,output}), bounding per-event
// size to a few KB regardless of payload size.
//
// 25000 keeps the worst-case per-page allocation in the low tens of
// MB on typical events while letting most full runs replay in a
// single round-trip (the WS subscriber + the /events HTTP endpoint
// both paginate, so this is a per-page knob, not a hard ceiling).
// Callers paginate by passing the next page's `from` as
// previous_last.Seq+1; len(out) == cap means "more available".
//
// The canonical value lives in runstream (the streaming seam batches
// replay pages at the same size); this alias keeps the historical
// runview.MaxEventsPerPage name working for the HTTP/WS layer.
func MaxEventsPerPage() int { return runstream.MaxEventsPerPage() }

// SetMaxEventsPerPageForTest lowers the page cap for the duration of a test
// and returns a restore func. One knob, read through one accessor, so a test
// cannot read one value while the streaming seam paginates on another.
func SetMaxEventsPerPageForTest(n int) func() { return runstream.SetMaxEventsPerPageForTest(n) }

// LoadEvents returns events in [from, to] (inclusive on from, exclusive
// on to), capped at MaxEventsPerPage. Pass to=0 for "no upper bound".
// Used by the scrubber to lazy-load segments of a long run.
//
// Streams via store.LoadEventsRange so we never materialise more than
// the page-cap worth of events at once; callers paginate.
//
// Uses context.Background — does NOT carry caller identity. Use
// LoadEventsCtx from cloud HTTP/WS handlers.
func (s *Service) LoadEvents(runID string, from, to int64) ([]*store.Event, error) {
	return s.store.LoadEventsRange(context.Background(), runID, from, to, MaxEventsPerPage())
}

// LoadEventsCtx is the tenant-aware variant of LoadEvents.
func (s *Service) LoadEventsCtx(ctx context.Context, runID string, from, to int64) ([]*store.Event, error) {
	return s.store.LoadEventsRange(ctx, runID, from, to, MaxEventsPerPage())
}

// ScanEventsCtx streams a run's durable event journal under the caller's
// tenant context. Server-side projections use this instead of materialising a
// second transcript or loading an unbounded event slice.
func (s *Service) ScanEventsCtx(ctx context.Context, runID string, visit func(*store.Event) bool) error {
	return s.store.ScanEvents(ctx, runID, visit)
}
