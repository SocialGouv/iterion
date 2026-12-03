package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// setRunField rewrites one top-level field of run id's record on disk.
func setRunField(t *testing.T, st *store.FilesystemRunStore, id, key string, value any) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(readRunJSON(t, st, id), &doc); err != nil {
		t.Fatal(err)
	}
	doc[key] = value
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runJSONPath(st, id), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAUsageWindowParkLeavesASuccessorToItsOwnDelivery: the usage-window park
// reads the run under the binding its delivery's pickup observed. A run born
// again under its ID since is acked as incarnation_changed — nothing armed,
// nothing re-offered — never handed back to the queue, whose redelivery would
// observe the successor afresh. The same park on the picked birth arms.
func TestAUsageWindowParkLeavesASuccessorToItsOwnDelivery(t *testing.T) {
	t.Parallel()
	const id = "run-usage-park"
	for _, reborn := range []bool{false, true} {
		t.Run(fmt.Sprintf("reborn=%v", reborn), func(t *testing.T) {
			t.Parallel()
			st := &cancelAwareStore{run: &store.Run{ID: id, WorkflowName: "wf", Status: store.RunStatusFailedResumable, BirthID: store.NewRunBirthID()}}
			bound, _, err := store.ObserveRun(context.Background(), st, id)
			if err != nil {
				t.Fatal(err)
			}
			picked, _ := store.RunDataBindingFrom(bound)
			if reborn {
				st.run.BirthID = store.NewRunBirthID()
			}
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
			d := &fakeDelivery{delivered: 1}
			handled, status := r.parkUsageLimitRetry(withPickedRun(context.Background(), picked), weeklyWindowErr(time.Now().Add(6*time.Hour)), d, usageMsg(id), nil, iterlog.Nop())
			if !reborn {
				if !handled || status != "usage_limit_retry" || !st.armed || d.acks != 1 {
					t.Fatalf("control: the park of the picked birth = (handled %v, %q, armed %v, acks %d), want an armed retry, acked", handled, status, st.armed, d.acks)
				}
				return
			}
			if !handled || status != incarnationChangedStatus {
				t.Fatalf("the park of a run born again = (handled %v, %q), want handled as %s — never the nak/DLQ fall-through that re-offers it", handled, status, incarnationChangedStatus)
			}
			if st.armed || d.acks != 1 || d.naks != 0 || len(d.nakDelays) != 0 || d.terms != 0 {
				t.Fatalf("the delivery of a run born again: armed %v, acks %d, naks %d, delayed naks %d, terms %d — want acked once, nothing armed", st.armed, d.acks, d.naks, len(d.nakDelays), d.terms)
			}
		})
	}
}

// TestTheSpendOfADeliveryIsNeverChargedToASuccessorsRepository: the
// credential spend reads the repository from the run the delivery picked up.
// A run born again under its ID, for another repository, is attributed to no
// repository — never charged to the successor's.
func TestTheSpendOfADeliveryIsNeverChargedToASuccessorsRepository(t *testing.T) {
	t.Parallel()
	const id = "run-spend"
	for _, reborn := range []bool{false, true} {
		t.Run(fmt.Sprintf("reborn=%v", reborn), func(t *testing.T) {
			t.Parallel()
			st := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
			setRunField(t, st, id, "project_path", "org/picked")
			counter := credusage.NewMemoryCounter()
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop(), CredUsage: counter}}
			msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
			ctx, _ := pickedUp(t, r, msg)
			if reborn {
				bornAgain(t, st, id)
				setRunField(t, st, id, "project_path", "org/successor")
			}
			ctx = secrets.WithCredentials(ctx, secrets.Credentials{
				OAuthCredentialFiles: map[string]string{delegate.BackendClaudeCode: "/nonexistent/oauth"},
				Fingerprints:         map[string]string{delegate.BackendClaudeCode: "fp-forfait"},
			})
			usage := newMetricsEmitter(nil, nil, nil, nil)
			usage.observe(store.Event{Type: store.EventLLMRequest, NodeID: "implement", Data: map[string]any{"model": "anthropic/claude-opus-5"}})
			usage.observe(store.Event{Type: store.EventDelegateFinished, NodeID: "implement", Data: map[string]any{"backend": delegate.BackendClaudeCode, "tokens": float64(9000), "cost_usd": 4.5}})
			now := time.Now().UTC()
			r.recordCredentialSpend(ctx, msg, usage, now)
			onPicked, err := counter.ListByRepo(context.Background(), now, "org/picked")
			if err != nil {
				t.Fatal(err)
			}
			onSuccessor, err := counter.ListByRepo(context.Background(), now, "org/successor")
			if err != nil {
				t.Fatal(err)
			}
			if !reborn {
				if len(onPicked) != 1 {
					t.Fatalf("control: the picked run's spend booked %d row(s) on its repository org/picked, want 1", len(onPicked))
				}
				return
			}
			if len(onSuccessor) != 0 || len(onPicked) != 0 {
				t.Fatalf("the spend of a delivery whose run was born again booked %d row(s) on the successor's repository and %d on the picked one, want none: attributed to no repository", len(onSuccessor), len(onPicked))
			}
		})
	}
}

