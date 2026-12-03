package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/store"
)

// errIdentityWalkFault is the I/O error the filesystem store's incarnation
// walk joins into the identity sentinel when a Lstat of the run's data fails
// (pkg/store/run_data_root.go): no rebirth happened.
var errIdentityWalkFault = errors.New("lstat runs/run/data: input/output error")

// identityFault is what a load answers on that fault.
func identityFault() error {
	return errors.Join(store.ErrRunDataIdentityChanged, errIdentityWalkFault)
}

// identityFaultStore is a filesystem store whose loads of the run answer
// identityFault while the run stays the same birth throughout. bound faults
// the loads made under a run data binding (every read the delivery makes of
// its run past the pickup), unbound the loads made with none (the invocation
// preparation), and armOnUnbound faults every load from the first unbound
// one on.
type identityFaultStore struct {
	*store.FilesystemRunStore
	mu                           sync.Mutex
	bound, unbound, armOnUnbound bool
	faults                       int
}

func (s *identityFaultStore) fault(bound, unbound bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bound, s.unbound = bound, unbound
}

func (s *identityFaultStore) faulted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.faults
}

func (s *identityFaultStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, isBound := store.RunDataBindingFrom(ctx)
	s.mu.Lock()
	if !isBound && s.armOnUnbound {
		s.bound, s.unbound = true, true
	}
	faults := (isBound && s.bound) || (!isBound && s.unbound)
	if faults {
		s.faults++
	}
	s.mu.Unlock()
	if faults {
		return nil, identityFault()
	}
	return s.FilesystemRunStore.LoadRun(ctx, id)
}

// headerReadStore is a filesystem store that counts its header observations
// and, when failing, answers each with an I/O error.
type headerReadStore struct {
	*store.FilesystemRunStore
	failing bool
	reads   int
}

