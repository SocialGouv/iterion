package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/SocialGouv/iterion/pkg/alert"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/clock"
	"github.com/SocialGouv/iterion/pkg/lease"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/runwatch"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
)

const (
	assistantWatchSweepInterval = 20 * time.Second
	assistantWatchLease         = 45 * time.Second
	assistantWatchRetryBusy     = 20 * time.Second
	assistantAutoWatchCooldown  = 300
	// assistantWatchSweepPageSize is the number of active watches one sweep
	// reads per page; a shorter page is the last one.
	assistantWatchSweepPageSize = 500
	// assistantWatchHealthPageSize bounds one durable reconciliation pass. A
	// pending health episode holds the cursor before itself, so later pages
	// are never skipped when a child was still progressing.
	assistantWatchHealthPageSize = 250
	// A malformed ParentRunID cycle must not turn one watch into an unbounded
	// control-plane walk. Real trees are far smaller; truncation is logged.
	assistantWatchTreeNodeCap = 5000
	// Wait one normal sweep before waking a supervisor for a newly persisted
	// stall. If progress resumed immediately, alert.Manager has time to append
	// the matching stall_recovered event and the sweep remains quiet.
	assistantWatchStallSettleDelay = assistantWatchSweepInterval
	// assistantWatchLeaseTTLFactor sizes the sweep's lease in sweep intervals:
	// the slack a live holder has to renew (TTL/3 between renewals) against
	// the time a dead one keeps the sweep down (TTL+Retry at most).
	assistantWatchLeaseTTLFactor = 3
)

type assistantWatchCoordinator struct {
	server               *Server
	mu                   sync.RWMutex
	store                runwatch.Store
	runs                 *runview.Service
	botPaths             []string
	generation           uint64
	origin               *assistantWatchCoordinator // non-nil for an immutable operation snapshot
	worker               string
	clock                clock.Clock
	healthMu             sync.RWMutex
	elected              bool          // this replica holds the sweep's lease (runElectedAssistantWatchSweep)
	termStartedAt        time.Time     // when the current term began (setElected), or the runtime was switched under it (setRuntime)
	handover             *lease.Health // the handover policy of this replica's campaign, for the health answer (setHealth)
	lastSweepStartedAt   time.Time
	lastSweepCompletedAt time.Time
	lastSweepDuration    time.Duration
	resumeRun            func(context.Context, runview.ResumeSpec) (*runview.LaunchResult, error) // test seam; nil delegates to server.runs
	sweepPage            int                                                                      // test seam; 0 reads assistantWatchSweepPageSize watches per page
	// wake carries at most one pending sweep request from a request
	// goroutine to sweepLoop. A sweep walks the whole store, so a burst of
	// create/transfer requests must coalesce into ONE extra pass rather
	// than one `go sweep` each — and running on sweepLoop's goroutine is
	// what makes those passes stop when the server drains.
	wake chan struct{}
}

