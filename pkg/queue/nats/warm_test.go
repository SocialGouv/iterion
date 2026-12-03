package nats

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The warm subject (ADR-183): a request no runner holds answers "no holder"
// at once — the server's cue to resume cold; the holder may reply after its
// handler returned (once the run is claimed); a command stamped for another
// tenant or pool never reaches the handler, and is refused; a holder that
// does not answer in time is a timeout, not a hang.
func TestWarmCommandRoundTripAndAdmittedIdentity(t *testing.T) {
	conn := commandConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	runID := fmt.Sprintf("run-warm-%d", time.Now().UnixNano())
	honest := store.LeaseIdentity{TenantID: "team-a", Pool: "pool-a"}
	answer := queue.WarmCommand{Kind: queue.WarmAnswer, Answers: map[string]any{"ok": true}, ExpectedCASVersion: 7, ReceiptID: "r-1"}

	if _, err := conn.WarmRun(ctx, runID, answer, honest, 2*time.Second); !errors.Is(err, ErrWarmNoHolder) {
		t.Fatalf("no holder: %v, want ErrWarmNoHolder", err)
	}

	handled := make(chan queue.WarmCommand, 4)
	silent := make(chan func(queue.WarmReply), 1)
	unsubscribe, err := conn.SubscribeWarm(ctx, runID, honest, func(cmd queue.WarmCommand, reply func(queue.WarmReply)) {
		handled <- cmd
		if cmd.Kind == queue.WarmPark {
			silent <- reply // never answered: the caller times out
			return
		}
		go func() {
			time.Sleep(50 * time.Millisecond)
			reply(queue.WarmReply{Outcome: queue.WarmContinued})
		}()
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer unsubscribe()

	got, err := conn.WarmRun(ctx, runID, answer, honest, 5*time.Second)
	if err != nil || got.Outcome != queue.WarmContinued {
		t.Fatalf("honest answer: %+v %v, want continued", got, err)
	}
	select {
	case cmd := <-handled:
		if cmd.Kind != queue.WarmAnswer || cmd.ExpectedCASVersion != 7 || cmd.ReceiptID != "r-1" || cmd.Answers["ok"] != true {
			t.Fatalf("handler got %+v, want the answer as sent", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the honest answer never reached the handler")
	}

	for _, foreign := range []store.LeaseIdentity{{TenantID: "team-b", Pool: "pool-a"}, {TenantID: "team-a", Pool: "pool-b"}, {}} {
		got, err := conn.WarmRun(ctx, runID, answer, foreign, 5*time.Second)
		if err != nil || got.Outcome != queue.WarmRefused {
			t.Fatalf("foreign %+v: %+v %v, want refused", foreign, got, err)
		}
	}
	select {
	case cmd := <-handled:
		t.Fatalf("a foreign or unstamped command reached the handler: %+v", cmd)
	case <-time.After(300 * time.Millisecond):
	}

	if _, err := conn.WarmRun(ctx, runID, queue.WarmCommand{Kind: queue.WarmPark}, honest, 300*time.Millisecond); !errors.Is(err, ErrWarmTimeout) {
		t.Fatalf("silent holder: %v, want ErrWarmTimeout", err)
	}

	unsubscribe()
	if _, err := conn.WarmRun(ctx, runID, answer, honest, 2*time.Second); !errors.Is(err, ErrWarmNoHolder) {
		t.Fatalf("after unsubscribe: %v, want ErrWarmNoHolder", err)
	}
}
