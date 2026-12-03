package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
)

// pickupRun creates run id on a filesystem store, born through the store's
// creator (it carries a birth identity), in status, under protocol: a
// protocol-1 run is Exact × Incarnation, admitted by an iterion_exact build
// only (storetest.RequireIncarnation).
func pickupRun(t *testing.T, id string, status store.RunStatus, protocol store.RunDataProtocol) *store.FilesystemRunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: status}
	if protocol == store.IncarnationRunData {
		storetest.RequireIncarnation(t)
		spec.Format, spec.DataProtocol = store.ExactValueFormat, store.IncarnationRunData
	}
	created, err := store.CreateRunWithValueFormat(store.WithIdentity(t.Context(), "team-1", "u1"), st, spec)
	if err != nil {
		t.Fatal(err)
	}
	if created.BirthID == "" || created.DataProtocol != protocol {
		t.Fatalf("fixture: run %s born with birth %q protocol %d, want a birth under protocol %d", id, created.BirthID, created.DataProtocol, protocol)
	}
	return st
}

func runJSONPath(st *store.FilesystemRunStore, id string) string {
	return filepath.Join(st.Root(), "runs", id, "run.json")
}

func readRunJSON(t *testing.T, st *store.FilesystemRunStore, id string) []byte {
	t.Helper()
	raw, err := os.ReadFile(runJSONPath(st, id))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

var birthIDField = regexp.MustCompile(`"birth_id":\s*"[^"]*"`)

// bornAgain rewrites run id's record as another birth under the same ID —
// what a delete and a re-creation under the ID leave — and returns the
// successor's birth.
func bornAgain(t *testing.T, st *store.FilesystemRunStore, id string) string {
	t.Helper()
	raw := readRunJSON(t, st, id)
	if len(birthIDField.FindAll(raw, -1)) != 1 {
		t.Fatalf("fixture: run %s's record does not hold exactly one birth_id", id)
	}
	successor := store.NewRunBirthID()
	if err := os.WriteFile(runJSONPath(st, id), birthIDField.ReplaceAll(raw, []byte(`"birth_id":"`+successor+`"`)), 0o600); err != nil {
		t.Fatal(err)
	}
	return successor
}

// successorEvents counts the events on the timeline of the birth run id
// holds now, read under its own observation.
func successorEvents(t *testing.T, st *store.FilesystemRunStore, id string) int {
	t.Helper()
	bound, _, err := store.ObserveRun(context.Background(), st, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.LoadEvents(bound, id)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

// pickedUp runs msg's pickup on r and returns the delivery's context as
// processOne carries it past the pickup: bound to what the pickup observed.
func pickedUp(t *testing.T, r *Runner, msg *queue.RunMessage) (context.Context, preconditionOutcome) {
	t.Helper()
	pre := r.resolveDeliveryPreconditions(context.Background(), msg)
	if !pre.proceed {
		t.Fatalf("fixture: the pickup did not proceed: %+v", pre)
	}
	if pre.picked.Header().RunID != msg.RunID || pre.picked.Header().BirthID == "" {
		t.Fatalf("the pickup bound %+v, want the observed birth of run %s", pre.picked.Header(), msg.RunID)
	}
	return withPickedRun(context.Background(), pre.picked), pre
}

// TestTheDeliveryRefusesARunBornAgainAfterItsPickup is P5c's proof: the
// pickup observes the run and binds before its first load, and every later
// read the delivery makes of the run is made under that binding. The run is
// born again under its ID between the pickup and the read: each read refuses
// it, the delivery is dropped, and nothing is written on the successor.
func TestTheDeliveryRefusesARunBornAgainAfterItsPickup(t *testing.T) {
	t.Parallel()
	engineErr := errors.New("engine: refused as superseded")
	cases := map[string]func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome){
		"supersededUnderLock": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			out, stale := r.supersededUnderLock(ctx, msg, iterlog.Nop())
			if !stale || out.action != actionAck || out.finalStatus != "incarnation_changed" {
				t.Fatalf("the re-read under the lock = (%+v, stale %v), want the delivery dropped as incarnation_changed", out, stale)
			}
		},
		"supersededAfterEngine": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if out := r.supersededAfterEngine(ctx, msg, engineErr); out.action != actionAck || out.finalStatus != "incarnation_changed" {
				t.Fatalf("the read after the engine = %+v, want the delivery dropped as incarnation_changed", out)
			}
		},
		"adoptRunningUnderLock": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			r.lockLivenessOverride = true
			out := r.adoptRunningUnderLock(ctx, msg, pre.preRun, &fakeDelivery{delivered: 1}, time.Now().Add(runningAdoptionFloor+time.Hour))
			if out.proceed || out.action != actionAck || out.finalStatus != "incarnation_changed" {
				t.Fatalf("the adoption = %+v, want the delivery dropped as incarnation_changed, never an adopted successor", out)
			}
		},
		"spendResumeIntent": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			msg.Resume = &queue.ResumeSpec{CodemodeQuota: &queue.CodemodeQuotaPatch{QueuedAt: time.Now()}}
			if err := r.spendResumeIntent(ctx, msg, iterlog.Nop()); !incarnationChanged(err) {
				t.Fatalf("spendResumeIntent = %v, want a confirmed rebirth", err)
			}
		},
		"executeHoldingLease": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			runCtx, runCancel := context.WithCancelCause(ctx)
			defer runCancel(nil)
			err := r.executeHoldingLease(runCtx, runCancel, msg, pre.preRun, nil, nopProgress{}, nil)
			if !errors.Is(err, store.ErrRunDataIdentityChanged) || !stoppedAttempt(err) {
				t.Fatalf("executeHoldingLease = %v, want ErrRunDataIdentityChanged, a stopped attempt", err)
			}
			if out := r.stoppedAttemptOutcome(ctx, msg, err, 1); out.action != actionAck || out.finalStatus != incarnationChangedStatus {
				t.Fatalf("the stopped attempt's disposition = %+v, want the delivery dropped as incarnation_changed", out)
			}
		},
		"buildExecutor": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, pre preconditionOutcome) {
			bound, err := store.BindRunValueFormat(ctx, pre.preRun)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := r.buildExecutor(bound, msg, nil, "", iterlog.Nop(), nil, nil); !errors.Is(err, store.ErrRunDataIdentityChanged) {
				t.Fatalf("buildExecutor = %v, want ErrRunDataIdentityChanged", err)
			}
		},
		"launchOverridesFor": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if got := r.launchOverridesFor(ctx, msg, iterlog.Nop()); got != nil {
				t.Fatalf("launchOverridesFor read the successor's rows: %+v", got)
			}
		},
		"recordBankFailure": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			r.recordBankFailure(ctx, msg, "bank refused: probe")
		},
		"restoreBankedChain": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			msg.Resume = &queue.ResumeSpec{}
			base, err := r.restoreBankedChain(store.WithIdentity(ctx, msg.TenantID, msg.OwnerID), msg, t.TempDir(), "", nil)
			if !incarnationChanged(err) || !stoppedAttempt(err) || base != "" {
				t.Fatalf("restoreBankedChain = (%q, %v), want ErrRunDataIdentityChanged, a stopped attempt: the restore stops the attempt", base, err)
			}
		},
		"readFinalizationRun": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			run, err := r.readFinalizationRun(ctx, msg)
			if !incarnationChanged(err) || !stoppedAttempt(err) || run != nil {
				t.Fatalf("readFinalizationRun = (%+v, %v), want ErrRunDataIdentityChanged, a stopped attempt: the engine never starts on the successor", run, err)
			}
		},
		"parkLostPlace": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			r.maxDeliverOverride = 3
			g := &capacityGuard{r: r, msg: msg, delivered: 1, maxDeliver: r.maxDeliver(), logger: iterlog.Nop()}
			g.own(time.Now().Add(time.Hour), nil)
			status, reoffer := g.parkLostPlace(ctx, "fp-probe")
			if reoffer || status != "capacity_place_lost_incarnation_changed" {
				t.Fatalf("parkLostPlace = (%q, reoffer %v), want capacity_place_lost_incarnation_changed, never re-offered onto the successor", status, reoffer)
			}
			if owned, _, _ := g.ownedTransit(); !owned.IsZero() {
				t.Fatalf("the guard still owns a transit (%v) on a run that no longer exists", owned)
			}
		},
		"refuseBeforeEngine": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			_, read := readRun(ctx, r.cfg.Store, msg.RunID)
			err := r.refuseBeforeEngine(ctx, msg, "workflow", read)
			if out := r.stoppedAttemptOutcome(ctx, msg, err, 1); !incarnationChanged(err) || out.action != actionAck || out.finalStatus != incarnationChangedStatus {
				t.Fatalf("refuseBeforeEngine = %v, disposed as %+v, want a confirmed rebirth dropped as incarnation_changed", err, out)
			}
		},
		"bornAgainAfterEngine": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if born := r.bornAgainAfterEngine(ctx, msg, iterlog.Nop()); !incarnationChanged(born) {
				t.Fatalf("bornAgainAfterEngine = %v, want a confirmed rebirth", born)
			}
		},
		"notInTransit": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			g := &capacityGuard{r: r, msg: msg, delivered: 1, maxDeliver: 3, logger: iterlog.Nop()}
			if out, proceed := g.notInTransit(ctx); proceed || out.action != actionAck || out.finalStatus != incarnationChangedStatus {
				t.Fatalf("notInTransit = (%+v, proceed %v), want the delivery dropped as incarnation_changed", out, proceed)
			}
		},
		"readRun": func(t *testing.T, r *Runner, ctx context.Context, msg *queue.RunMessage, _ preconditionOutcome) {
			if run, err := readRun(ctx, r.cfg.Store, msg.RunID); !errors.Is(err, store.ErrRunDataIdentityChanged) || run != nil {
				t.Fatalf("readRun = (%+v, %v), want ErrRunDataIdentityChanged and no run", run, err)
			}
		},
	}
	for _, protocol := range []store.RunDataProtocol{store.HistoricalRunData, store.IncarnationRunData} {
		for name, read := range cases {
			t.Run(fmt.Sprintf("protocol%d/%s", protocol, name), func(t *testing.T) {
				t.Parallel()
				const id = "run-picked"
				st := pickupRun(t, id, store.RunStatusRunning, protocol)
				r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
				msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
				ctx, pre := pickedUp(t, r, msg)
				picked := pre.picked.Header().BirthID
				if successor := bornAgain(t, st, id); successor == picked {
					t.Fatalf("fixture: the successor %q is the picked birth", successor)
				}
				successor := readRunJSON(t, st, id)
				events := successorEvents(t, st, id)
				read(t, r, ctx, msg, pre)
				if after := readRunJSON(t, st, id); !bytes.Equal(successor, after) {
					t.Fatalf("the delivery of birth %s wrote on its successor:\nbefore %s\nafter  %s", picked, successor, after)
				}
				if again := successorEvents(t, st, id); again != events {
					t.Fatalf("the delivery of birth %s appended %d event(s) to its successor's timeline", picked, again-events)
				}
			})
		}
	}
}