// nudge asks for one extra sweep without blocking the caller, dropping the
// request when a pass is already queued: a sweep re-reads everything, so a
// second pending wake-up would find nothing the first will not.
func (c *assistantWatchCoordinator) nudge() {
	if c == nil || c.worker == "" || c.wake == nil {
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// setRuntime is called under Server.stateMu when publishing a project. The
// service, watch store and catalog paths move together, including overlapping
// swaps. An in-flight operation retains its previous pair through completion.
func (c *assistantWatchCoordinator) setRuntime(runs *runview.Service, watches runwatch.Store, paths []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runs, c.store, c.botPaths = runs, watches, slices.Clone(paths)
	c.generation++
	at := c.now()
	c.healthMu.Lock()
	c.lastSweepStartedAt, c.lastSweepCompletedAt, c.lastSweepDuration = time.Time{}, time.Time{}, 0
	// The sweep's record starts over with its runtime, and so does the
	// health route's grace for a term's first moments.
	c.termStartedAt = at
	c.healthMu.Unlock()
}

func (c *assistantWatchCoordinator) snapshot() *assistantWatchCoordinator {
	if c.origin != nil {
		return c
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return &assistantWatchCoordinator{
		server: c.server, runs: c.runs, store: c.store, botPaths: c.botPaths,
		worker: c.worker, wake: c.wake, resumeRun: c.resumeRun, sweepPage: c.sweepPage,
		generation: c.generation, origin: c,
	}
}

func (c *assistantWatchCoordinator) currentStore() runwatch.Store {
	return assistantWatchContextStore{c.snapshot().store}
}

// A captured catalog travels through nested manifest resolution and the
// service's resume policy, including continuations after a project switch.
type assistantWatchBotPathsKey struct{}

func (c *assistantWatchCoordinator) withBotPaths(ctx context.Context) context.Context {
	if _, ok := ctx.Value(assistantWatchBotPathsKey{}).([]string); ok {
		return ctx
	}
	return context.WithValue(ctx, assistantWatchBotPathsKey{}, c.botPaths)
}

func (s *Server) captureAssistantWatch() *assistantWatchCoordinator {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.assistantWatch != nil {
		return s.assistantWatch.snapshot()
	}
	// Some route-only servers do not start the background coordinator.
	c := &assistantWatchCoordinator{server: s}
	c.setRuntime(s.runs, s.assistantWatches, s.effectivePathsFor(s.cfg.WorkDir))
	return c.snapshot()
}

func (c *assistantWatchCoordinator) now() time.Time {
	if c.origin != nil {
		return c.origin.now()
	}
	c.healthMu.RLock()
	clk := c.clock
	c.healthMu.RUnlock()
	if clk == nil {
		clk = clock.Default
	}
	return clk.Now().UTC()
}

func (c *assistantWatchCoordinator) markSweepStarted(at time.Time) {
	if c.origin != nil {
		root := c.origin
		root.mu.RLock()
		defer root.mu.RUnlock()
		if root.generation != c.generation {
			return
		}
		c = root
	}
	c.healthMu.Lock()
	c.lastSweepStartedAt = at
	c.healthMu.Unlock()
}

func (c *assistantWatchCoordinator) markSweepCompleted(at time.Time, duration time.Duration) {
	if c.origin != nil {
		root := c.origin
		root.mu.RLock()
		defer root.mu.RUnlock()
		if root.generation != c.generation {
			return
		}
		c = root
	}
	c.healthMu.Lock()
	c.lastSweepCompletedAt = at
	c.lastSweepDuration = duration
	c.healthMu.Unlock()
}

type assistantWatchHeartbeat struct {
	Present     bool
	Elected     bool
	StartedAt   time.Time
	CompletedAt time.Time
	Duration    time.Duration
	Stale       bool
	// TermStartedAt is when the replica's current term began, or its
	// runtime was switched: the instant the health route counts a term's
	// first moments from. Nothing a pass does re-stamps it, where StartedAt
	// moves at the top of every pass, failing ones included.
	TermStartedAt time.Time
}

func (c *assistantWatchCoordinator) heartbeat() assistantWatchHeartbeat {
	if c.origin != nil {
		root := c.origin
		root.mu.RLock()
		defer root.mu.RUnlock()
		if root.generation != c.generation {
			return assistantWatchHeartbeat{Present: true, Stale: true}
		}
		c = root
	}
	c.healthMu.RLock()
	elected, term := c.elected, c.termStartedAt
	started, completed, duration := c.lastSweepStartedAt, c.lastSweepCompletedAt, c.lastSweepDuration
	c.healthMu.RUnlock()
	// Stale judges the sweep this replica OWES: a replica that does not hold
	// the lease owes none, and reporting it stale would mark (N-1)/N of the
	// fleet's health answers red for a sweep another replica is running.
	if !elected {
		return assistantWatchHeartbeat{Present: true, Elected: false, StartedAt: started, CompletedAt: completed, Duration: duration, TermStartedAt: term}
	}
	if completed.IsZero() {
		return assistantWatchHeartbeat{Present: true, Elected: true, StartedAt: started, CompletedAt: completed, Duration: duration, Stale: true, TermStartedAt: term}
	}
	return assistantWatchHeartbeat{
		Present: true, Elected: true, StartedAt: started, CompletedAt: completed, Duration: duration,
		Stale: c.now().Sub(completed) > 3*assistantWatchSweepInterval, TermStartedAt: term,
	}
}

func (c *assistantWatchCoordinator) resume(ctx context.Context, spec runview.ResumeSpec) (*runview.LaunchResult, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.resumeRun != nil {
		return c.resumeRun(ctx, spec)
	}
	return c.runs.Resume(ctx, spec)
}

func (s *Server) startAssistantRunWatches() {
	if !s.assistantWatchStarts() || s.assistantWatch != nil {
		return
	}
	ctx, cancelWorker := context.WithCancel(context.Background())
	if err := s.assistantWatches.EnsureSchema(ctx); err != nil {
		cancelWorker()
		s.logWarn("assistant run watch disabled: ensure schema: %v", err)
		return
	}
	c := &assistantWatchCoordinator{server: s, store: s.assistantWatches, worker: "assistant-watch:" + uuid.NewString(), clock: clock.Default, wake: make(chan struct{}, 1)}
	c.setRuntime(s.runs, s.assistantWatches, s.effectivePathsFor(s.cfg.WorkDir))
	s.assistantWatch = c
	done := make(chan struct{})
	s.assistantWatchDone = done
	var unsubscribe func(context.Context)
	if bus := s.eventsBus(); bus != nil {
		cancel, err := bus.Subscribe("assistant-run-watch", trigger.Matcher{Sources: []trigger.Source{trigger.SourceRun}}, c.handleEvent)
		if err != nil {
			s.logWarn("assistant run watch: subscribe: %v", err)
		} else {
			unsubscribe = cancel
		}
	}
	s.assistantWatchCancel = func(cancelCtx context.Context) {
		cancelWorker()
		if unsubscribe != nil {
			unsubscribe(cancelCtx)
		}
	}
	go func() {
		defer close(done)
		s.runElectedAssistantWatchSweep(ctx, c)
	}()
}

// runElectedAssistantWatchSweep campaigns for the sweep's lease and runs the
// sweep loop for as long as this replica holds it. One replica sweeps: a
// pass lists the watchers, loads each one, walks its targets and delivers
// the due episodes — all of it idempotent, so N replicas doing it was only
// ever N times the cost (#2636), and the lease is what turns N into one. A
// replica that is not elected still serves every request and still queues
// its own wake-up on a nudge; that wake is consumed when its next term
// starts, and the holder's own tick covers the gap meanwhile.
//
// Without a usable lease store nothing sweeps, and the refusal is logged:
// a silent skip would be the invisible outage — veilles armed by nobody,
// episodes delivered by nobody, with nothing anywhere naming the worker
// that never ran.
func (s *Server) runElectedAssistantWatchSweep(ctx context.Context, c *assistantWatchCoordinator) {
	campaign, endCampaign := context.WithCancel(ctx)
	defer endCampaign()
	spec := s.assistantWatchLeaseSpec()
	c.setHealth(spec.Health)
	err := lease.Run(campaign, s.leases, spec, func(term context.Context) {
		c.setElected(true)
		defer c.setElected(false)
		c.sweepLoop(term, s.shutdown, spec.Health)
		// A term the shutdown signal ended ends the campaign too: the loop
		// used to return for good on that signal, and re-campaigning here
		// would sweep once per retry until the process exits.
		select {
		case <-s.shutdown:
			endCampaign()
		default:
		}
	})
	if err != nil {
		s.logWarn("assistant run watch sweep NOT started: %v — no replica arms, observes or delivers the assistant's veilles until the lease store is wired", err)
	}
}

// assistantWatchLeaseSpec is the sweep's lease, paced by the sweep interval:
// the holder renews every TTL/3, a candidate retries every interval, and a
// holder that dies is replaced within TTL+Retry — a few intervals without a
// sweep, which the episodes' own retry schedule absorbs. The pace is a test
// seam (assistantWatchLeasePace); a server runs at the sweep interval.
func (s *Server) assistantWatchLeaseSpec() lease.Spec {
	pace := s.assistantWatchLeasePace
	if pace <= 0 {
		pace = assistantWatchSweepInterval
	}
	return lease.Spec{
		Name:   leaseAssistantWatchSweep,
		Owner:  s.replicaID,
		TTL:    assistantWatchLeaseTTLFactor * pace,
		Retry:  pace,
		Info:   s.infof,
		Warn:   s.warnf,
		Health: s.newLeaseHealth(),
	}
}

// setElected records whether this replica currently holds the sweep's lease,
// for the health route (heartbeat). It lands on the root coordinator, so a
// caller holding an operation snapshot writes the field the heartbeat reads
// — without the generation guard the project-scoped writers carry: the lease
// is the replica's, not the project's, and a project switch must not drop
// the write.
func (c *assistantWatchCoordinator) setElected(elected bool) {
	if c.origin != nil {
		c = c.origin
	}
	at := c.now()
	c.healthMu.Lock()
	c.elected = elected
	if elected {
		// A term starts here, and nothing a pass does re-stamps it: the
		// health route counts a term's first moments from this instant, not
		// from the last pass that started — a failing pass starts again
		// every interval and would stay "fresh" for ever.
		c.termStartedAt = at
	}
	c.healthMu.Unlock()
}

// setHealth records the campaign's handover policy so the health answer can
// report it. It lands on the root coordinator for the reason setElected's
// writes do: the policy is the REPLICA's, not the project's, and a project
// switch must not drop it.
func (c *assistantWatchCoordinator) setHealth(h *lease.Health) {
	if c.origin != nil {
		c = c.origin
	}
	c.healthMu.Lock()
	c.handover = h
	c.healthMu.Unlock()
}

// handoverState is the handover as the health answer reports it, and the zero
// state when no campaign has armed one — a local process, a server whose
// sweep never started.
func (c *assistantWatchCoordinator) handoverState() lease.HandoverState {
	if c.origin != nil {
		c = c.origin
	}
	c.healthMu.RLock()
	h := c.handover
	c.healthMu.RUnlock()
	return h.Snapshot()
}

func (c *assistantWatchCoordinator) sweepLoop(ctx context.Context, shutdown <-chan struct{}, health *lease.Health) {
	ticker := time.NewTicker(assistantWatchSweepInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		// Reconcile persisted watches immediately, including those created
		// while the server was stopped. Every subsequent wake coalesces here.
		// A term K passes of which reached nothing ends here: returning
		// releases the lease (lease.Run) so a replica that can read the store
		// arms, observes and delivers instead (#2685).
		if health.Observe(c.sweep(ctx)) {
			return
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-shutdown:
			return
		case <-c.wake:
		case <-ticker.C:
		}
	}
}

// A dependency may return a cancellation error without canceling its caller's
// context. Neither case is evidence that a target disappeared or an episode
// failed. In particular FS stores may ignore ctx, so guard follow-on effects.
func assistantWatchCanceled(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// The bus unsubscribe waits, within a bounded budget, for its callback to
// return (eventbus.DefaultSubscribeCancelBudget — #1343 made the property
// hold on NATSBus too). Keep that callback free of store I/O: both events
// and HTTP requests only wake the lifecycle worker, whose sweep derives
// tenant-scoped outcomes from durable state.
func (c *assistantWatchCoordinator) handleEvent(ctx context.Context, ev trigger.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ev.Source == trigger.SourceRun {
		c.nudge()
	}
	return nil
}

// sweep runs one pass and reports what it was worth, for the handover
// (#2685). The pass's items are its DELIVERIES — the episodes it resumes an
// assistant with (attempt, through recordWatchDelivery) — never its scan: a
// holder whose store reads succeed while its resume path reaches nothing
// would otherwise read progressed on every pass and keep the net for ever.
// A store read that fails (the upper bound, a page, a target, the due
// episodes) is still a failure the verdict classifies, while a store that
// answers "no such run" has ANSWERED. A pass over armed watches with nothing
// due, like a fleet with no armed watch, delivers nothing and is idle.
func (c *assistantWatchCoordinator) sweep(ctx context.Context) lease.PassVerdict {
	var pass lease.Pass
	if err := ctx.Err(); err != nil {
		return pass.Verdict()
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = withWatchPass(ctx, &pass)
	started := c.now()
	c.markSweepStarted(started)
	ws := c.currentStore()
	upper, err := ws.ActiveWatchUpperBound(ctx)
	if err != nil {
		c.server.logWarn("assistant run watch: active watch upper bound: %v", err)
		pass.FailedUnlessDone(ctx, err)
		return pass.Verdict()
	}
	pageSize := c.sweepPage
	if pageSize == 0 {
		pageSize = assistantWatchSweepPageSize
	}
	var after *runwatch.WatchCursor
	for upper != nil {
		if ctx.Err() != nil {
			return pass.Verdict()
		}
		watches, err := ws.ListActivePage(ctx, after, *upper, pageSize)
		if err != nil {
			c.server.logWarn("assistant run watch: list active page: %v", err)
			pass.FailedUnlessDone(ctx, err)
			return pass.Verdict()
		}
		// The page's answer is not an item of the pass: reading the watches
		// proves the store, not that anything they owe reaches an assistant.
		if len(watches) == 0 {
			break
		}
		for _, w := range watches {
			if ctx.Err() != nil {
				return pass.Verdict()
			}
			if c.server.cfg.Mode == "cloud" && w.TenantID == "" {
				c.server.logWarn("assistant run watch: skip watch %s without cloud tenant", w.ID)
				continue
			}
			rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
			target, err := c.runs.LoadRunCtx(rctx, w.TargetRunID)
			if assistantWatchCanceled(ctx, err) {
				return pass.Verdict()
			}
			if err != nil && !errors.Is(err, store.ErrRunNotFound) && !errors.Is(err, store.ErrRunDeleted) {
				// A target the store could not answer for at all: the item
				// was attempted and did not complete. An absent or deleted
				// run IS an answer, and the stop below is this pass doing
				// its work.
				pass.Failed(err)
			}
			if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrRunDeleted) {
				_ = c.stopWatch(rctx, w, runwatch.WatchStopped, "target_missing", time.Now().UTC())
				continue
			}
			if err != nil {
				continue
			}
			now := time.Now().UTC()
			started := w.CreatedAt
			if w.TreeTrackingStartedAt == nil {
				// Legacy watches baseline their already-existing descendants exactly
				// once at upgrade. New watches already carry CreatedAt here.
				started = now
			}
			w, err = ws.InitializeTreeTracking(rctx, w.ID, w.TenantID, started, now)
			if err != nil {
				c.server.logWarn("assistant run watch: initialize tree tracking watch=%s: %v", w.ID, err)
				continue
			}
			tree := c.loadWatchTree(rctx, target)
			observations := c.ensureTreeObservations(rctx, w, tree, now)
			c.observePausedHumanGatesInTree(rctx, w, tree)
			for _, observed := range tree.runs {
				if cursor, ok := observations[observed.ID]; ok {
					c.observeRunHealthInTree(rctx, w, observed, cursor, tree)
				}
				c.observeTerminalStateForWatch(rctx, w, observed, false)
			}
			assistant, aerr := c.runs.LoadRunCtx(rctx, w.AssistantRunID)
			if aerr == nil && assistantWatchStopsForStatus(assistant.Status) {
				_ = c.stopWatch(rctx, w, runwatch.WatchStopped, "assistant_"+string(assistant.Status), time.Now().UTC())
			}
		}
		last := watches[len(watches)-1]
		after = &runwatch.WatchCursor{CreatedAt: last.CreatedAt, ID: last.ID}
		if len(watches) < pageSize {
			break
		}
	}
	if ctx.Err() != nil {
		return pass.Verdict()
	}
	c.reconcileArmedWatches(ctx)
	c.deliverDue(ctx, 100)
	if ctx.Err() != nil {
		return pass.Verdict()
	}
	c.markSweepCompleted(c.now(), c.now().Sub(started))
	return pass.Verdict()
}

// watchPassKey carries the pass a sweep is accounting into down to the
// deliveries it reaches (attempt), which several observers call from inside
// the pass with their own signatures. It is distinct from gatePassKey so a
// gate pass and a watch pass can never account into each other.
type watchPassKey struct{}

// withWatchPass installs the pass the deliveries under ctx report into.
func withWatchPass(ctx context.Context, pass *lease.Pass) context.Context {
	return context.WithValue(ctx, watchPassKey{}, pass)
}

// watchPassOf reads it back; nil when no pass is accounting — a delivery
// reached outside an elected sweep (an observer called on another path, a
// test calling attempt directly) — and recording into a nil pass is a no-op.
func watchPassOf(ctx context.Context) *lease.Pass {
	pass, _ := ctx.Value(watchPassKey{}).(*lease.Pass)
	return pass
}

// recordWatchDelivery records what ONE delivery learned about this replica's
// delivery path, into the pass the term is accounting into. The far side is
// the delivery path itself — the episode's create and claim, the resume that
// hands it to the assistant, then the write that marks it delivered — so nil
// is a delivery that completed and a transport-class error
// (lease.TransportFailure: a network or queue that accepted nothing) is one
// that reached nothing, which reads unreachable.
//
// Any other failure records nothing. The delivery path cannot attribute it
// to the far side answering: a resume cloudpublisher refuses locally before
// any publish (a credential at capacity, a validation) never left this node,
// and a bare cancellation is a call cut off, evidence about nothing.
// Recorded, either would read refused — the verdict that clears the run of
// unreachable passes a handover counts, so one such episode anywhere in the
// fleet would keep a holder whose every publish times out for ever. The
// classification is lease.TransportFailure's, cause by cause, so a
// cancellation joined to a reach failure still reads unreachable. The
// UnlessDone recorders refuse the term's own end (pkg/lease/health.go).
func recordWatchDelivery(ctx context.Context, err error) {
	switch {
	case err == nil:
		watchPassOf(ctx).SucceededUnlessDone(ctx)
	case lease.TransportFailure(err):
		watchPassOf(ctx).FailedUnlessDone(ctx, err)
	}
}

type assistantWatchTree struct {
	runs     []*store.Run
	children map[string][]*store.Run
}

func (c *assistantWatchCoordinator) loadWatchTree(ctx context.Context, root *store.Run) assistantWatchTree {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	tree := assistantWatchTree{children: map[string][]*store.Run{}}
	if root == nil {
		return tree
	}
	queue := []*store.Run{root}
	seen := map[string]bool{root.ID: true}
	for len(queue) > 0 && len(tree.runs) < assistantWatchTreeNodeCap && ctx.Err() == nil {
		current := queue[0]
		queue = queue[1:]
		tree.runs = append(tree.runs, current)
		ids, err := c.runs.RunStore().ListChildRuns(ctx, current.ID)
		if err != nil {
			c.server.logWarn("assistant run watch: list children for tree target %s: %v", current.ID, err)
			continue
		}
		sort.Strings(ids)
		for _, id := range ids {
			if ctx.Err() != nil {
				return tree
			}
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			child, err := c.runs.LoadRunCtx(ctx, id)
			if err != nil {
				c.server.logWarn("assistant run watch: load tree child %s: %v", id, err)
				continue
			}
			tree.children[current.ID] = append(tree.children[current.ID], child)
			queue = append(queue, child)
		}
	}
	if len(queue) > 0 {
		c.server.logWarn("assistant run watch: tree target %s exceeded %d nodes; sweep truncated", root.ID, assistantWatchTreeNodeCap)
	}
	return tree
}

func (c *assistantWatchCoordinator) ensureTreeObservations(ctx context.Context, w runwatch.Watch, tree assistantWatchTree, now time.Time) map[string]runwatch.RunObservation {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	out := make(map[string]runwatch.RunObservation, len(tree.runs))
	trackingStarted := w.CreatedAt
	if w.TreeTrackingStartedAt != nil {
		trackingStarted = *w.TreeTrackingStartedAt
	}
	for _, observed := range tree.runs {
		if ctx.Err() != nil {
			return out
		}
		seed := runview.NoEventsSeq
		if observed.ID == w.TargetRunID {
			seed = w.LastObservedEventSeq
		} else if observed.CreatedAt.Before(trackingStarted) {
			if snap, err := c.runs.SnapshotCtx(store.WithIdentity(ctx, w.TenantID, w.OwnerID), observed.ID); err == nil && snap != nil {
				seed = snap.LastSeq
			}
		}
		entry := runwatch.RunObservation{RunID: observed.ID, EventSeq: seed, FirstObservedAt: now}
		persisted, _, err := c.currentStore().EnsureRunObservation(ctx, w.ID, w.TenantID, entry, now)
		if err != nil {
			c.server.logWarn("assistant run watch: initialize observation watch=%s run=%s: %v", w.ID, observed.ID, err)
			continue
		}
		out[observed.ID] = persisted
	}
	return out
}

// observePausedHumanGates finds real human gates anywhere below a watched
// root. A subbot pause deliberately leaves its parent running, so observing
// only the root outcome event would never wake the supervising assistant.
// Episodes are keyed to the paused child's stable outcome id, making this
// sweep idempotent across restarts and repeated reconciliation passes.
func (c *assistantWatchCoordinator) observePausedHumanGates(ctx context.Context, w runwatch.Watch, target *store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if !watchIncludes(w, trigger.KindRunPaused) || target == nil {
		return
	}
	rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	c.observePausedHumanGatesInTree(ctx, w, c.loadWatchTree(rctx, target))
}

func (c *assistantWatchCoordinator) observePausedHumanGatesInTree(ctx context.Context, w runwatch.Watch, tree assistantWatchTree) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if !watchIncludes(w, trigger.KindRunPaused) {
		return
	}
	for _, current := range tree.runs {
		if current.Status == store.RunStatusPausedWaitingHuman && current.Checkpoint != nil {
			c.observePausedHumanGate(ctx, w, current)
		}
	}
}

func (c *assistantWatchCoordinator) observePausedHumanGate(ctx context.Context, w runwatch.Watch, gate *store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if gate == nil || gate.Checkpoint == nil || gate.Status != store.RunStatusPausedWaitingHuman {
		return
	}
	now := time.Now().UTC()
	eventID := trigger.RunOutcomeEventID(gate.ID, string(gate.Status), gate.Checkpoint.InteractionID, gate.UpdatedAt)
	ep := runwatch.Episode{
		ID:                  episodeID(w.ID, eventID),
		WatchID:             w.ID,
		TenantID:            w.TenantID,
		TargetRunID:         w.TargetRunID,
		ObservedRunID:       gate.ID,
		AssistantRunID:      w.AssistantRunID,
		OutcomeEventID:      eventID,
		Kind:                trigger.KindRunPaused,
		PausedRunID:         gate.ID,
		PausedNodeID:        gate.Checkpoint.NodeID,
		PausedInteractionID: gate.Checkpoint.InteractionID,
		FailureFingerprint:  "paused:" + gate.ID + ":" + gate.Checkpoint.InteractionID,
		State:               runwatch.EpisodePending,
		NextAttemptAt:       now,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	created, err := c.currentStore().CreateEpisode(ctx, ep)
	if err != nil {
		c.server.logWarn("assistant run watch: create paused-gate episode target=%s gate=%s: %v", w.TargetRunID, gate.ID, err)
		recordWatchDelivery(ctx, err)
		return
	}
	if created {
		c.attempt(ctx, ep.ID)
	}
}

// observeRunHealth reconciles persisted alert episodes. The trigger bus is a
// fast path elsewhere in the product, but it is intentionally lossy, so a
// supervisor wake-up must be derived from this durable event stream.
func (c *assistantWatchCoordinator) observeRunHealth(ctx context.Context, w runwatch.Watch, target *store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if target == nil {
		return
	}
	rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	tree := c.loadWatchTree(rctx, target)
	observations := c.ensureTreeObservations(ctx, w, tree, time.Now().UTC())
	if cursor, ok := observations[target.ID]; ok {
		c.observeRunHealthInTree(ctx, w, target, cursor, tree)
	}
}

func (c *assistantWatchCoordinator) observeRunHealthInTree(ctx context.Context, w runwatch.Watch, target *store.Run, cursor runwatch.RunObservation, tree assistantWatchTree) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if !watchIncludes(w, trigger.KindRunStalled) || target == nil || target.Status != store.RunStatusRunning {
		return
	}
	from := cursor.EventSeq + 1
	if from < 0 {
		from = 0
	}
	rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	events, err := c.runs.RunStore().LoadEventsRange(rctx, target.ID, from, 0, assistantWatchHealthPageSize)
	if err != nil || len(events) == 0 {
		if err != nil {
			c.server.logWarn("assistant run watch: reconcile health target %s: %v", target.ID, err)
		}
		return
	}

	now := time.Now().UTC()
	advanceTo := events[len(events)-1].Seq
	for i, evt := range events {
		if evt.Type != store.EventRunHealth || healthKind(evt) != "stall" {
			continue
		}
		if recovered, ok := matchingHealthRecovery(events[i+1:], evt); ok {
			c.logHealthInfo("suppress recovered stall target=%s stall_seq=%d recovery_seq=%d", target.ID, evt.Seq, recovered.Seq)
			continue
		}
		// A transient alert that has just been persisted gets one full sweep
		// interval for its recovery twin to arrive. Keep the cursor before the
		// stall so the next pass observes that twin if it appears.
		if !evt.Timestamp.IsZero() && now.Sub(evt.Timestamp) < assistantWatchStallSettleDelay {
			advanceTo = evt.Seq - 1
			c.logHealthInfo("pending young stall target=%s seq=%d", target.ID, evt.Seq)
			break
		}
		progressing, progressErr := c.hasProgressingDescendantInTree(rctx, tree, target.ID, now)
		if assistantWatchCanceled(ctx, progressErr) {
			return
		}
		if progressErr != nil || progressing {
			advanceTo = evt.Seq - 1
			if progressErr != nil {
				c.server.logWarn("assistant run watch: retain stall target=%s seq=%d: descendant check: %v", target.ID, evt.Seq, progressErr)
			} else {
				c.logHealthInfo("suppress active-descendant stall target=%s seq=%d", target.ID, evt.Seq)
			}
			break
		}
		ep := runwatch.Episode{
			ID: episodeID(w.ID, trigger.RunHealthEventID(target.ID, evt.Seq)), WatchID: w.ID, TenantID: w.TenantID,
			TargetRunID: w.TargetRunID, ObservedRunID: target.ID, AssistantRunID: w.AssistantRunID,
			OutcomeEventID: trigger.RunHealthEventID(target.ID, evt.Seq), Kind: trigger.KindRunStalled,
			HealthEventSeq: evt.Seq, HealthNodeID: evt.NodeID, HealthReason: healthReason(evt),
			FailureFingerprint: "health:stall:" + evt.NodeID,
			State:              runwatch.EpisodePending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
		}
		created, createErr := c.currentStore().CreateEpisode(ctx, ep)
		if createErr != nil {
			c.server.logWarn("assistant run watch: create stall episode target=%s seq=%d: %v", target.ID, evt.Seq, createErr)
			recordWatchDelivery(ctx, createErr)
			advanceTo = evt.Seq - 1
			break
		}
		if created {
			c.attempt(ctx, ep.ID)
		}
	}
	if advanceTo > cursor.EventSeq {
		if err := c.currentStore().AdvanceObservedRunEventSeq(ctx, w.ID, w.TenantID, target.ID, advanceTo, now); err != nil {
			c.server.logWarn("assistant run watch: advance health cursor watch=%s target=%s: %v", w.ID, target.ID, err)
		}
	}
}

func (c *assistantWatchCoordinator) logHealthInfo(format string, args ...any) {
	if c.server.logger != nil {
		c.server.logger.Info("assistant run watch: "+format, args...)
	}
}

func healthKind(evt *store.Event) string {
	if evt == nil || evt.Data == nil {
		return ""
	}
	kind, _ := evt.Data["kind"].(string)
	return kind
}

func healthReason(evt *store.Event) string {
	if evt == nil || evt.Data == nil {
		return ""
	}
	reason, _ := evt.Data["reason"].(string)
	return reason
}

func matchingHealthRecovery(events []*store.Event, stall *store.Event) (*store.Event, bool) {
	if stall == nil {
		return nil, false
	}
	for _, evt := range events {
		if evt.Type == store.EventRunHealth && evt.NodeID == stall.NodeID && healthKind(evt) == "stall_recovered" {
			return evt, true
		}
	}
	return nil, false
}

func (c *assistantWatchCoordinator) hasProgressingDescendantInTree(ctx context.Context, tree assistantWatchTree, targetID string, now time.Time) (bool, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	window := alert.DefaultStallTimeout
	if m := c.runs.AlertManager(); m != nil && m.StallTimeout() > 0 {
		window = m.StallTimeout()
	}
	deadline := now.Add(-window)
	rs := c.runs.RunStore()
	queue := []string{targetID}
	seen := map[string]bool{targetID: true}
	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]
		for _, child := range tree.children[parentID] {
			if child == nil || child.ID == "" || seen[child.ID] {
				continue
			}
			seen[child.ID] = true
			queue = append(queue, child.ID)
			if child.Status == store.RunStatusQueued {
				return true, nil
			}
			if child.Status != store.RunStatusRunning {
				continue
			}
			// A just-created running descendant can have no persisted event
			// yet. Its creation timestamp is enough to cover startup.
			if child.CreatedAt.After(deadline) {
				return true, nil
			}
			progressing := false
			err := rs.ScanEvents(ctx, child.ID, func(evt *store.Event) bool {
				if evt.Type != store.EventRunHealth && evt.Timestamp.After(deadline) {
					progressing = true
					return false
				}
				return true
			})
			if err != nil {
				return false, err
			}
			if progressing {
				return true, nil
			}
		}
	}
	return false, nil
}

func (c *assistantWatchCoordinator) observeFailure(ctx context.Context, tenant, targetID, eventID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	rctx := store.WithIdentity(ctx, tenant, "")
	observed, err := c.runs.LoadRunCtx(rctx, targetID)
	if err != nil {
		return err
	}
	watches, err := c.coveringWatches(rctx, tenant, observed)
	if err != nil {
		return err
	}
	for _, w := range watches {
		if err := c.observeFailureForWatch(rctx, w, observed, eventID); err != nil {
			return err
		}
	}
	return nil
}

func (c *assistantWatchCoordinator) observeFailureForWatch(ctx context.Context, w runwatch.Watch, observed *store.Run, eventID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if observed == nil || !watchIncludes(w, trigger.KindRunFailed) {
		return nil
	}
	// The native retry sweeper already owns this episode. Waking a model now
	// would spend a turn diagnosing a failure that is scheduled to disappear.
	// Read on the run's own failure: an unknown continuation is a lane that
	// never states one, and the model is woken as it always was.
	if runWillResume(observed, true, time.Now().UTC()) {
		return nil
	}
	rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	resolved, err := loadAssistantRun(rctx, observed.ID, c.runs.RunStore())
	if err != nil {
		return nil
	}
	now := time.Now().UTC()
	ep := runwatch.Episode{
		ID: episodeID(w.ID, eventID), WatchID: w.ID, TenantID: w.TenantID,
		TargetRunID: w.TargetRunID, ObservedRunID: observed.ID, AssistantRunID: w.AssistantRunID,
		OutcomeEventID: eventID, Kind: trigger.KindRunFailed, FailureFingerprint: assistantFailureFingerprint(resolved),
		State: runwatch.EpisodePending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
	}
	created, err := c.currentStore().CreateEpisode(ctx, ep)
	if err != nil {
		recordWatchDelivery(ctx, err)
		return err
	}
	if created {
		c.attempt(ctx, ep.ID)
	}
	return nil
}

func watchIncludes(w runwatch.Watch, kind string) bool {
	for _, candidate := range w.Kinds {
		if candidate == kind {
			return true
		}
	}
	return false
}

func (c *assistantWatchCoordinator) observeTerminal(ctx context.Context, tenant, targetID, eventID, kind string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	rctx := store.WithIdentity(ctx, tenant, "")
	observed, err := c.runs.LoadRunCtx(rctx, targetID)
	if err != nil {
		return err
	}
	watches, err := c.coveringWatches(rctx, tenant, observed)
	if err != nil {
		return err
	}
	for _, w := range watches {
		if err := c.observeTerminalForWatch(rctx, w, observed, eventID, kind); err != nil {
			return err
		}
	}
	return nil
}

func (c *assistantWatchCoordinator) coveringWatches(ctx context.Context, tenant string, observed *store.Run) ([]runwatch.Watch, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if observed == nil {
		return nil, nil
	}
	ws := c.currentStore()
	rctx := store.WithIdentity(ctx, tenant, "")
	seenRuns := map[string]bool{}
	seenWatches := map[string]bool{}
	var out []runwatch.Watch
	for current := observed; current != nil && current.ID != "" && !seenRuns[current.ID]; {
		seenRuns[current.ID] = true
		watches, err := ws.ListActiveByTarget(ctx, tenant, current.ID)
		if err != nil {
			return nil, err
		}
		for _, watch := range watches {
			if !seenWatches[watch.ID] {
				seenWatches[watch.ID] = true
				out = append(out, watch)
			}
		}
		if current.ParentRunID == "" {
			break
		}
		parent, err := c.runs.LoadRunCtx(rctx, current.ParentRunID)
		if err != nil {
			break
		}
		current = parent
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (c *assistantWatchCoordinator) observeTerminalForWatch(ctx context.Context, w runwatch.Watch, observed *store.Run, eventID, kind string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if observed == nil {
		return nil
	}
	// A successful child is progress inside the rooted tree. It must neither
	// wake Copi nor pass through the legacy branch that resolves a watch when
	// run.finished is not selected.
	if kind == trigger.KindRunFinished && observed.ID != w.TargetRunID {
		return nil
	}
	// Done is the sole root-owned automatic end of a watch. Cancellation is
	// resumable and transient during rewind, so it never resolves the link.
	if kind == trigger.KindRunFinished && !watchIncludes(w, kind) {
		return c.stopWatch(ctx, w, runwatch.WatchResolved, "target_"+kind, time.Now().UTC())
	}
	if !watchIncludes(w, kind) {
		return nil
	}
	now := time.Now().UTC()
	ep := runwatch.Episode{
		ID: episodeID(w.ID, eventID), WatchID: w.ID, TenantID: w.TenantID,
		TargetRunID: w.TargetRunID, ObservedRunID: observed.ID, AssistantRunID: w.AssistantRunID,
		OutcomeEventID: eventID, Kind: kind, FailureFingerprint: "outcome:" + kind,
		State: runwatch.EpisodePending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
	}
	created, err := c.currentStore().CreateEpisode(ctx, ep)
	if err != nil {
		recordWatchDelivery(ctx, err)
		return err
	}
	if created {
		c.attempt(ctx, ep.ID)
	}
	return nil
}

func assistantFailureFingerprint(r *assistantResolvedRun) string {
	if r == nil {
		return "unknown"
	}
	errorExcerpt := stableFailureText(r.Error)
	sum := sha256.Sum256([]byte(r.FailingNode + "\x00" + r.ErrorCode + "\x00" + errorExcerpt))
	return r.FailingNode + ":" + r.ErrorCode + ":" + hex.EncodeToString(sum[:8])
}

var volatileFailureText = regexp.MustCompile(`(?i)(?:\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b|\b\d{4}-\d{2}-\d{2}T[^ ]+|\b0x[0-9a-f]+\b)`)

func stableFailureText(s string) string {
	s = strings.Join(strings.Fields(volatileFailureText.ReplaceAllString(s, "<volatile>")), " ")
	return truncateRunes(s, assistantContextMaxError)
}

func episodeID(watchID, outcomeID string) string {
	sum := sha256.Sum256([]byte(watchID + "\x00" + outcomeID))
	return "watch-episode-" + hex.EncodeToString(sum[:16])
}

func (c *assistantWatchCoordinator) deliverDue(ctx context.Context, limit int) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ws := c.currentStore()
	episodes, err := ws.ListDueEpisodes(ctx, time.Now().UTC(), limit)
	if err != nil {
		c.server.logWarn("assistant run watch: list episodes: %v", err)
		watchPassOf(ctx).FailedUnlessDone(ctx, err)
		return
	}
	for _, ep := range episodes {
		if ctx.Err() != nil {
			return
		}
		c.attempt(store.WithTenant(ctx, ep.TenantID), ep.ID)
	}
}

func (c *assistantWatchCoordinator) attempt(ctx context.Context, episodeID string) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ws := c.currentStore()
	now := time.Now().UTC()
	ep, won, err := ws.ClaimEpisode(ctx, episodeID, c.worker, now, assistantWatchLease)
	if err != nil {
		recordWatchDelivery(ctx, err)
	}
	if err != nil || !won {
		return
	}
	release := func(base, max time.Duration, reason string) {
		delay := assistantWatchRetryDelay(ep.Attempts, base, max)
		if ep.Attempts >= 8 && ep.Attempts&(ep.Attempts-1) == 0 {
			c.server.logWarn(
				"assistant run watch: episode %s (watch %s, target %s) remains pending after %d attempts — %s; retrying in %s",
				ep.ID, ep.WatchID, ep.TargetRunID, ep.Attempts, reason, delay,
			)
		}
		_ = ws.ReleaseEpisode(ctx, ep.ID, c.worker, now.Add(delay), reason)
	}
	ctx = store.WithTenant(ctx, ep.TenantID)
	w, err := ws.GetWatch(ctx, ep.WatchID)
	if assistantWatchCanceled(ctx, err) {
		return
	}
	if err != nil || w.State != runwatch.WatchActive || w.TenantID != ep.TenantID || (c.server.cfg.Mode == "cloud" && w.TenantID == "") {
		_ = ws.BlockEpisode(ctx, ep.ID, c.worker, now, "watch_not_active")
		return
	}
	if w.LastDeliveredAt != nil && w.CooldownSeconds > 0 {
		next := w.LastDeliveredAt.Add(time.Duration(w.CooldownSeconds) * time.Second)
		if next.After(now) {
			_ = ws.ReleaseEpisode(ctx, ep.ID, c.worker, next, "cooldown")
			return
		}
	}
	rctx := store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	assistant, err := c.runs.LoadRunCtx(rctx, w.AssistantRunID)
	if assistantWatchCanceled(ctx, err) {
		return
	}
	if err != nil {
		release(time.Minute, 15*time.Minute, "assistant_unavailable")
		return
	}
	switch assistant.Status {
	case store.RunStatusRunning, store.RunStatusQueued:
		release(assistantWatchRetryBusy, 5*time.Minute, "assistant_busy")
		return
	case store.RunStatusPausedOperator:
		release(time.Minute, 15*time.Minute, "assistant_paused_by_operator")
		return
	case store.RunStatusFailedResumable:
		release(time.Minute, 15*time.Minute, "assistant_failed_resumable")
		return
	case store.RunStatusPausedWaitingHuman:
		// handled below
	default:
		_ = ws.BlockEpisode(ctx, ep.ID, c.worker, now, "assistant_"+string(assistant.Status))
		_ = c.stopWatch(ctx, w, runwatch.WatchStopped, "assistant_"+string(assistant.Status), now)
		return
	}
	nodeID, hostField, err := c.server.safeAssistantWatchPause(rctx, assistant)
	if assistantWatchCanceled(ctx, err) {
		return
	}
	if err != nil || assistant.Checkpoint == nil || assistant.Checkpoint.NodeID != nodeID {
		// Most importantly this covers ask_user mid-turn: its checkpoint is the
		// agent node, not the manifest chat node, so the pending question is never stolen.
		release(assistantWatchRetryBusy, 5*time.Minute, "assistant_not_at_chat_boundary")
		return
	}
	if assistantBudgetNearCap(assistant) {
		release(5*time.Minute, 30*time.Minute, "assistant_budget_near_cap")
		return
	}
	target, err := loadAssistantRun(rctx, w.TargetRunID, c.runs.RunStore())
	if assistantWatchCanceled(ctx, err) {
		return
	}
	if err != nil {
		release(time.Minute, 15*time.Minute, "target_unavailable")
		return
	}
	observedID := ep.ObservedRunID
	if observedID == "" && ep.PausedRunID != "" {
		observedID = ep.PausedRunID
	}
	if observedID == "" {
		observedID = ep.TargetRunID
	}
	observed := target
	if observedID != w.TargetRunID {
		observed, err = loadAssistantRun(rctx, observedID, c.runs.RunStore())
		if assistantWatchCanceled(ctx, err) {
			return
		}
		if err != nil {
			release(time.Minute, 15*time.Minute, "outcome_run_unavailable")
			return
		}
	}
	eventKind := ep.Kind
	if eventKind == "" {
		eventKind = trigger.KindRunFailed
	}
	if eventKind == trigger.KindRunCancelled && observed.Status != store.RunStatusCancelled {
		// Rewind claims cancelled only briefly before parking paused_operator.
		// A delayed episode about that transient state is stale, not a reason to
		// wake the assistant; completing it keeps the watch itself active.
		_ = ws.CompleteEpisode(ctx, ep.ID, c.worker, time.Now().UTC())
		return
	}
	hostEvent := map[string]any{
		"kind": "assistant-watch-event", "event": eventKind, "watch_id": w.ID,
		"episode_id": ep.ID, "outcome_event_id": ep.OutcomeEventID,
		"mode": string(w.Mode), "target_run": target,
		"outcome_run": observed,
		"authority":   "iterion-host", "operator_authorized": false,
	}
	if eventKind == trigger.KindRunStalled {
		hostEvent["health"] = map[string]any{
			"event_seq": ep.HealthEventSeq,
			"node_id":   ep.HealthNodeID,
			"reason":    ep.HealthReason,
		}
	}
	if eventKind == trigger.KindRunPaused {
		active, gateErr := c.pausedGateStillActive(rctx, ep)
		if assistantWatchCanceled(ctx, gateErr) {
			return
		}
		if !active {
			_ = ws.CompleteEpisode(ctx, ep.ID, c.worker, time.Now().UTC())
			return
		}
		hostEvent["human_gate"] = map[string]any{
			"run_id":         ep.PausedRunID,
			"node_id":        ep.PausedNodeID,
			"interaction_id": ep.PausedInteractionID,
			"status":         string(store.RunStatusPausedWaitingHuman),
		}
	}
	hostInputs, err := c.server.assistantChatHostInputsWithService(rctx, c.runs, assistant)
	if assistantWatchCanceled(ctx, err) {
		return
	}
	if err != nil {
		_ = ws.ReleaseEpisode(ctx, ep.ID, c.worker, now.Add(assistantWatchRetryBusy), "chat_history_projection_failed")
		return
	}
	if _, err := c.resume(rctx, runview.ResumeSpec{
		RunID: assistant.ID, FilePath: assistant.FilePath,
		Answers: map[string]any{hostField: hostEvent}, HostInputs: hostInputs,
		// This is a host-attested delivery at a verified chat boundary, not
		// an operator's resume. Copi's own configuration may legitimately
		// have changed in a product deploy since it armed the veille; without
		// Force the durable episode would remain pending until it expires and
		// the assistant would silently stop watching the target.
		Force: true,
	}); err != nil {
		// Accounted before the cancellation guard below: that guard also
		// returns on a DeadlineExceeded under a live ctx, which is how a
		// bounded call to an unreachable queue ends, and the recorder itself
		// refuses the term's own end.
		recordWatchDelivery(ctx, err)
		if assistantWatchCanceled(ctx, err) {
			return
		}
		_ = ws.ReleaseEpisode(ctx, ep.ID, c.worker, now.Add(assistantWatchRetryBusy), truncateRunes(err.Error(), 300))
		return
	}
	if err := ws.CompleteEpisode(ctx, ep.ID, c.worker, time.Now().UTC()); err != nil {
		c.server.logWarn("assistant run watch: mark episode %s delivered: %v", ep.ID, err)
		recordWatchDelivery(ctx, err)
		// Keep the watch active so a rolled-back completion can be retried
		// after its lease expires, including a finished target's last episode.
		return
	}
	recordWatchDelivery(ctx, nil)
	if eventKind == trigger.KindRunFinished && observedID == w.TargetRunID {
		_ = c.stopWatch(ctx, w, runwatch.WatchResolved, "target_"+eventKind, time.Now().UTC())
	}
}

func assistantWatchRetryDelay(attempts int, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = assistantWatchRetryBusy
	}
	if max < base {
		max = base
	}
	delay := base
	for i := 1; i < attempts && delay < max; i++ {
		if delay > max/2 {
			return max
		}
		delay *= 2
	}
	if delay > max {
		return max
	}
	return delay
}