func (s *headerReadStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	s.reads++
	if s.failing {
		return store.RunDataHeader{}, errIdentityWalkFault
	}
	return s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

// TestConfirmRebirthActsOnPositiveEvidenceOnly: an identity refusal is a
// rebirth only when the run's header, read with no binding, names another
// birth than the one the delivery picked up, or the run is gone. The same
// birth, an unreadable header, or no picked birth to compare with leave it
// unconfirmed, its cause kept.
func TestConfirmRebirthActsOnPositiveEvidenceOnly(t *testing.T) {
	t.Parallel()
	const id = "run-evidence"
	type fixture struct {
		r     *Runner
		fs    *store.FilesystemRunStore
		hs    *headerReadStore
		msg   *queue.RunMessage
		ctx   context.Context
		birth string
	}
	setup := func(t *testing.T, protocol store.RunDataProtocol) fixture {
		fs := pickupRun(t, id, store.RunStatusRunning, protocol)
		hs := &headerReadStore{FilesystemRunStore: fs}
		r := &Runner{cfg: Config{Store: hs, Logger: iterlog.Nop()}}
		msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
		ctx, pre := pickedUp(t, r, msg)
		hs.reads = 0
		return fixture{r: r, fs: fs, hs: hs, msg: msg, ctx: ctx, birth: pre.picked.Header().BirthID}
	}
	unconfirmed := func(t *testing.T, got error, why string) {
		t.Helper()
		var verdict *rebirthUnconfirmed
		if !errors.As(got, &verdict) || incarnationChanged(got) || !identityRefused(got) || !errors.Is(got, errIdentityWalkFault) {
			t.Fatalf("verdict = %v, want an unconfirmed identity refusal keeping its cause", got)
		}
		if !strings.Contains(verdict.why, why) {
			t.Fatalf("unconfirmed because %q, want it to say %q", verdict.why, why)
		}
	}
	for _, protocol := range []store.RunDataProtocol{store.HistoricalRunData, store.IncarnationRunData} {
		t.Run(fmt.Sprintf("protocol%d", protocol), func(t *testing.T) {
			t.Run("the picked birth", func(t *testing.T) {
				f := setup(t, protocol)
				unconfirmed(t, f.r.confirmRebirth(f.ctx, f.msg, identityFault()), "the one this delivery picked up")
			})
			t.Run("a successor", func(t *testing.T) {
				f := setup(t, protocol)
				successor := bornAgain(t, f.fs, id)
				got := f.r.confirmRebirth(f.ctx, f.msg, identityFault())
				var born *runBornAgain
				if !errors.As(got, &born) || !incarnationChanged(got) || born.picked != f.birth || born.successor != successor || !errors.Is(got, errIdentityWalkFault) {
					t.Fatalf("verdict = %v, want a rebirth from %s to %s keeping its cause", got, f.birth, successor)
				}
			})
			t.Run("the run deleted", func(t *testing.T) {
				f := setup(t, protocol)
				if err := f.fs.DeleteRun(store.WithIdentity(context.Background(), "team-1", "u1"), id); err != nil {
					t.Fatal(err)
				}
				got := f.r.confirmRebirth(f.ctx, f.msg, identityFault())
				var born *runBornAgain
				if !errors.As(got, &born) || born.successor != "" || born.picked != f.birth {
					t.Fatalf("verdict = %v, want the picked birth %s gone", got, f.birth)
				}
			})
			t.Run("an unreadable header", func(t *testing.T) {
				f := setup(t, protocol)
				f.hs.failing = true
				unconfirmed(t, f.r.confirmRebirth(f.ctx, f.msg, identityFault()), "could not be read")
			})
			t.Run("no picked birth", func(t *testing.T) {
				f := setup(t, protocol)
				bornAgain(t, f.fs, id)
				unconfirmed(t, f.r.confirmRebirth(context.Background(), f.msg, identityFault()), "no picked birth")
			})
			t.Run("no identity refusal", func(t *testing.T) {
				f := setup(t, protocol)
				plain := errors.New("store: transient")
				if got := f.r.confirmRebirth(f.ctx, f.msg, plain); got != plain || f.hs.reads != 0 {
					t.Fatalf("confirmRebirth(%v) = %v after %d header read(s), want it returned as is, unread", plain, got, f.hs.reads)
				}
			})
			t.Run("a verdict is final", func(t *testing.T) {
				f := setup(t, protocol)
				first := f.r.confirmRebirth(f.ctx, f.msg, identityFault())
				bornAgain(t, f.fs, id)
				wrapped := fmt.Errorf("runner: a later step: %w", first)
				if got := f.r.confirmRebirth(f.ctx, f.msg, wrapped); got != wrapped || f.hs.reads != 1 || incarnationChanged(got) {
					t.Fatalf("a judged refusal judged again = %v after %d header read(s), want it returned as is after one", got, f.hs.reads)
				}
			})
		})
	}
}

// TestAnIdentityRefusalNothingConfirmsIsNeverAcked is the class half of the
// rule: every site that reads the run the delivery picked up answers a read
// refused as another incarnation — while the run is that very birth, its
// store faulting — as transient. The delivery is re-offered, never dropped as
// incarnation_changed, and nothing is written on the run. Each case is
// TestTheDeliveryRefusesARunBornAgainAfterItsPickup's, without the rebirth.
func TestAnIdentityRefusalNothingConfirmsIsNeverAcked(t *testing.T) {
	t.Parallel()
	nak := func(t *testing.T, what string, out preconditionOutcome) {
		t.Helper()
		if out.proceed || out.action != actionNak || out.finalStatus != identityUnconfirmedStatus {
			t.Fatalf("%s = %+v, want the delivery re-offered as %s", what, out, identityUnconfirmedStatus)
		}
	}
	stopsReoffered := func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, what string, err error) {
		t.Helper()
		if !identityRefused(err) || incarnationChanged(err) || !stoppedAttempt(err) {
			t.Fatalf("%s = %v, want an unconfirmed identity refusal, a stopped attempt", what, err)
		}
		nak(t, what+"'s disposition", r.stoppedAttemptOutcome(ctx, msg, err, 1))
	}
	engineErr := errors.New("engine: refused as superseded")
	type faultCase struct {
		bound, unbound bool
		// historicalEvents is the number of events the case appends to a
		// protocol-0 run's timeline: a read failure some sites record, on the
		// same birth. A protocol-1 run refuses that unbound append.
		historicalEvents int
		// stamped: the case may stamp the runner build on the run's record
		// (recordRunnerBuild), an observation, never an outcome.
		stamped bool
		run     func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome)
	}
	cases := map[string]faultCase{
		"resolveDeliveryPreconditions": {bound: true, run: func(t *testing.T, r *Runner, _ context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			nak(t, "a pickup carrying the picked birth", r.resolveDeliveryPreconditions(withPickedRun(context.Background(), pre.picked), msg))
		}},
		"supersededUnderLock": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			out, stale := r.supersededUnderLock(ctx, msg, iterlog.Nop())
			if !stale {
				t.Fatalf("the re-read under the lock went on: %+v", out)
			}
			nak(t, "the re-read under the lock", out)
		}},
		"supersededAfterEngine": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			nak(t, "the read after the engine", r.supersededAfterEngine(ctx, msg, engineErr))
		}},
		"adoptRunningUnderLock": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			r.lockLivenessOverride = true
			nak(t, "the adoption", r.adoptRunningUnderLock(ctx, msg, pre.preRun, &fakeDelivery{delivered: 1}, time.Now().Add(runningAdoptionFloor+time.Hour)))
		}},
		"spendResumeIntent": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			msg.Resume = &queue.ResumeSpec{CodemodeQuota: &queue.CodemodeQuotaPatch{QueuedAt: time.Now()}}
			stopsReoffered(t, r, ctx, msg, "spendResumeIntent", r.spendResumeIntent(ctx, msg, iterlog.Nop()))
		}},
		// PROBE-F: the invocation preparation's unbound load faults once.
		"executeHoldingLease/invocation": {unbound: true, stamped: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			runCtx, runCancel := context.WithCancelCause(ctx)
			defer runCancel(nil)
			stopsReoffered(t, r, ctx, msg, "executeHoldingLease", r.executeHoldingLease(runCtx, runCancel, msg, pre.preRun, nil, nopProgress{}, nil))
		}},
		// PROBE-Q: every load, bound or not, faults.
		"executeHoldingLease/every read": {bound: true, unbound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			runCtx, runCancel := context.WithCancelCause(ctx)
			defer runCancel(nil)
			stopsReoffered(t, r, ctx, msg, "executeHoldingLease", r.executeHoldingLease(runCtx, runCancel, msg, pre.preRun, nil, nopProgress{}, nil))
		}},
		"restoreBankedChain": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			msg.Resume = &queue.ResumeSpec{}
			base, err := r.restoreBankedChain(store.WithIdentity(ctx, msg.TenantID, msg.OwnerID), msg, t.TempDir(), "", nil)
			if base != "" {
				t.Fatalf("restoreBankedChain restored %q from a run it could not read", base)
			}
			stopsReoffered(t, r, ctx, msg, "restoreBankedChain", err)
		}},
		"readFinalizationRun": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			run, err := r.readFinalizationRun(ctx, msg)
			if run != nil {
				t.Fatalf("readFinalizationRun served %+v from a run it could not read", run)
			}
			stopsReoffered(t, r, ctx, msg, "readFinalizationRun", err)
		}},
		"refuseBeforeEngine": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			_, err := readRun(ctx, r.cfg.Store, msg.RunID)
			stopsReoffered(t, r, ctx, msg, "refuseBeforeEngine", r.refuseBeforeEngine(ctx, msg, "workflow", err))
		}},
		"bornAgainAfterEngine": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if born := r.bornAgainAfterEngine(ctx, msg, iterlog.Nop()); born != nil {
				t.Fatalf("bornAgainAfterEngine = %v, want nil: the post-engine steps go on", born)
			}
		}},
		"notInTransit": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			g := &capacityGuard{r: r, msg: msg, delivered: 1, maxDeliver: 3, logger: iterlog.Nop()}
			out, proceed := g.notInTransit(ctx)
			if proceed {
				t.Fatalf("notInTransit proceeded on a run it could not read: %+v", out)
			}
			nak(t, "notInTransit", out)
		}},
		"parkLostPlace": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			for _, delivered := range []int{1, 3} {
				g := &capacityGuard{r: r, msg: msg, delivered: delivered, maxDeliver: 3, logger: iterlog.Nop()}
				until := time.Now().Add(time.Hour)
				g.own(until, nil)
				status, reoffer := g.parkLostPlace(ctx, "fp-probe")
				if !reoffer || status != "capacity_place_lost_identity_unconfirmed" {
					t.Fatalf("parkLostPlace on delivery %d/3 = (%q, reoffer %v), want capacity_place_lost_identity_unconfirmed re-offered, never a final park", delivered, status, reoffer)
				}
				if owned, _, _ := g.ownedTransit(); !owned.Equal(until) {
					t.Fatalf("delivery %d/3: the guard let go of its transit (%v), want it kept for the redelivery", delivered, owned)
				}
			}
		}},
		"launchOverridesFor": {bound: true, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if got := r.launchOverridesFor(ctx, msg, iterlog.Nop()); got != nil {
				t.Fatalf("launchOverridesFor = %+v from a run it could not read", got)
			}
		}},
		// A refusal a bank cannot record on the doc goes on the run's
		// timeline, as any read failure does: the run is the same birth.
		"recordBankFailure": {bound: true, historicalEvents: 1, run: func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			r.recordBankFailure(ctx, msg, "bank refused: probe")
		}},
	}
	for _, protocol := range []store.RunDataProtocol{store.HistoricalRunData, store.IncarnationRunData} {
		for name, c := range cases {
			t.Run(fmt.Sprintf("protocol%d/%s", protocol, name), func(t *testing.T) {
				t.Parallel()
				const id = "run-faulting"
				fs := pickupRun(t, id, store.RunStatusRunning, protocol)
				st := &identityFaultStore{FilesystemRunStore: fs}
				r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
				msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
				ctx, pre := pickedUp(t, r, msg)
				before := readRunJSON(t, fs, id)
				events := successorEvents(t, fs, id)
				st.fault(c.bound, c.unbound)
				c.run(t, r, ctx, msg, pre)
				if st.faulted() == 0 {
					t.Fatal("fixture: no read of the run faulted")
				}
				after := readRunJSON(t, fs, id)
				if c.stamped {
					before, after = withoutRunnerStamp(t, before), withoutRunnerStamp(t, after)
				}
				if !bytes.Equal(before, after) {
					t.Fatalf("a delivery whose read faulted wrote on its run:\nbefore %s\nafter  %s", before, after)
				}
				want := 0
				if protocol == store.HistoricalRunData {
					want = c.historicalEvents
				}
				if again := successorEvents(t, fs, id); again != events+want {
					t.Fatalf("a delivery whose read faulted left %d new event(s) on its run's timeline, want %d", again-events, want)
				}
			})
		}
	}
}