// TestTheDeliveryReadsTheRunItPickedUp is the dormant half: with the same
// incarnation in the store, every later read is served as before.
func TestTheDeliveryReadsTheRunItPickedUp(t *testing.T) {
	t.Parallel()
	const id = "run-same"
	st := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	ctx, pre := pickedUp(t, r, msg)
	if out, stale := r.supersededUnderLock(ctx, msg, iterlog.Nop()); stale {
		t.Fatalf("the re-read under the lock dropped a delivery of the run it picked up: %+v", out)
	}
	run, err := readRun(ctx, st, id)
	if err != nil || run.BirthID != pre.picked.Header().BirthID {
		t.Fatalf("readRun = (%+v, %v), want the picked birth %s", run, err, pre.picked.Header().BirthID)
	}
}

// TestAPickupComparesTheBindingItsDeliveryCarries is the seam a message
// carrying its run's header binds through: a binding the delivery's context
// carries at pickup is compared with the observation, never replaced. A
// successor born under the same ID is dropped at the pickup itself; without
// one, the pickup observes whatever birth the ID holds.
func TestAPickupComparesTheBindingItsDeliveryCarries(t *testing.T) {
	t.Parallel()
	const id = "run-carried"
	st := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	_, first := pickedUp(t, r, msg)
	successor := bornAgain(t, st, id)
	before := readRunJSON(t, st, id)

	out := r.resolveDeliveryPreconditions(withPickedRun(context.Background(), first.picked), msg)
	if out.proceed || out.action != actionAck || out.finalStatus != "incarnation_changed" {
		t.Fatalf("a pickup carrying birth %s over the successor %s = %+v, want the delivery dropped as incarnation_changed", first.picked.Header().BirthID, successor, out)
	}
	fresh := r.resolveDeliveryPreconditions(context.Background(), msg)
	if !fresh.proceed || fresh.picked.Header().BirthID != successor {
		t.Fatalf("a pickup carrying no binding = %+v, want the successor's birth %s observed", fresh, successor)
	}
	if after := readRunJSON(t, st, id); !bytes.Equal(before, after) {
		t.Fatal("a pickup wrote on the run it observed")
	}
}