// pausedGateStillActive prevents a delayed supervisor wake-up from reporting
// a gate that an operator has already answered. A later gate has its own
// interaction-backed episode and will be delivered independently.
func (c *assistantWatchCoordinator) pausedGateStillActive(ctx context.Context, ep runwatch.Episode) (bool, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if ep.PausedRunID == "" {
		return false, nil
	}
	gate, err := c.runs.LoadRunCtx(ctx, ep.PausedRunID)
	if assistantWatchCanceled(ctx, err) {
		if err == nil {
			err = ctx.Err()
		}
		return false, err
	}
	if err != nil || gate == nil || gate.Status != store.RunStatusPausedWaitingHuman || gate.Checkpoint == nil {
		return false, err
	}
	return (ep.PausedNodeID == "" || gate.Checkpoint.NodeID == ep.PausedNodeID) &&
		(ep.PausedInteractionID == "" || gate.Checkpoint.InteractionID == ep.PausedInteractionID), nil
}

func assistantBudgetNearCap(r *store.Run) bool {
	if r == nil || r.Budget == nil || r.Checkpoint == nil {
		return false
	}
	cp, b := r.Checkpoint, r.Budget
	if b.MaxTokens > 0 && float64(cp.BudgetTokensUsed)/float64(b.MaxTokens) >= .9 {
		return true
	}
	if b.MaxCostUSD > 0 && cp.BudgetCostUSD/b.MaxCostUSD >= .9 {
		return true
	}
	if b.MaxIterations > 0 && float64(cp.BudgetIterationsUsed)/float64(b.MaxIterations) >= .9 {
		return true
	}
	return false
}