// withoutRunnerStamp returns a run record without what the runner's build
// stamp writes on it (recordRunnerBuild): its version, and the write's own
// revision.
func withoutRunnerStamp(t *testing.T, raw []byte) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "runner_version")
	delete(doc, "updated_at")
	delete(doc, "cas_version")
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// faultingRetryStore is the arming store whose bound loads of the run answer
// identityFault while its header names the run it holds.
type faultingRetryStore struct {
	*cancelAwareStore
	faulting bool
}

func (s *faultingRetryStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if _, bound := store.RunDataBindingFrom(ctx); bound && s.faulting {
		return nil, identityFault()
	}
	return s.cancelAwareStore.LoadRun(ctx, id)
}

// TestAUsageWindowParkClosesTheLeaseOfAnAttemptThatExecutedNothing: a
// usage-window refusal before the executor ran (usage nil, a pre-flight
// refusal) on a delivery its capacity guard holds. A park is final for the
// bundle, so its credential-pool lease is closed — armed, or left to a
// successor. A read nothing confirms as a rebirth re-offers the delivery:
// nothing armed, and the lease kept for the redelivery.
func TestAUsageWindowParkClosesTheLeaseOfAnAttemptThatExecutedNothing(t *testing.T) {
	t.Parallel()
	const id = "run-usage-lease"
	cases := []struct {
		name               string
		reborn, faulting   bool
		status             string
		acks, naks         int
		armed, leaseClosed bool
	}{
		{name: "armed", status: "usage_limit_retry", acks: 1, armed: true, leaseClosed: true},
		{name: "born again", reborn: true, status: incarnationChangedStatus, acks: 1, leaseClosed: true},
		{name: "identity unconfirmed", faulting: true, status: identityUnconfirmedStatus, naks: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st := &faultingRetryStore{cancelAwareStore: &cancelAwareStore{run: &store.Run{ID: id, WorkflowName: "wf", Status: store.RunStatusFailedResumable, BirthID: store.NewRunBirthID()}}}
			bound, _, err := store.ObserveRun(context.Background(), st, id)
			if err != nil {
				t.Fatal(err)
			}
			picked, _ := store.RunDataBindingFrom(bound)
			if c.reborn {
				st.run.BirthID = store.NewRunBirthID()
			}
			st.faulting = c.faulting
			pool := newPoolHarnessForRun(t, credpool.Limits{MaxUSDPerDay: 10, MaxConcurrentRuns: 1}, id)
			r := &Runner{cfg: Config{Store: st, CredPool: pool.broker, Logger: iterlog.Nop()}, maxDeliverOverride: 3}
			msg := usageMsg(id)
			msg.TenantID = "team-1"
			msg.PublishedAtRFC = time.Now().UTC().Add(time.Millisecond).Format(time.RFC3339Nano)
			g := &capacityGuard{r: r, msg: msg, delivered: 1, maxDeliver: 3, logger: iterlog.Nop()}
			ctx := withCapacityGuard(withPickedRun(context.Background(), picked), g)
			d := &fakeDelivery{delivered: 1}
			handled, status := r.parkUsageLimitRetry(ctx, weeklyWindowErr(time.Now().Add(6*time.Hour)), d, msg, nil, iterlog.Nop())
			if !handled || status != c.status || st.armed != c.armed || d.acks != c.acks || d.naks != c.naks || d.terms != 0 {
				t.Fatalf("the park = (handled %v, %q), armed %v, acks %d, naks %d, terms %d — want (true, %q), armed %v, acks %d, naks %d", handled, status, st.armed, d.acks, d.naks, d.terms, c.status, c.armed, c.acks, c.naks)
			}
			leases, err := pool.leases.ListByDonor(context.Background(), "donor", 10)
			if err != nil || len(leases) != 1 {
				t.Fatalf("leases = %+v, %v, want the delivery's one lease", leases, err)
			}
			if leases[0].Closed != c.leaseClosed {
				t.Fatalf("the delivery's pool lease closed = %v after %s, want %v", leases[0].Closed, status, c.leaseClosed)
			}
		})
	}
}

