package cloudpublisher

import (
	"context"
	"errors"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/usagecap"
)

// unreadBudgetFloor is the production resolver at a replica's cold start
// whose first read of the budget-floor policy fails: it serves nil and
// reports that no read has landed.
func unreadBudgetFloor() *platformcfg.Resolver[budgetfloor.Policy] {
	return platformcfg.NewResolverFunc(func(context.Context) (*budgetfloor.Policy, error) {
		return nil, errors.New("settings store down")
	}, nil)
}

// budgetFloorReadCount is the launch gate's budget_floor_read arm on p's
// registry: the walk counts on the arm the gate's alert already reads.
func budgetFloorReadCount(t *testing.T, p *Publisher) float64 {
	t.Helper()
	var m dto.Metric
	if err := p.metrics.LaunchGateFailOpenTotal.WithLabelValues("budget_floor_read").Write(&m); err != nil {
		t.Fatalf("read the budget_floor_read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// meteredTeamKeyPublisher holds ONE team-tier Anthropic key with one
// five-hour reading, an operator cap on that window, and floor as its
// budget-floor source.
func meteredTeamKeyPublisher(t *testing.T, floor BudgetFloorSource, fiveHour usagecap.WindowPolicy, reading usagecap.Reading) *Publisher {
	t.Helper()
	p, _ := llmFallbackPublisher(t, nil)
	seedKeyFP(t, p.apiKeys, p.sealer, "team1", secrets.ProviderAnthropic, "sk-ant-team", "fp-ant-team")
	key := usagecap.Key(usageBackendForProvider(secrets.ProviderAnthropic), usagecap.TenantScope("team1"), "fp-ant-team")
	if err := p.usageCaps.Record(context.Background(), key, reading); err != nil {
		t.Fatalf("record the reading: %v", err)
	}
	p.capPolicy = usagecap.StaticPolicy{FiveHour: fiveHour}
	p.budgetFloor = floor
	p.metrics = metrics.New()
	return p
}

func fiveHourReading(utilization float64, status string) usagecap.Reading {
	now := time.Now()
	return usagecap.Reading{
		Window: usagecap.WindowFiveHour, Status: status,
		Utilization: utilization, ObservedAt: now, ResetsAt: now.Add(2 * time.Hour),
	}
}

// The credential walk applies the budget-floor policy where it judges a
// metered key against caps a reservation could lower; while no read of the
// policy has landed on the replica, that judgment holds nothing back for
// the other workloads, and it is counted on the gate's budget_floor_read
// arm: once per judgment that applies the policy, through the launch, never
// through the preview, which observes. Not counted where the policy cannot
// change the verdict (a provider refusal), where it is known (a landed
// read), or where no cap can block (none armed).
func TestBudgetFloorUnread_TheWalkCountsWhereItAppliesThePolicy(t *testing.T) {
	hard80 := usagecap.WindowPolicy{MaxPercent: 80, Mode: usagecap.ModeHard}
	cases := []struct {
		name     string
		floor    BudgetFloorSource
		fiveHour usagecap.WindowPolicy
		reading  usagecap.Reading
		want     float64
	}{
		{"an unread policy under an armed cap the key is below", unreadBudgetFloor(), hard80, fiveHourReading(0.50, usagecap.StatusAllowed), 1},
		{"an unread policy under an armed cap the key has reached", unreadBudgetFloor(), hard80, fiveHourReading(0.90, usagecap.StatusAllowed), 1},
		{"a key its provider refused", unreadBudgetFloor(), hard80, fiveHourReading(1.00, usagecap.StatusRejected), 0},
		{"a policy whose read has landed", budgetfloor.Static{}, hard80, fiveHourReading(0.50, usagecap.StatusAllowed), 0},
		{"a cap the operator disarmed", unreadBudgetFloor(), usagecap.WindowPolicy{MaxPercent: 80, Mode: usagecap.ModeOff}, fiveHourReading(0.50, usagecap.StatusAllowed), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := meteredTeamKeyPublisher(t, tc.floor, tc.fiveHour, tc.reading)
			// The verdict is not under test, only the count: a refused key
			// leaves the launch with no credential, which is its own story.
			_ = resolvePolicy(t, p, anthropicPinnedBot)
			if got := budgetFloorReadCount(t, p); got != tc.want {
				t.Fatalf("budget_floor_read after one launch = %v, want %v", got, tc.want)
			}
		})
	}
}

// The preview judges the same key through the same policy and counts
// nothing: it observes, and an operator opening it must not page anyone.
func TestBudgetFloorUnread_ThePreviewCountsNothing(t *testing.T) {
	p := meteredTeamKeyPublisher(t, unreadBudgetFloor(), usagecap.WindowPolicy{MaxPercent: 80, Mode: usagecap.ModeHard}, fiveHourReading(0.90, usagecap.StatusAllowed))
	v, err := p.PreviewCredentials(context.Background(), previewSpec("team1", "owner1"), compileTestSource(t, anthropicPinnedBot))
	if err != nil {
		t.Fatalf("PreviewCredentials: %v", err)
	}
	// The lone key is judged blocked by the cap, then restored as the last
	// resort: either state proves the preview applied the cap policy.
	judged := false
	for _, c := range v.Candidates {
		if c.State == "blocked" || c.State == "restored" {
			judged = true
		}
	}
	if !judged {
		t.Fatalf("the preview did not judge the capped key — the fixture does not reach the cap policy: %+v", v.Candidates)
	}
	if got := budgetFloorReadCount(t, p); got != 0 {
		t.Fatalf("budget_floor_read after a preview = %v, want 0", got)
	}
}