func (s *Server) safeAssistantWatchPause(ctx context.Context, run *store.Run) (string, string, error) {
	if run == nil || run.Checkpoint == nil || run.Checkpoint.BackendPendingToolUseID != "" {
		return "", "", errors.New("not at chat boundary")
	}
	chat, err := s.loadAssistantChatSurface(ctx, run)
	if err != nil {
		return "", "", fmt.Errorf("resolve assistant manifest: %w", err)
	}
	if chat == nil {
		return "", "", errors.New("assistant chat manifest is missing")
	}
	n, ok := chat.Nodes[run.Checkpoint.NodeID]
	if !ok || n.Kind != bundle.ChatNodeHuman || n.HostEventField == "" {
		return "", "", errors.New("pause is not host-event-capable chat node")
	}
	if !isSafeAssistantChatPause(run, run.Checkpoint.NodeID) {
		return "", "", errors.New("not at safe chat boundary")
	}
	return run.Checkpoint.NodeID, n.HostEventField, nil
}

func isSafeAssistantChatPause(run *store.Run, chatNodeID string) bool {
	return run != nil && run.Status == store.RunStatusPausedWaitingHuman &&
		run.Checkpoint != nil && run.Checkpoint.NodeID == chatNodeID &&
		run.Checkpoint.BackendPendingToolUseID == ""
}

