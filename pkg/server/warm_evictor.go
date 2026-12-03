package server

import (
	"context"
	"errors"
	"time"

	"github.com/SocialGouv/iterion/pkg/lease"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The warm evictor (ADR-183 point 4: capacity comes first). A runner serves
// one run at a time, so a run held warm at a human gate keeps a runner a
// launch could use. When a pool's runner queue holds a delivery nobody has
// taken — every runner of the pool busy — the evictor parks the pool's
// OLDEST warm hold: its runner banks the run's scratch, frees its sandbox and
// takes the waiting delivery. One hold per pool at a time: the next is parked
// only once the last one's park has landed and the queue still waits.
//
// ADR-176's logical capacity (team, org, key, gateway) is not this net's
// business: a pause holds none of those places (store.HoldsCredentialSlot),
// and a warm continuation re-asserts them at its claim.

// warmEvictInterval is the evictor's pass cadence: a waiting launch is not
// kept waiting by a warm hold for much longer than this plus a park.
const warmEvictInterval = 5 * time.Second

// warmEvictParkTimeout bounds the wait for a holder's park reply.
const warmEvictParkTimeout = 10 * time.Second

// warmEvictLandBound bounds how long an eviction counts as landing once its
// hold is gone: the run's lease may be held again by its NEXT delivery (an
// answer resumed it), which no wait would see end.
const warmEvictLandBound = 2 * time.Minute

// warmEviction is the hold a pool's last eviction parked.
type warmEviction struct {
	runID string
	since time.Time
	at    time.Time
}

// warmSender is the queue's warm subject (implemented by natsq.Conn).
type warmSender interface {
	WarmRun(ctx context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, timeout time.Duration) (queue.WarmReply, error)
}

// warmEvictorStarts is the evictor's start condition (server_lifecycle.go)
// and its lease registry entry: a queue that reaches warm holders and a store
// that lists them — the cloud shape.
func (s *Server) warmEvictorStarts() bool {
	if s.queue == nil || store.AsWarmHoldStore(s.cfg.Store) == nil {
		return false
	}
	_, sends := s.queue.(warmSender)
	return sends
}

func (s *Server) runElectedWarmEvictor(ctx context.Context) {
	health := s.newLeaseHealth()
	ev := s.newWarmEvictor()
	err := lease.Run(ctx, s.leases, lease.Spec{
		Name:   leaseWarmEvictor,
		Owner:  s.replicaID,
		TTL:    3 * warmEvictInterval,
		Retry:  warmEvictInterval,
		Info:   s.infof,
		Warn:   s.warnf,
		Health: health,
	}, func(ctx context.Context) {
		ticker := time.NewTicker(warmEvictInterval)
		defer ticker.Stop()
		for {
			health.Observe(ev.pass(ctx))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	if err != nil && ctx.Err() == nil {
		s.warnf("warm evictor: the lease campaign ended: %v", err)
	}
}

func (s *Server) newWarmEvictor() *warmEvictor {
	sender, _ := s.queue.(warmSender)
	return &warmEvictor{
		holds: store.AsWarmHoldStore(s.cfg.Store),
		pools: s.warmEvictPools,
		backlog: func(ctx context.Context, pool string) (uint64, error) {
			if pool == "" {
				r, ok := s.queue.(queueBacklogReader)
				if !ok {
					return 0, errors.New("the queue cannot report its backlog")
				}
				return r.QueueBacklog(ctx)
			}
			r, ok := s.queue.(poolBacklogReader)
			if !ok {
				return 0, errors.New("the queue cannot report a pool's backlog")
			}
			return r.PoolBacklog(ctx, pool)
		},
		send:    sender.WarmRun,
		now:     time.Now,
		locked:  s.queue.IsRunLocked,
		infof:   s.infof,
		warnf:   s.warnf,
		pending: map[string]warmEviction{},
	}
}

// warmEvictPools is the default pool and every enabled registered pool.
func (s *Server) warmEvictPools(ctx context.Context) ([]string, error) {
	pools := []string{""}
	if s.runnerPoolsStore == nil {
		return pools, nil
	}
	rec, err := s.runnerPoolsStore.Get(ctx)
	if err != nil {
		return pools, err
	}
	if rec != nil {
		for _, p := range rec.Pools {
			if p.State != platformcfg.RunnerPoolDisabled {
				pools = append(pools, p.Name)
			}
		}
	}
	return pools, nil
}

type warmEvictor struct {
	holds   store.WarmHoldStore
	pools   func(context.Context) ([]string, error)
	backlog func(ctx context.Context, pool string) (uint64, error)
	send    func(ctx context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, timeout time.Duration) (queue.WarmReply, error)
	now     func() time.Time
	// locked reports whether a runner holds the run's lease; nil when the
	// queue cannot say, and an eviction then lands with its hold's clear.
	locked func(ctx context.Context, runID string) (bool, error)
	infof  func(format string, args ...any)
	warnf  func(format string, args ...any)
	// pending is, per pool, the hold this net parked last: no second
	// eviction in the pool while it lands.
	pending map[string]warmEviction
}

// pass parks the oldest live hold of each pool whose queue has a backlog. Its
// verdict is the net's health: each pool's read of its holds is an item.
func (e *warmEvictor) pass(ctx context.Context) lease.PassVerdict {
	var verdict lease.Pass
	pools, err := e.pools(ctx)
	if err != nil {
		e.warnf("warm evictor: runner-pool registry unreadable (%v) — the default pool only", err)
	}
	for _, pool := range pools {
		holds, err := e.holds.ListWarmHolds(ctx, pool, e.now())
		if err != nil {
			verdict.Failed(err)
			continue
		}
		verdict.Succeeded()
		var prev *warmEviction
		if last, ok := e.pending[pool]; ok {
			prev = &last
			// One eviction at a time: the last one is landing while its
			// hold reads live, and while its runner still holds the run's
			// lease — its post-engine steps, then the fetch that takes the
			// waiting delivery — within warmEvictLandBound.
			// Bounded either way: a park its holder never heard leaves the
			// hold live until its until; past the bound the pool is judged
			// again, the same hold asked again or the next oldest parked.
			if (heldStill(holds, last) || e.stillLocked(ctx, last.runID)) && e.now().Before(last.at.Add(warmEvictLandBound)) {
				continue
			}
			delete(e.pending, pool)
		}
		if len(holds) == 0 {
			continue
		}
		waiting, err := e.backlog(ctx, pool)
		if err != nil {
			e.warnf("warm evictor: pool %q backlog unreadable (%v) — no eviction there this pass", pool, err)
			continue
		}
		if waiting == 0 {
			continue
		}
		// Oldest first. A hold no runner answers for (its runner died; it
		// expires at its until) or one its holder refused frees nothing:
		// the next oldest is parked in the same pass.
		for _, h := range holds {
			reply, err := e.send(ctx, h.RunID, queue.WarmCommand{Kind: queue.WarmPark, Reason: "evicted"},
				store.LeaseIdentity{TenantID: h.TenantID, Pool: pool}, warmEvictParkTimeout)
			if errors.Is(err, natsq.ErrWarmNoHolder) && prev != nil && prev.runID == h.RunID && prev.since.Equal(h.Hold.Since) && e.stillLocked(ctx, h.RunID) {
				// The hold parked last heard its park — its subject is
				// closed — and its runner is still banking: still landing.
				e.pending[pool] = warmEviction{runID: h.RunID, since: h.Hold.Since, at: e.now()}
				break
			}
			if errors.Is(err, natsq.ErrWarmNoHolder) || (err == nil && reply.Outcome == queue.WarmRefused) {
				continue
			}
			if err != nil {
				e.warnf("warm evictor: park run %s (pool %q): %v — counted as parking", h.RunID, pool, err)
			}
			e.pending[pool] = warmEviction{runID: h.RunID, since: h.Hold.Since, at: e.now()}
			e.infof("warm evictor: pool %q has %d waiting deliver(ies) — parked run %s, held warm since %s", pool, waiting, h.RunID, h.Hold.Since.Format(time.RFC3339))
			break
		}
	}
	return verdict.Verdict()
}

func (e *warmEvictor) stillLocked(ctx context.Context, runID string) bool {
	if e.locked == nil {
		return false
	}
	locked, err := e.locked(ctx, runID)
	return err == nil && locked
}

// heldStill reports whether the evicted hold itself — not a later hold of the
// same run — still reads live.
func heldStill(holds []store.WarmHoldRef, last warmEviction) bool {
	for _, h := range holds {
		if h.RunID == last.runID && h.Hold.Since.Equal(last.since) {
			return true
		}
	}
	return false
}