// rebirthOnObserve is a filesystem store whose run is born again under its
// ID right after a header observation, before the load that follows it.
type rebirthOnObserve struct {
	*store.FilesystemRunStore
	t    *testing.T
	done bool
}

func (s *rebirthOnObserve) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if !s.done {
		s.done = true
		bornAgain(s.t, s.FilesystemRunStore, id)
	}
	return h, err
}

// TestAPickupReoffersARunBornAgainWhileItObserves: with no binding carried, a
// successor born between the pickup's header observation and its load is
// re-offered — the message names no birth, and the redelivery observes the ID
// afresh — never served as the run the header observed.
func TestAPickupReoffersARunBornAgainWhileItObserves(t *testing.T) {
	t.Parallel()
	const id = "run-racing"
	fs := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	r := &Runner{cfg: Config{Store: &rebirthOnObserve{FilesystemRunStore: fs, t: t}, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	out := r.resolveDeliveryPreconditions(context.Background(), msg)
	if out.proceed || out.action != actionNak || out.finalStatus != "incarnation_changed_during_observation" {
		t.Fatalf("a pickup whose run was born again mid-observation = %+v, want a Nak, the redelivery observing it afresh", out)
	}
}

// protocolOneRun creates run id as a protocol-1 (Exact × Incarnation) run.
// A build with iterion_exact creates it through the store's creator; a build
// without it cannot, and the record is written as a protocol-1 build leaves
// it: a format-2 birth whose header names protocol 1.
func protocolOneRun(t *testing.T, id string) *store.FilesystemRunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	if store.ExactQualificationBuild() {
		if _, err := store.CreateRunWithValueFormat(ctx, st, store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: store.RunStatusRunning, Format: store.ExactValueFormat, DataProtocol: store.IncarnationRunData}); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if _, err := store.CreateRunWithValueFormat(ctx, st, store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: store.RunStatusRunning, Format: store.ExactValueFormat}); err != nil {
		t.Fatal(err)
	}
	raw := readRunJSON(t, st, id)
	if bytes.Contains(raw, []byte(`"data_protocol"`)) || !bytes.HasPrefix(raw, []byte("{")) {
		t.Fatalf("fixture: unexpected record shape %s", raw)
	}
	if err := os.WriteFile(runJSONPath(st, id), append([]byte(`{"data_protocol":1,`), raw[1:]...), 0o600); err != nil {
		t.Fatal(err)
	}
	return st
}