func assistantWatchStopsForStatus(status store.RunStatus) bool {
	switch status {
	case store.RunStatusFinished, store.RunStatusFailed, store.RunStatusCancelled:
		return true
	default:
		return false
	}
}

type createAssistantWatchRequest struct {
	AssistantRunID string `json:"assistant_run_id"`
	// AssistantRunBirth is the birth the caller expects of AssistantRunID
	// (checkCarriedBirth): optional, compared right after its load.
	AssistantRunBirth string        `json:"assistant_run_birth,omitempty"`
	Mode              runwatch.Mode `json:"mode"`
	MaxEpisodes       int           `json:"max_episodes,omitempty"`
	// Pointer distinguishes an omitted pacing preference from an explicit 0.
	// That matters when a child request widens an existing ancestor watch.
	CooldownSeconds *int     `json:"cooldown_seconds,omitempty"`
	Kinds           []string `json:"kinds,omitempty"`
}

type assistantWatchResponse struct {
	runwatch.Watch
	CoveredRunID string `json:"covered_run_id,omitempty"`
}

func (c *assistantWatchCoordinator) findCoveringAncestorWatch(ctx context.Context, target *store.Run, owner, assistantID string) (runwatch.Watch, bool) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if target == nil || c.store == nil {
		return runwatch.Watch{}, false
	}
	seen := map[string]bool{target.ID: true}
	parentID := target.ParentRunID
	for parentID != "" && !seen[parentID] {
		seen[parentID] = true
		parent, err := c.runs.LoadRunCtx(ctx, parentID)
		if err != nil {
			return runwatch.Watch{}, false
		}
		watches, err := c.store.ListActiveByTarget(ctx, target.TenantID, parent.ID)
		if err != nil {
			return runwatch.Watch{}, false
		}
		for _, candidate := range watches {
			if candidate.OwnerID == owner && candidate.AssistantRunID == assistantID {
				return candidate, true
			}
		}
		parentID = parent.ParentRunID
	}
	return runwatch.Watch{}, false
}

func mergeAssistantWatchPolicy(existing runwatch.Watch, requested createAssistantWatchRequest, requestedCooldown int) runwatch.Watch {
	merged := existing
	wanted := make(map[string]bool, len(existing.Kinds)+len(requested.Kinds))
	for _, kind := range existing.Kinds {
		wanted[kind] = true
	}
	for _, kind := range requested.Kinds {
		wanted[kind] = true
	}
	// The request cap remains four, but a root can legitimately carry all five
	// after absorbing a broader child policy.
	canonical := []string{
		trigger.KindRunPaused,
		trigger.KindRunFailed,
		trigger.KindRunStalled,
		trigger.KindRunFinished,
		trigger.KindRunCancelled,
	}
	merged.Kinds = make([]string, 0, len(canonical))
	for _, kind := range canonical {
		if wanted[kind] {
			merged.Kinds = append(merged.Kinds, kind)
		}
	}
	if requested.Mode == runwatch.ModePropose {
		merged.Mode = runwatch.ModePropose
	}
	if requested.CooldownSeconds != nil && requestedCooldown < merged.CooldownSeconds {
		merged.CooldownSeconds = requestedCooldown
	}
	merged.MaxEpisodes = 0
	merged.UpdatedAt = time.Now().UTC()
	return merged
}