// identityFaultLaunch creates a queued launch of a one-node bot on a
// filesystem store that faults as mode says, and publishes its message.
func identityFaultLaunch(t *testing.T, conn *natsq.Conn, mode func(*identityFaultStore)) (*identityFaultStore, *store.Run) {
	t.Helper()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID := fmt.Sprintf("run-identity-fault-%d", time.Now().UnixNano())
	created, err := store.CreateRunWithValueFormat(store.WithIdentity(context.Background(), "team-1", "u1"), fs, store.RunCreateSpec{ID: runID, WorkflowName: "main", Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	st := &identityFaultStore{FilesystemRunStore: fs}
	mode(st)
	pr := parsertest.Parse("main.bot", "workflow main:\n  entry: done\n")
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(&queue.RunMessage{V: queue.SchemaVersion, RunID: runID, WorkflowName: "main", IRCompiled: body, TenantID: created.TenantID, OwnerID: created.OwnerID,
		PublishedAtRFC: time.Now().UTC().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(context.Background(), natsq.SubjectRuns, payload, jetstream.WithMsgID(runID+"|launch")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	return st, created
}

// TestProcessOne_anIdentityFaultWithoutARebirthIsReoffered drives real
// deliveries of a run that is never born again while its store answers its
// loads with the identity sentinel joined to an I/O error: once, on the
// invocation preparation's unbound load (PROBE-F), then on every load from
// it on (PROBE-Q). The delivery is handed back to the queue, never acked as
// incarnation_changed, and nothing but the runner build stamp is written on
// the run.
func TestProcessOne_anIdentityFaultWithoutARebirthIsReoffered(t *testing.T) {
	uri := schemaRolloutNATSURI(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	modes := map[string]func(*identityFaultStore){
		"the invocation's load": func(s *identityFaultStore) { s.unbound = true },
		"every load from it on": func(s *identityFaultStore) { s.armOnUnbound = true },
	}
	for name, mode := range modes {
		t.Run(name, func(t *testing.T) {
			conn, _ := schemaRolloutConn(t, uri)
			st, created := identityFaultLaunch(t, conn, mode)
			before := readRunJSON(t, st.FilesystemRunStore, created.ID)
			r := &Runner{cfg: Config{NATS: conn, Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
			cons, err := conn.NewConsumer(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			d := fetchOrNil(t, cons, 5*time.Second)
			if d == nil {
				t.Fatal("no delivery")
			}
			r.processOne(context.Background(), d)
			if st.faulted() == 0 {
				t.Fatal("fixture: no load of the run faulted")
			}
			// The runner build stamp is an observation, never an outcome.
			if after := withoutRunnerStamp(t, readRunJSON(t, st.FilesystemRunStore, created.ID)); !bytes.Equal(withoutRunnerStamp(t, before), after) {
				t.Fatalf("a delivery whose loads faulted wrote on its run:\nbefore %s\nafter  %s", before, after)
			}
			again := fetchOrNil(t, cons, 5*time.Second)
			if again == nil {
				t.Fatal("the delivery was not handed back: a store fault on a run never born again was acked as a rebirth")
			}
			if err := again.Ack(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
