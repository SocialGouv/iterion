package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// A grant's read-modify-write is optimistic (WATCH/EXEC): a rival write
// between the read and the commit makes the attempt fail, and the update
// reads again. A burst of rival writes on one grant (concurrent dismissals
// or launches of one run) must not turn a claim or a release into an error:
// the update outlasts it, within the store's deadline (#4007).
//
// Mutation witnessed: the attempt budget back to 3 → red.
func TestValkeyGrantUpdate_OutlastsABurstOfRivalWrites(t *testing.T) {
	_, rdb := newTestRedis(t)
	st := newValkeyForgePublishTokenStore(rdb, nil)
	if err := st.Register("tok", ForgePublishGrant{TeamID: "t1", Repo: "acme/widgets", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	key := forgePublishTokenKeys("tok")[0]
	rivals := 0
	found, err := st.update("tok", func(g *ForgePublishGrant) {
		// Inside the transaction, after its read: a rival write on the
		// watched key, the first 7 times, fails each of those commits.
		if rivals < 7 {
			rivals++
			if err := rdb.Append(context.Background(), key, " ").Err(); err != nil {
				t.Fatal(err)
			}
		}
		g.ReviewLaunches = append(g.ReviewLaunches, grantReviewLaunch{PR: 1, HeadSHA: reviewHead, Bot: "b", RunID: "r"})
	})
	if err != nil || !found {
		t.Fatalf("update under %d rival writes = (%v, %v), want it to land", rivals, found, err)
	}
	if g, _ := st.lookup("tok"); len(g.ReviewLaunches) != 1 {
		t.Fatalf("grant after the update = %+v, want exactly one claim", g.ReviewLaunches)
	}
}

// Contention that never stops still ends, with an error, inside the store's
// deadline: the retry is bounded.
func TestValkeyGrantUpdate_EndlessContentionEndsInAnError(t *testing.T) {
	_, rdb := newTestRedis(t)
	st := newValkeyForgePublishTokenStore(rdb, nil)
	if err := st.Register("tok", ForgePublishGrant{TeamID: "t1", Repo: "acme/widgets", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	key := forgePublishTokenKeys("tok")[0]
	start := time.Now()
	_, err := st.update("tok", func(*ForgePublishGrant) {
		_ = rdb.Append(context.Background(), key, " ").Err()
	})
	if err == nil {
		t.Fatal("an update contended on every attempt reported success")
	}
	if d := time.Since(start); d > valkeyOpTimeout+time.Second {
		t.Fatalf("the contended update took %s, past the store's deadline %s", d, valkeyOpTimeout)
	}
}

// releaseFailingStore fails every grant update that would drop a claim (an
// alert dismissal or a review launch): a release lost to the store, without
// having to stage the contention that loses it.
type releaseFailingStore struct{ ForgePublishTokenStore }

func (s releaseFailingStore) update(token string, fn func(*ForgePublishGrant)) (bool, error) {
	if g, ok := s.ForgePublishTokenStore.lookup(token); ok {
		probe := g
		probe.AlertDismissals = slices.Clone(g.AlertDismissals)
		probe.ReviewLaunches = slices.Clone(g.ReviewLaunches)
		fn(&probe)
		if len(probe.AlertDismissals) < len(g.AlertDismissals) || len(probe.ReviewLaunches) < len(g.ReviewLaunches) {
			return true, errors.New("grant store unavailable")
		}
	}
	return s.ForgePublishTokenStore.update(token, fn)
}

// A refusal whose claim could not be released says so: the item then answers
// repeat through this grant, so a retriable code would mislead the bot.
//
// Mutation witnessed: the release error ignored in dismissOneAlert's refuse
// → red.
func TestSecurityAlerts_AnUnreleasedClaimIsNamed(t *testing.T) {
	w, tok := enforced(t, nil)
	w.s.forgePublishTokens = releaseFailingStore{w.s.forgePublishTokens}
	item := dismissAlertItem{Source: "code_scanning", Number: 4, Reason: "false positive", ExpectedSeverity: "low"}
	_, out, raw := w.dismiss(t, tok, "run-1", item)
	if len(out.Results) != 1 || out.Results[0].Code != dismissItemClaimUnreleased || !strings.Contains(out.Results[0].Reason, dismissItemSeverityChanged) {
		t.Fatalf("refusal with a lost release = %s, want %s naming %s", raw, dismissItemClaimUnreleased, dismissItemSeverityChanged)
	}
	item.ExpectedSeverity = "medium"
	if _, out, raw := w.dismiss(t, tok, "run-1", item); len(out.Results) != 1 || out.Results[0].Code != dismissItemRepeat {
		t.Fatalf("retry after a lost release = %s, want %s, as the first answer said", raw, dismissItemRepeat)
	}
}

// The same on the review launch: a launch that started nothing but whose
// claim could not be released answers review_launch_claim_unreleased.
//
// Mutation witnessed: the release error ignored on the not-started branch →
// red.
func TestReviewLaunch_AnUnreleasedClaimIsNamed(t *testing.T) {
	w := newReviewWorld(t)
	w.s.forgePublishTokens = releaseFailingStore{w.s.forgePublishTokens}
	w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		return "", errors.New("launch refused by the run service")
	}
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusServiceUnavailable || out.Code != reviewLaunchUnreleased {
		t.Fatalf("not-started launch with a lost release = %d %s, want 503 %s", code, raw, reviewLaunchUnreleased)
	}
}