func (s *Server) handleCreateAssistantWatch(w http.ResponseWriter, r *http.Request) {
	c := s.captureAssistantWatch()
	r = r.WithContext(c.withBotPaths(r.Context()))
	// A watch arms a durable link that later force-resumes the assistant run
	// and spends LLM budget, or transfers an existing watch away from
	// another assistant. That is a state change, so it takes the same gate
	// as its sibling handleCreateAssistantMission — decodeJSONCapped does
	// not check Content-Type, so without it a page on any origin could
	// arm one with a preflight-free POST at the loopback studio.
	if !s.requireSafeOrigin(w, r) || s.rejectCrossStoreWrite(w, r) {
		return
	}
	if c.store == nil {
		s.httpErrorFor(w, r, http.StatusNotImplemented, "assistant run watch is unavailable")
		return
	}
	var req createAssistantWatchRequest
	if !decodeJSONCapped(s, w, r, &req, 8<<10) {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	req.AssistantRunID = strings.TrimSpace(req.AssistantRunID)
	if targetID == "" || req.AssistantRunID == "" || targetID == req.AssistantRunID {
		s.httpErrorFor(w, r, http.StatusBadRequest, "target and assistant run ids are required and must differ")
		return
	}
	if req.Mode == "" {
		req.Mode = runwatch.ModeDiagnose
	}
	if req.Mode != runwatch.ModeDiagnose && req.Mode != runwatch.ModePropose {
		s.httpErrorFor(w, r, http.StatusBadRequest, "mode must be diagnose or propose; auto_safe is not available until server-side action authority is configured")
		return
	}
	if len(req.Kinds) == 0 {
		req.Kinds = []string{trigger.KindRunFailed}
	}
	if len(req.Kinds) > 4 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid watch event kinds")
		return
	}
	seenKinds := map[string]bool{}
	for _, kind := range req.Kinds {
		if kind != trigger.KindRunFailed && kind != trigger.KindRunFinished && kind != trigger.KindRunCancelled && kind != trigger.KindRunStalled && kind != trigger.KindRunPaused || seenKinds[kind] {
			s.httpErrorFor(w, r, http.StatusBadRequest, "invalid watch event kinds")
			return
		}
		seenKinds[kind] = true
	}
	// max_episodes is accepted only for compatibility with older Studio and
	// Copi payloads. The lifetime is now server-owned: 0 means unlimited and
	// every legacy positive value is normalized to it.
	if req.MaxEpisodes < 0 || req.MaxEpisodes > 20 || req.CooldownSeconds != nil && (*req.CooldownSeconds < 0 || *req.CooldownSeconds > 86400) {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid watch limits")
		return
	}
	req.MaxEpisodes = 0
	requestedCooldown := 0
	if req.CooldownSeconds != nil {
		requestedCooldown = *req.CooldownSeconds
	}
	// A failure answers run_origin_lost only when the TARGET — the run the
	// gate admitted — is gone or replaced; the assistant run's absence is
	// its own 404 (writeActionFailure reads the target again). Under an
	// admitted expectation the watch is armed on the target the gate
	// admitted, or not at all: the target is verified right after its load.
	origin := s.admittedAction(r, targetID)
	target, err := c.runs.LoadRunCtx(r.Context(), targetID)
	if err == nil {
		err = origin.expect().Verify(target)
	}
	if err != nil {
		if s.writeActionFailure(w, r, origin, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "target run not found")
		return
	}
	assistant, err := c.runs.LoadRunCtx(r.Context(), req.AssistantRunID)
	if err != nil {
		if s.writeActionFailure(w, r, origin, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "assistant run not found")
		return
	}
	if err := checkCarriedBirth("assistant_run_birth", req.AssistantRunBirth, assistant); err != nil {
		s.writeCarriedBirthFailure(w, r, err)
		return
	}
	if assistantWatchStopsForStatus(assistant.Status) {
		s.httpErrorFor(w, r, http.StatusConflict, "assistant run is %s", assistant.Status)
		return
	}
	ident, _ := auth.FromContext(r.Context())
	if ident.IsSynthetic() {
		s.httpErrorFor(w, r, http.StatusForbidden, "assistant watches require an authenticated operator")
		return
	}
	owner := ident.UserID
	if s.cfg.Mode == "cloud" && owner == "" {
		s.httpErrorFor(w, r, http.StatusForbidden, "assistant watches require an authenticated operator")
		return
	}
	// Local unauthenticated operation retains the run's owner. DisableAuth
	// supplies a dev identity, but legacy local runs may have no owner at all.
	if owner == "" {
		owner = assistant.OwnerID
	} else if s.cfg.Mode != "cloud" && s.cfg.DisableAuth && assistant.OwnerID == "" {
		owner = ""
	} else if assistant.OwnerID != owner {
		s.httpErrorFor(w, r, http.StatusForbidden, "assistant run belongs to another operator")
		return
	}
	if assistant.TenantID != target.TenantID {
		s.httpErrorFor(w, r, http.StatusForbidden, "assistant and target runs must belong to the same tenant")
		return
	}
	if _, _, err := s.resolveAssistantChatCapability(r.Context(), assistant); err != nil {
		s.httpErrorFor(w, r, http.StatusConflict, "assistant is not host-event capable: %v", err)
		return
	}
	if covering, ok := c.findCoveringAncestorWatch(r.Context(), target, owner, assistant.ID); ok {
		merged := mergeAssistantWatchPolicy(covering, req, requestedCooldown)
		updated, found, updateErr := c.store.ReconfigureActiveWatch(r.Context(), merged)
		if updateErr != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "merge covering watch: %v", updateErr)
			return
		}
		if !found {
			// The ancestor may have ended between lookup and CAS. Re-read once;
			// never manufacture a nested watch from a stale coverage decision.
			if retry, retryOK := c.findCoveringAncestorWatch(r.Context(), target, owner, assistant.ID); retryOK {
				merged = mergeAssistantWatchPolicy(retry, req, requestedCooldown)
				updated, found, updateErr = c.store.ReconfigureActiveWatch(r.Context(), merged)
			}
			if updateErr != nil || !found {
				s.httpErrorFor(w, r, http.StatusConflict, "covering ancestor watch changed; retry the request")
				return
			}
		}
		c.nudge()
		s.writeJSONFor(w, r, assistantWatchResponse{Watch: updated, CoveredRunID: target.ID})
		return
	}
	now := time.Now().UTC()
	lastObservedSeq := runview.NoEventsSeq
	// A request the gate admitted on its expected birth only reads the
	// target: no merge reconciliation write (SnapshotWithoutReconcileCtx).
	snapshot := c.runs.SnapshotCtx
	if _, admitted := admittedOrigin(r.Context(), target.ID); admitted {
		snapshot = c.runs.SnapshotWithoutReconcileCtx
	}
	if snap, snapErr := snapshot(r.Context(), target.ID); snapErr != nil {
		if s.writeActionFailure(w, r, origin, snapErr) {
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "read target event cursor: %v", snapErr)
		return
	} else if snap != nil {
		lastObservedSeq = snap.LastSeq
	}
	watch := runwatch.Watch{
		ID: uuid.NewString(), TenantID: target.TenantID, OwnerID: owner, TargetRunID: target.ID, AssistantRunID: assistant.ID,
		Mode: req.Mode, Kinds: req.Kinds, State: runwatch.WatchActive,
		MaxEpisodes: req.MaxEpisodes, CooldownSeconds: requestedCooldown, LastObservedEventSeq: lastObservedSeq,
		TreeTrackingStartedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := c.createWatch(r.Context(), watch); err != nil {
		if errors.Is(err, runwatch.ErrAlreadyExists) {
			// POST is retried by the Studio and may also be proposed again after
			// the target resumes. A failure episode does not consume the watch:
			// the same link deliberately remains active until the target finishes
			// or the operator stops it. Returning 409 for the exact same intent turns that
			// healthy state into a false action failure for the operator.
			existing, listErr := c.store.ListActiveByTarget(
				r.Context(), watch.TenantID, watch.TargetRunID,
			)
			if listErr != nil {
				s.httpErrorFor(w, r, http.StatusInternalServerError, "lookup existing watch: %v", listErr)
				return
			}
			for handoffAttempt := 0; handoffAttempt < 2; handoffAttempt++ {
				var incumbent *runwatch.Watch
				for i := range existing {
					candidate := existing[i]
					if sameAssistantWatchIntent(candidate, watch) {
						c.nudge()
						s.writeJSONFor(w, r, assistantWatchResponse{Watch: candidate})
						return
					}
					// A same-assistant reconfiguration preserves the existing row
					// without changing who is supervising it.
					if candidate.TenantID == watch.TenantID &&
						candidate.OwnerID == watch.OwnerID &&
						candidate.TargetRunID == watch.TargetRunID &&
						candidate.AssistantRunID == watch.AssistantRunID {
						updated, found, updateErr := c.store.ReconfigureActiveWatch(r.Context(), watch)
						if updateErr != nil {
							s.httpErrorFor(w, r, http.StatusInternalServerError, "reconfigure watch: %v", updateErr)
							return
						}
						if found {
							s.writeJSONFor(w, r, assistantWatchResponse{Watch: updated})
							c.nudge()
							return
						}
						continue
					}
					if candidate.TenantID == watch.TenantID &&
						candidate.OwnerID == watch.OwnerID &&
						candidate.TargetRunID == watch.TargetRunID {
						incumbent = &candidate
					}
				}
				if incumbent == nil {
					break
				}
				incumbentRun, loadErr := c.runs.LoadRunCtx(r.Context(), incumbent.AssistantRunID)
				if loadErr != nil {
					// Never take over a watch when the incumbent cannot be
					// established; the operator sees an honest conflict instead.
					break
				}
				if incumbentRun.Status == store.RunStatusQueued || incumbentRun.Status == store.RunStatusRunning {
					// A queued/running assistant may be in the middle of a real
					// recovery. Its watch cannot be displaced by another chat.
					break
				}
				updated, found, transferErr := c.transferWatch(r.Context(), *incumbent, watch)
				if transferErr != nil {
					s.httpErrorFor(w, r, http.StatusInternalServerError, "transfer watch: %v", transferErr)
					return
				}
				if found {
					s.writeJSONFor(w, r, assistantWatchResponse{Watch: updated})
					c.nudge()
					return
				}
				// The outgoing assistant changed after inspection. Re-read once
				// rather than overwriting a new owner with stale evidence.
				existing, listErr = c.store.ListActiveByTarget(r.Context(), watch.TenantID, watch.TargetRunID)
				if listErr != nil {
					s.httpErrorFor(w, r, http.StatusInternalServerError, "lookup changed watch: %v", listErr)
					return
				}
			}
			s.httpErrorFor(w, r, http.StatusConflict, "this run already has an active assistant watch")
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "create watch: %v", err)
		return
	}
	s.writeJSONFor(w, r, assistantWatchResponse{Watch: watch})
	c.nudge()
}