// TestTheUsageCapPreflightStopsOnASuccessor: a resume's pre-flight reads the
// launch inputs off the run its delivery picked up. A run born again under
// its ID since stops the attempt (a stopped attempt, dropped as
// incarnation_changed) instead of judging the whole graph, which parks the
// successor and writes its refusal there.
func TestTheUsageCapPreflightStopsOnASuccessor(t *testing.T) {
	blankAnthropicWireEnv(t)
	const id = "run-vars"
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateRunWithValueFormat(store.WithIdentity(t.Context(), "team-1", "u1"), st, store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: store.RunStatusRunning, Inputs: map[string]any{"mono_family": "gpt"}}); err != nil {
		t.Fatal(err)
	}
	r := capRunner(capTestPolicy(), softCappedForfait(t), st)
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	_, pre := pickedUp(t, r, msg)
	msg.Resume = &queue.ResumeSpec{}
	wf := monoTopology(monoFamilyVar("claude"))
	ctx := store.WithIdentity(withPickedRun(forfaitBesidePinnedKeys(t), pre.picked), "team-1", "u1")
	if err := r.usageCapPreflight(ctx, wf, msg, iterlog.Nop()); err != nil {
		t.Fatalf("control: the picked run, whose launch pinned gpt off the capped route, parked: %v", err)
	}
	bornAgain(t, st, id)
	successor := readRunJSON(t, st, id)
	events := successorEvents(t, st, id)
	err = r.usageCapPreflight(ctx, wf, msg, iterlog.Nop())
	if !errors.Is(err, store.ErrRunDataIdentityChanged) || !stoppedAttempt(err) {
		t.Fatalf("the pre-flight of a run born again = %v, want ErrRunDataIdentityChanged, a stopped attempt", err)
	}
	if after := readRunJSON(t, st, id); !bytes.Equal(successor, after) {
		t.Fatalf("the pre-flight wrote on the successor:\nbefore %s\nafter  %s", successor, after)
	}
	if again := successorEvents(t, st, id); again != events {
		t.Fatalf("the pre-flight appended %d event(s) to the successor's timeline", again-events)
	}
}

// rebirthOnScan is a filesystem store whose run is born again under its ID,
// with a parked bank attempt on the successor's timeline, between the run
// doc's read and the event scan that follows it.
type rebirthOnScan struct {
	*store.FilesystemRunStore
	t      *testing.T
	reborn bool
}

func (s *rebirthOnScan) ScanEvents(ctx context.Context, id string, visit func(*store.Event) bool) error {
	if !s.reborn {
		s.reborn = true
		bornAgain(s.t, s.FilesystemRunStore, id)
		sctx, _, err := store.ObserveRun(store.WithIdentity(context.Background(), "team-1", "u1"), s.FilesystemRunStore, id)
		if err != nil {
			s.t.Fatal(err)
		}
		if _, err := s.AppendEvent(sctx, id, store.Event{Type: store.EventRunBankAttempt, Data: map[string]any{"ref": "refs/successor/attempt", "head": "5ucce55or"}}); err != nil {
			s.t.Fatal(err)
		}
	}
	return s.FilesystemRunStore.ScanEvents(ctx, id, visit)
}