// TestAPickupLeavesARunItCannotServeToARunnerThatCan: a protocol-1 run picked
// up by a build without iterion_exact is the store's typed refusal
// (ErrRunDataCapability). The delivery is re-offered with a delay, archived on
// the DLQ on its last permitted attempt, never terminated, and the run is
// never written. A build with the tag serves the same run: it proceeds.
func TestAPickupLeavesARunItCannotServeToARunnerThatCan(t *testing.T) {
	t.Parallel()
	const id = "run-protocol-one"
	st := protocolOneRun(t, id)
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}, maxDeliverOverride: 3}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	before := readRunJSON(t, st, id)

	pre := r.lastDeliveryDisposition(r.resolveDeliveryPreconditions(context.Background(), msg), 1)
	if store.ExactQualificationBuild() {
		if !pre.proceed || pre.picked.Header().Protocol != store.IncarnationRunData {
			t.Fatalf("an iterion_exact runner's pickup of a protocol-1 run = %+v, want it to proceed bound to protocol 1", pre)
		}
		return
	}
	d := &fakeDelivery{delivered: 1}
	r.dispatchPickup(msg, d, pre, iterlog.Nop())
	if d.terms != 0 || d.acks != 0 || d.naks != 0 || len(d.nakDelays) != 1 || d.nakDelays[0] != unservedRunDataNakDelay {
		t.Fatalf("a run this runner cannot serve, on delivery 1/3: terms=%d acks=%d naks=%d delayed naks=%v, want one Nak delayed by %s and never a Term", d.terms, d.acks, d.naks, d.nakDelays, unservedRunDataNakDelay)
	}
	if pre.archive != nil || pre.finalStatus != "run_data_unserved" {
		t.Fatalf("delivery 1/3 outcome = %+v, want run_data_unserved re-offered, no archive", pre)
	}

	var archived []string
	r.dlqArchive = func(_ context.Context, _ jsDelivery, reason string) error {
		archived = append(archived, reason)
		return nil
	}
	last := &fakeDelivery{delivered: 3}
	r.dispatchPickup(msg, last, r.lastDeliveryDisposition(r.resolveDeliveryPreconditions(context.Background(), msg), 3), iterlog.Nop())
	if last.terms != 0 || last.acks != 1 || len(archived) != 1 || !strings.Contains(archived[0], store.ErrRunDataCapability.Error()) {
		t.Fatalf("the last delivery of a run this runner cannot serve: terms=%d acks=%d archived=%q, want the copy on the DLQ naming the refusal, the delivery acked, never a Term", last.terms, last.acks, archived)
	}

	r.dlqArchive = func(context.Context, jsDelivery, string) error { return errors.New("broker unavailable") }
	unconfirmed := &fakeDelivery{delivered: 3}
	r.dispatchPickup(msg, unconfirmed, r.lastDeliveryDisposition(r.resolveDeliveryPreconditions(context.Background(), msg), 3), iterlog.Nop())
	if unconfirmed.terms != 0 || unconfirmed.acks != 0 || unconfirmed.naks != 1 {
		t.Fatalf("an archive the DLQ did not confirm: terms=%d acks=%d naks=%d, want a Nak, never a Term nor an Ack", unconfirmed.terms, unconfirmed.acks, unconfirmed.naks)
	}
	if after := readRunJSON(t, st, id); !bytes.Equal(before, after) {
		t.Fatalf("a runner that cannot serve the run wrote it:\nbefore %s\nafter  %s", before, after)
	}
}