// sameAssistantWatchIntent identifies a safe idempotent create retry. Runtime
// delivery fields (episode count and timestamps) and the deprecated episode
// cap are deliberately ignored; changing the assistant or policy remains a
// real ownership conflict.
func sameAssistantWatchIntent(existing, requested runwatch.Watch) bool {
	if existing.TenantID != requested.TenantID ||
		existing.OwnerID != requested.OwnerID ||
		existing.TargetRunID != requested.TargetRunID ||
		existing.AssistantRunID != requested.AssistantRunID ||
		existing.Mode != requested.Mode ||
		existing.CooldownSeconds != requested.CooldownSeconds ||
		len(existing.Kinds) != len(requested.Kinds) {
		return false
	}
	wantedKinds := make(map[string]struct{}, len(requested.Kinds))
	for _, kind := range requested.Kinds {
		wantedKinds[kind] = struct{}{}
	}
	for _, kind := range existing.Kinds {
		if _, ok := wantedKinds[kind]; !ok {
			return false
		}
	}
	return true
}

func (s *Server) handleListAssistantWatches(w http.ResponseWriter, r *http.Request) {
	c := s.captureAssistantWatch()
	r = r.WithContext(c.withBotPaths(r.Context()))
	if c.store == nil {
		s.writeJSONFor(w, r, []runwatch.Watch{})
		return
	}
	run, err := c.runs.LoadRunCtx(r.Context(), r.PathValue("id"))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found")
		return
	}
	watches, err := c.listCoveringAssistantWatches(r.Context(), run)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "list watches: %v", err)
		return
	}
	s.writeJSONFor(w, r, watches)
}

func (c *assistantWatchCoordinator) listCoveringAssistantWatches(ctx context.Context, run *store.Run) ([]assistantWatchResponse, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if run == nil {
		return []assistantWatchResponse{}, nil
	}
	seen := map[string]bool{}
	seenRuns := map[string]bool{}
	current := run
	out := make([]assistantWatchResponse, 0)
	for current != nil && current.ID != "" && !seenRuns[current.ID] {
		seenRuns[current.ID] = true
		watches, err := c.store.ListActiveByTarget(ctx, run.TenantID, current.ID)
		if err != nil {
			return nil, err
		}
		for _, watch := range watches {
			if seen[watch.ID] {
				continue
			}
			seen[watch.ID] = true
			response := assistantWatchResponse{Watch: watch}
			if watch.TargetRunID != run.ID {
				response.CoveredRunID = run.ID
			}
			out = append(out, response)
		}
		if current.ParentRunID == "" {
			break
		}
		parent, err := c.runs.LoadRunCtx(ctx, current.ParentRunID)
		if err != nil {
			break
		}
		current = parent
	}
	return out, nil
}

func (s *Server) handleStopAssistantWatch(w http.ResponseWriter, r *http.Request) {
	c := s.captureAssistantWatch()
	r = r.WithContext(c.withBotPaths(r.Context()))
	// Disarming one is a state change too — the mirror of the create gate
	// above, and of handleStopAssistantMission.
	if !s.requireSafeOrigin(w, r) || s.rejectCrossStoreWrite(w, r) {
		return
	}
	if c.store == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "watch not found")
		return
	}
	watch, err := c.store.GetWatch(r.Context(), r.PathValue("watchID"))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "watch not found")
		return
	}
	// On the run-addressed spelling, the watch must belong to the run in
	// the path — a mismatched pair is a missing watch, not a forbidden
	// one (no existence oracle).
	if runID := r.PathValue("id"); runID != "" && watch.TargetRunID != runID {
		s.httpErrorFor(w, r, http.StatusNotFound, "watch not found")
		return
	}
	if _, err := c.runs.LoadRunCtx(r.Context(), watch.TargetRunID); err != nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "watch not found")
		return
	}
	if err := c.stopWatch(r.Context(), watch, runwatch.WatchStopped, "operator", time.Now().UTC()); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "stop watch: %v", err)
		return
	}
	s.writeJSONFor(w, r, map[string]any{"id": watch.ID, "state": runwatch.WatchStopped})
}

// resolveAssistantChatCapability answers "could this run EVER be woken by a
// host event?" — a property of the bot, not of where the run happens to be
// standing. It deliberately does NOT go through the checkpoint the way
// safeAssistantWatchPause does: arming happens when a watched target ends,
// which is very often while the assistant is mid-turn. Reading the checkpoint
// there would resolve the agent node, fail the lookup, and silently skip
// arming a perfectly capable assistant — a race whose only symptom is Copi
// never speaking.
//
// safeAssistantWatchPause keeps its own, stricter check: capability is not
// permission to deliver.
func (s *Server) resolveAssistantChatCapability(ctx context.Context, run *store.Run) (string, string, error) {
	chat, err := s.loadAssistantChatSurface(ctx, run)
	if err != nil {
		return "", "", fmt.Errorf("resolve assistant manifest: %w", err)
	}
	if chat == nil {
		return "", "", errors.New("assistant chat manifest is missing")
	}
	// Sorted so a bot declaring two host-event gates arms deterministically
	// instead of picking whatever the map iteration handed us this time.
	ids := make([]string, 0, len(chat.Nodes))
	for id := range chat.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		n := chat.Nodes[id]
		if n.Kind == bundle.ChatNodeHuman && n.HostEventField != "" {
			return id, n.HostEventField, nil
		}
	}
	return "", "", errors.New("bot declares no host-event-capable chat node")
}

// armWatchesForTarget links every assistant run watching a card to the run
// that card just produced, at the moment that run reaches a terminal state.
//
// The link is written on ARRIVAL rather than at dispatch on purpose: the
// dispatcher stamps the card's last_run before the run record exists
// (pkg/dispatcher/loop.go — the id is minted, the store write happens
// off-actor afterwards), so arming there would race the sweep's
// target_missing cleanup and need a grace period whose mis-tuning is silent.
// Here the target has just emitted its own outcome, so it certainly exists.
//
// Idempotent: CreateWatch rejects a duplicate active link, and the episode id
// is derived from (watch, outcome event), so the fast path and the
// reconciliation sweep cannot double-deliver.
func (c *assistantWatchCoordinator) armWatchesForTarget(ctx context.Context, target *store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if target == nil || target.Source == nil || target.Source.IssueID == "" {
		return
	}
	watchers, err := c.listIssueWatchers(ctx)
	if err != nil {
		c.server.logWarn("assistant run watch: arm for issue %s: list runs: %v", target.Source.IssueID, err)
		return
	}
	c.armWatchesForTargetFrom(ctx, target, watchers)
}

// listIssueWatchers loads the runs that carry at least one watched card and
// can still be delivered to. It is the ONLY store pass either arming path
// needs: a sweep builds it once and hands it to every target, instead of
// re-listing and re-loading every run in the store per target — and the pass
// asks the store for the watchers (ListDeliverableWatchers, indexed), never
// for every run: ten replicas re-reading ten thousand run documents every
// twenty seconds to find no watcher at all is what the whole-store walk
// cost in production (#2636).
func (c *assistantWatchCoordinator) listIssueWatchers(ctx context.Context) ([]*store.Run, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	rs := c.runs.RunStore()
	// Only a global sweep needs privileged discovery. An event already has
	// its tenant and enumerates that tenant through the normal store API.
	discovery := ctx
	_, scoped := store.TenantFromContext(ctx)
	if c.server.cfg.Mode == "cloud" && !scoped {
		discovery = store.WithoutTenantFilter(ctx)
	}
	ids, err := rs.ListDeliverableWatchers(discovery)
	if err != nil {
		return nil, err
	}
	// A watcher is read for its identity, its cards, its status and its bot
	// — never for its recorded workflow source, the heaviest field on the
	// document — so a store that can project hands the record back without
	// it (store.ListingProjection). Both reads below are listed-record reads
	// (store.ObserveListedRun) with it: the privileged discovery and the
	// tenant-scoped revalidation. A fleet of many live watchers then costs
	// their headers per pass, not their sources.
	load := func(readCtx context.Context, runID string) (*store.Run, error) {
		listed, err := store.ObserveListedRun(readCtx, rs, runID, store.ListingProjection())
		return listed.Run, err
	}
	watchers := make([]*store.Run, 0, 8)
	for _, runID := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidate, err := load(discovery, runID)
		if err != nil || candidate == nil || len(candidate.WatchedIssueIDs) == 0 {
			continue
		}
		if c.server.cfg.Mode == "cloud" && candidate.TenantID == "" {
			c.server.logWarn("assistant run watch: skip candidate %s without cloud tenant", runID)
			continue
		}
		rctx := store.WithIdentity(ctx, candidate.TenantID, candidate.OwnerID)
		watcher := candidate
		if discovery != ctx {
			// Privilege never escapes discovery: revalidate the candidate using
			// its tenant before capability checks or any execution/write.
			watcher, err = load(rctx, runID)
			if err != nil || watcher == nil || watcher.TenantID != candidate.TenantID {
				continue
			}
		}
		if !watchDeliverable(watcher.Status) || len(watcher.WatchedIssueIDs) == 0 {
			continue
		}
		if _, _, err := c.server.resolveAssistantChatCapability(rctx, watcher); err != nil {
			continue
		}
		watchers = append(watchers, watcher)
	}
	return watchers, nil
}

// armWatchesForTargetFrom is armWatchesForTarget over an already-loaded
// candidate set. Splitting it is what takes the reconciliation sweep from
// quadratic back to the single store pass its own comment claims.
func (c *assistantWatchCoordinator) armWatchesForTargetFrom(ctx context.Context, target *store.Run, watchers []*store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	if target == nil || target.Source == nil || target.Source.IssueID == "" {
		return
	}
	if c.server.cfg.Mode == "cloud" && target.TenantID == "" {
		return
	}
	issueID := target.Source.IssueID
	now := time.Now().UTC()
	for _, watcher := range watchers {
		if watcher == nil || watcher.ID == target.ID || watcher.TenantID != target.TenantID {
			continue
		}
		if !slices.Contains(watcher.WatchedIssueIDs, issueID) {
			continue
		}
		// Replaying a card's history would ambush an operator who armed a
		// watch this morning with every failure since last week. Without an
		// arming timestamp on WatchedIssueIDs, the assistant run's own start
		// is the honest lower bound available today.
		if target.CreatedAt.Before(watcher.CreatedAt) {
			continue
		}
		rctx := store.WithIdentity(ctx, target.TenantID, watcher.OwnerID)
		if covering, ok := c.findCoveringAncestorWatch(rctx, target, watcher.OwnerID, watcher.ID); ok {
			merged := mergeAssistantWatchPolicy(covering, createAssistantWatchRequest{
				AssistantRunID: watcher.ID,
				Mode:           runwatch.ModeDiagnose,
				Kinds:          autoWatchKinds(),
			}, 0)
			if _, found, mergeErr := c.currentStore().ReconfigureActiveWatch(rctx, merged); mergeErr != nil {
				c.server.logWarn("assistant run watch: merge auto coverage %s -> %s: %v", watcher.ID, covering.TargetRunID, mergeErr)
			} else if found {
				continue
			}
		}
		lastObservedSeq := runview.NoEventsSeq
		if snap, snapErr := c.runs.SnapshotCtx(store.WithIdentity(ctx, target.TenantID, watcher.OwnerID), target.ID); snapErr == nil && snap != nil {
			lastObservedSeq = snap.LastSeq
		}
		watch := runwatch.Watch{
			ID: uuid.NewString(), TenantID: target.TenantID, OwnerID: watcher.OwnerID,
			TargetRunID: target.ID, AssistantRunID: watcher.ID,
			Mode: runwatch.ModeDiagnose, Kinds: autoWatchKinds(), State: runwatch.WatchActive,
			CooldownSeconds: assistantAutoWatchCooldown, LastObservedEventSeq: lastObservedSeq,
			TreeTrackingStartedAt: &now, CreatedAt: now, UpdatedAt: now,
		}
		if err := c.createWatch(rctx, watch); err != nil {
			if !errors.Is(err, runwatch.ErrAlreadyExists) {
				c.server.logWarn("assistant run watch: arm %s -> %s: %v", watcher.ID, target.ID, err)
			}
			continue
		}
	}
}