// TestTheBankedChainIsSearchedOnThePickedRunOnly: the chain a re-execution
// restores is looked up on the run doc, then on its timeline, both under the
// binding the delivery's pickup observed. A run born again between the two
// reads is refused, never searched for the successor's parked chain.
func TestTheBankedChainIsSearchedOnThePickedRunOnly(t *testing.T) {
	t.Parallel()
	const id = "run-scan"
	fs := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	st := &rebirthOnScan{FilesystemRunStore: fs, t: t}
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1"}
	ctx, _ := pickedUp(t, r, msg)
	ctx = store.WithIdentity(ctx, msg.TenantID, msg.OwnerID)
	chain, err := r.findBankedChain(ctx, id)
	if !st.reborn {
		t.Fatal("fixture: the lookup never scanned the timeline, so no successor was born")
	}
	if !errors.Is(err, store.ErrRunDataIdentityChanged) || chain.Ref != "" {
		t.Fatalf("findBankedChain = (%+v, %v), want ErrRunDataIdentityChanged and no chain: the scan is bound to the picked birth", chain, err)
	}
	// Control: with the picked birth still in place, the same scan finds a
	// chain the picked run parked.
	same := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	rs := &Runner{cfg: Config{Store: same, Logger: iterlog.Nop()}}
	sctx, _ := pickedUp(t, rs, msg)
	sctx = store.WithIdentity(sctx, msg.TenantID, msg.OwnerID)
	bound, _, err := store.ObserveRun(sctx, same, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := same.AppendEvent(bound, id, store.Event{Type: store.EventRunBankAttempt, Data: map[string]any{"ref": "refs/picked/attempt", "head": "p1cked"}}); err != nil {
		t.Fatal(err)
	}
	if found, err := rs.findBankedChain(sctx, id); err != nil || found.Ref != "refs/picked/attempt" {
		t.Fatalf("control: findBankedChain on the picked birth = (%+v, %v), want its parked chain", found, err)
	}
}

// TestAResumeWhoseRunWasBornAgainStopsAtItsWorkspace: a resume's workspace
// looks for the chain its earlier attempt banked on the run its delivery
// picked up. A run born again under its ID since stops the preparation with
// the refusal, its clone removed, instead of handing the engine a workspace
// prepared for the successor.
func TestAResumeWhoseRunWasBornAgainStopsAtItsWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	r, workDir := forgeRunner(t)
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	gitOut(t, tmp, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	seed := filepath.Join(tmp, "seed")
	gitOut(t, tmp, "clone", "--quiet", origin, seed)
	gitOut(t, seed, "config", "user.email", "t@test.invalid")
	gitOut(t, seed, "config", "user.name", "t")
	gitOut(t, seed, "commit", "--quiet", "--allow-empty", "-m", "baseline")
	gitOut(t, seed, "push", "--quiet", "origin", "HEAD:main")
	const repoURL = "https://127.0.0.1/o/r.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+origin+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	const id = "run-workspace-reborn"
	st := pickupRun(t, id, store.RunStatusRunning, store.HistoricalRunData)
	r.cfg.Store = st
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", RepoURL: repoURL, RepoSHA: "main"}
	ctx, _ := pickedUp(t, r, msg)
	msg.Resume = &queue.ResumeSpec{}
	ctx = secrets.WithCredentials(store.WithIdentity(ctx, msg.TenantID, msg.OwnerID), secrets.Credentials{
		Generic: map[string]string{"forge_token": cloneCredTestToken},
	})
	bornAgain(t, st, id)
	dir, _, err := r.prepareRepoWorkspace(ctx, cloneCredWorkflow(), msg)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) || !stoppedAttempt(err) || dir != "" {
		t.Fatalf("prepareRepoWorkspace of a resume whose run was born again = (%q, %v), want ErrRunDataIdentityChanged, a stopped attempt", dir, err)
	}
	if _, serr := os.Stat(filepath.Join(workDir, "repos", id)); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("the refused preparation left its clone behind: %v", serr)
	}
}

// rebirthOnUpload is a filesystem store whose run is born again under its ID
// when the runner uploads the run's files: after the engine's last write,
// before the delivery's post-engine steps.
type rebirthOnUpload struct {
	*store.FilesystemRunStore
	t         *testing.T
	successor []byte
	events    int
}

func (s *rebirthOnUpload) UploadRunFiles(_ context.Context, id string) (int, error) {
	if s.successor == nil {
		bornAgain(s.t, s.FilesystemRunStore, id)
		s.successor = readRunJSON(s.t, s.FilesystemRunStore, id)
		s.events = successorEvents(s.t, s.FilesystemRunStore, id)
	}
	return 0, nil
}

// TestProcessOne_aRunBornAgainAfterItsEngineReturnedIsLeftToTheSuccessor
// drives a real delivery whose run is born again under its ID once its engine
// has returned. The delivery reads the run once more, under the binding its
// pickup observed, before any post-engine step: it is acked as
// incarnation_changed — no outcome announced, nothing written on the
// successor, never handed back to the queue.
func TestProcessOne_aRunBornAgainAfterItsEngineReturnedIsLeftToTheSuccessor(t *testing.T) {
	uri := schemaRolloutNATSURI(t)
	conn, _ := schemaRolloutConn(t, uri)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	runID := fmt.Sprintf("run-reborn-after-engine-%d", time.Now().UnixNano())
	created, err := store.CreateRunWithValueFormat(ctx, fs, store.RunCreateSpec{ID: runID, WorkflowName: "main", Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	st := &rebirthOnUpload{FilesystemRunStore: fs, t: t}
	bus := &admissionOutcomeBus{Bus: eventbus.NewInProcBus(iterlog.Nop())}
	r := &Runner{cfg: Config{NATS: conn, Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop(), Events: bus}}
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
		t.Fatal("fixture: the delivery never uploaded the run's files, so no successor was born after its engine returned")
	}
	if n := bus.published.Load(); n != 0 {
		t.Fatalf("the delivery of birth %s announced %d outcome(s) of the run its ID now names, the successor's", created.BirthID, n)
	}
	if after := readRunJSON(t, fs, runID); !bytes.Equal(st.successor, after) {
		t.Fatalf("the delivery of birth %s wrote on its successor after its engine returned:\nborn  %s\nafter %s", created.BirthID, st.successor, after)
	}
	if again := successorEvents(t, fs, runID); again != st.events {
		t.Fatalf("the delivery of birth %s appended %d event(s) to its successor's timeline after its engine returned", created.BirthID, again-st.events)
	}
	if again := fetchOrNil(t, cons, 3*time.Second); again != nil {
		t.Fatalf("the delivery was handed back (delivery %d): a run born again under its ID drops it", again.NumDelivered())
	}
}