// rebirthOnLock is a filesystem store whose run is born again under its ID
// the first time a delivery takes the run's lock: between the pickup's
// observation and every read the delivery makes under the lock.
type rebirthOnLock struct {
	*store.FilesystemRunStore
	t         *testing.T
	successor []byte
}

func (s *rebirthOnLock) LockRun(ctx context.Context, id string) (store.RunLock, error) {
	lock, err := s.FilesystemRunStore.LockRun(ctx, id)
	if err == nil && s.successor == nil {
		bornAgain(s.t, s.FilesystemRunStore, id)
		s.successor = readRunJSON(s.t, s.FilesystemRunStore, id)
	}
	return lock, err
}

// TestProcessOne_aRunBornAgainAfterItsPickupIsNeverExecuted drives a real
// delivery: the run is born again under its ID once the delivery holds its
// lock. The delivery carries the binding its pickup observed into every
// later read, so it is dropped — acked, never redelivered — and the
// successor is neither executed nor written.
func TestProcessOne_aRunBornAgainAfterItsPickupIsNeverExecuted(t *testing.T) {
	uri := schemaRolloutNATSURI(t)
	conn, _ := schemaRolloutConn(t, uri)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	runID := fmt.Sprintf("run-reborn-%d", time.Now().UnixNano())
	created, err := store.CreateRunWithValueFormat(ctx, fs, store.RunCreateSpec{ID: runID, WorkflowName: "main", Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	st := &rebirthOnLock{FilesystemRunStore: fs, t: t}
	r := &Runner{cfg: Config{NATS: conn, Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	pr := parsertest.Parse("main.bot", "workflow main:\n  entry: done\n")
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	msg := &queue.RunMessage{V: queue.SchemaVersion, RunID: runID, WorkflowName: "main", IRCompiled: body, TenantID: created.TenantID, OwnerID: created.OwnerID,
		PublishedAtRFC: time.Now().UTC().Format(time.RFC3339Nano)}
	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(context.Background(), natsq.SubjectRuns, payload, jetstream.WithMsgID(runID+"|launch")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cons, err := conn.NewConsumer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := fetchOrNil(t, cons, 5*time.Second)
	if d == nil {
		t.Fatal("no delivery")
	}
	r.processOne(context.Background(), d)
	if st.successor == nil {
		t.Fatal("fixture: the delivery never took the run's lock, so no successor was born")
	}
	if after := readRunJSON(t, fs, runID); !bytes.Equal(st.successor, after) {
		t.Fatalf("the delivery of birth %s acted on its successor:\nborn  %s\nafter %s", created.BirthID, st.successor, after)
	}
	if again := fetchOrNil(t, cons, 3*time.Second); again != nil {
		t.Fatalf("the delivery was handed back (delivery %d): a run born again under its ID drops it", again.NumDelivered())
	}
}