// autoWatchKinds is deliberately narrower than what an operator may request
// by hand. run.finished ("the delegated task reports back") is the loop we
// eventually want, but it makes the assistant speak on every successful
// delegation — a change in character to open after a measured dogfood, not
// on the first pass.
func autoWatchKinds() []string {
	return []string{trigger.KindRunFailed, trigger.KindRunCancelled}
}

// reconcileArmedWatches is the net under the event bus, which is lossy. The
// fast path arms from a run-outcome event; if that event is dropped, nothing
// else would ever notice, because the sweep can only re-observe watches that
// already exist. So the sweep also walks the other way round: from each live
// assistant veille to the terminal runs its watched cards produced.
//
// Finding the veilles costs ONE store pass (listIssueWatchers); from there
// ListRunsBySourceIssue is indexed, so the rest is bounded by the number of
// active veilles rather than by the size of the store. That is what the
// comment used to claim while the code did the opposite: the outer loop
// listed and loaded every run, and each terminal target it found triggered
// ANOTHER full list-and-load inside armWatchesForTarget — quadratic in the
// store, every 20s, plus once per run-outcome event. A long-lived store
// degraded the server continuously.
func (c *assistantWatchCoordinator) reconcileArmedWatches(ctx context.Context) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	rs := c.runs.RunStore()
	watchers, err := c.listIssueWatchers(ctx)
	if err != nil {
		return
	}
	// A target reached through two watchers, or through two cards of the
	// same watcher, is the common shape — arming and observing it twice in
	// one sweep is pure repeat work (both are idempotent, so it was only
	// ever cost).
	seen := make(map[[2]string]struct{}, len(watchers))
	for _, watcher := range watchers {
		rctx := store.WithIdentity(ctx, watcher.TenantID, watcher.OwnerID)
		for _, issueID := range watcher.WatchedIssueIDs {
			targets, err := rs.ListRunsBySourceIssue(rctx, issueID)
			if err != nil {
				continue
			}
			for _, targetID := range targets {
				if ctx.Err() != nil {
					return
				}
				if targetID == watcher.ID {
					continue
				}
				if _, done := seen[[2]string{watcher.TenantID, targetID}]; done {
					continue
				}
				seen[[2]string{watcher.TenantID, targetID}] = struct{}{}
				target, err := rs.LoadRun(rctx, targetID)
				if err != nil || target == nil || target.TenantID != watcher.TenantID || !target.Status.IsTerminal() {
					continue
				}
				c.armWatchesForTargetFrom(rctx, target, watchers)
				c.observeTerminalState(rctx, target)
			}
		}
	}
}

// observeTerminalState re-derives the outcome event a terminal run WOULD have
// published and feeds it to the ordinary observe path. Shared by the sweep's
// two entry points so a re-derived event id is computed in exactly one place
// (episode dedup keys on it).
func (c *assistantWatchCoordinator) observeTerminalState(ctx context.Context, target *store.Run) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	switch target.Status {
	case store.RunStatusFailed, store.RunStatusFailedResumable:
		eventID := trigger.RunOutcomeEventID(target.ID, string(target.Status), "", target.UpdatedAt)
		_ = c.observeFailure(ctx, target.TenantID, target.ID, eventID)
	case store.RunStatusFinished, store.RunStatusCancelled:
		kind := trigger.KindRunFinished
		if target.Status == store.RunStatusCancelled {
			kind = trigger.KindRunCancelled
		}
		eventID := trigger.RunOutcomeEventID(target.ID, string(target.Status), "", target.UpdatedAt)
		_ = c.observeTerminal(ctx, target.TenantID, target.ID, eventID, kind)
	}
}

// observeTerminalStateForWatch is the durable tree reconciliation path. The
// per-watch tracking stamp baselines descendants that existed before a legacy
// watch learned tree semantics, while children created afterwards remain
// observable even when they start and finish between two sweeps.
func (c *assistantWatchCoordinator) observeTerminalStateForWatch(ctx context.Context, w runwatch.Watch, observed *store.Run, direct bool) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if observed == nil || !observed.Status.IsTerminal() {
		return
	}
	if observed.ID != w.TargetRunID && !direct {
		floor := w.CreatedAt
		if w.TreeTrackingStartedAt != nil && w.TreeTrackingStartedAt.After(floor) {
			floor = *w.TreeTrackingStartedAt
		}
		if observed.UpdatedAt.Before(floor) {
			return
		}
	}
	switch observed.Status {
	case store.RunStatusFailed, store.RunStatusFailedResumable:
		eventID := trigger.RunOutcomeEventID(observed.ID, string(observed.Status), "", observed.UpdatedAt)
		_ = c.observeFailureForWatch(ctx, w, observed, eventID)
	case store.RunStatusFinished, store.RunStatusCancelled:
		kind := trigger.KindRunFinished
		if observed.Status == store.RunStatusCancelled {
			kind = trigger.KindRunCancelled
		}
		eventID := trigger.RunOutcomeEventID(observed.ID, string(observed.Status), "", observed.UpdatedAt)
		_ = c.observeTerminalForWatch(ctx, w, observed, eventID, kind)
	}
}

// createWatch, transferWatch and stopWatch are the ONLY writers of a
// runwatch link, so the observational event the dock renders cannot drift
// from the state it describes. The target disappearing, the assistant ending,
// target Done, an explicit standby handoff and the operator's button all pass
// through these functions.
func (c *assistantWatchCoordinator) createWatch(ctx context.Context, w runwatch.Watch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if err := c.currentStore().CreateWatch(ctx, w); err != nil {
		return err
	}
	c.publishVeille(ctx, store.EventAssistantVeilleArmed, w, "")
	return nil
}

func (c *assistantWatchCoordinator) stopWatch(ctx context.Context, w runwatch.Watch, state runwatch.WatchState, reason string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if err := c.currentStore().StopWatch(ctx, w.ID, w.TenantID, state, reason, now); err != nil {
		return err
	}
	c.publishVeille(ctx, store.EventAssistantVeilleStopped, w, reason)
	return nil
}

// transferWatch preserves the durable delivery ledger while moving future
// supervision to an explicitly requested standby assistant. A claimed episode
// may still deliver once to the outgoing assistant; future delivery resolves
// Watch.AssistantRunID after this compare-and-swap.
func (c *assistantWatchCoordinator) transferWatch(ctx context.Context, existing, requested runwatch.Watch) (runwatch.Watch, bool, error) {
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	updated, found, err := c.currentStore().TransferActiveWatch(ctx, existing.AssistantRunID, requested)
	if err != nil || !found {
		return updated, found, err
	}
	c.publishVeille(ctx, store.EventAssistantVeilleStopped, existing, "watch_transferred")
	c.publishVeille(ctx, store.EventAssistantVeilleArmed, updated, "")
	return updated, true, nil
}

// publishVeille writes onto the ASSISTANT's log: the operator reads that
// transcript to understand why the assistant went quiet, and later why it
// spoke without being asked. The target run's own log is not the place.
func (c *assistantWatchCoordinator) publishVeille(ctx context.Context, typ store.EventType, w runwatch.Watch, reason string) {
	if err := ctx.Err(); err != nil {
		return
	}
	c = c.snapshot()
	ctx = c.withBotPaths(ctx)
	ctx = store.WithIdentity(ctx, w.TenantID, w.OwnerID)
	if c.worker == "" {
		return
	}
	rs := c.runs.RunStore()
	publish := c.runs.BrokerPublish()
	if typ == store.EventAssistantVeilleArmed {
		store.PublishVeilleArmed(ctx, rs, publish, w.AssistantRunID, store.VeilleChannelRun, w.TargetRunID)
		return
	}
	store.PublishVeilleStopped(ctx, rs, publish, w.AssistantRunID, store.VeilleChannelRun, w.TargetRunID, reason)
}

// runVeilleResponse is what the dock needs to render "standing by" and to
// offer ONE button that actually stops it. Both channels travel together
// because stopping only the run watches is not idempotent: the card veille
// would re-arm a fresh watch at that card's next dispatch, and the operator
// who pressed "stop" would be spoken to again anyway.
type runVeilleResponse struct {
	RunWatches      []runwatch.Watch `json:"run_watches"`
	WatchedIssueIDs []string         `json:"watched_issue_ids"`
}

// handleListRunVeille is the reconciliation read behind the dock's live
// events: the banner is pushed by assistant_veille_* on the WS, and this is
// what a freshly mounted dock (or one that missed an event) calls to catch up.
// Same fast-path + poll discipline the board already uses.
func (s *Server) handleListRunVeille(w http.ResponseWriter, r *http.Request) {
	c := s.captureAssistantWatch()
	r = r.WithContext(c.withBotPaths(r.Context()))
	run, err := c.runs.LoadRunCtx(r.Context(), r.PathValue("id"))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found")
		return
	}
	out := runVeilleResponse{RunWatches: []runwatch.Watch{}, WatchedIssueIDs: run.WatchedIssueIDs}
	if out.WatchedIssueIDs == nil {
		out.WatchedIssueIDs = []string{}
	}
	if c.store != nil {
		watches, err := c.store.ListActiveByAssistant(r.Context(), run.TenantID, run.ID)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "list watches: %v", err)
			return
		}
		if watches != nil {
			out.RunWatches = watches
		}
	}
	s.writeJSONFor(w, r, out)
}

// hasActiveVeille reports whether a run is parked BECAUSE it is standing by,
// rather than because it is waiting on the operator. usernotify reads it to
// stay truthful: "your run is waiting on you" is false for an assistant armed
// on a card or a run outcome, and a notification that cries wolf is worse
// than none.
func (s *Server) hasActiveVeille(ctx context.Context, runID string) bool {
	c := s.captureAssistantWatch()
	run, err := c.runs.LoadRunCtx(ctx, runID)
	if err != nil || run == nil {
		return false
	}
	if len(run.WatchedIssueIDs) > 0 {
		return true
	}
	if c.store == nil {
		return false
	}
	watches, err := c.store.ListActiveByAssistant(ctx, run.TenantID, run.ID)
	return err == nil && len(watches) > 0
}
