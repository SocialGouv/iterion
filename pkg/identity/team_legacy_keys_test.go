package identity

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// A team document written while the team was the org (June 2026) still
// carries the org's budget under monthly_run_quota / monthly_cost_cap_usd.
// It decodes with NO ceiling: the team's ceilings live under their own
// keys, so the stale budget never binds the team. Red when the ceilings
// reuse the legacy keys.
func TestTeam_LegacyOrgBudgetKeysAreNotCeilings(t *testing.T) {
	raw, err := bson.Marshal(bson.M{
		"_id": "t-june", "name": "june", "slug": "june",
		"monthly_run_quota": 50, "monthly_cost_cap_usd": 5.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var team Team
	if err := bson.Unmarshal(raw, &team); err != nil {
		t.Fatal(err)
	}
	if team.MonthlyRunQuota != 0 || team.MonthlyCostCapUSD != 0 {
		t.Fatalf("a June-era team decodes with ceilings %d / $%v, want none", team.MonthlyRunQuota, team.MonthlyCostCapUSD)
	}
	// And a ceiling round-trips under its own keys.
	out, err := bson.Marshal(Team{ID: "t", MonthlyRunQuota: 7, MonthlyCostCapUSD: 2.5})
	if err != nil {
		t.Fatal(err)
	}
	var back Team
	if err := bson.Unmarshal(out, &back); err != nil || back.MonthlyRunQuota != 7 || back.MonthlyCostCapUSD != 2.5 {
		t.Fatalf("round-trip = %+v, %v; want the ceilings 7 / 2.5", back, err)
	}
}
