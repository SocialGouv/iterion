package botsetup

import "testing"

func TestRankOrdersStatesFromBestToWorst(t *testing.T) {
	t.Parallel()
	order := []State{StateOK, StateAttention, StateUnknown, StateMissing}
	for i := 1; i < len(order); i++ {
		if Rank(order[i-1]) >= Rank(order[i]) {
			t.Errorf("Rank(%q)=%d is not below Rank(%q)=%d", order[i-1], Rank(order[i-1]), order[i], Rank(order[i]))
		}
	}
	if Rank(StateNA) != Rank(StateOK) {
		t.Errorf("Rank(n/a)=%d, want Rank(ok)=%d: a step that does not apply never lowers the verdict", Rank(StateNA), Rank(StateOK))
	}
	if Rank("bogus") != Rank(StateUnknown) {
		t.Errorf("Rank(bogus)=%d, want Rank(unknown)=%d: a state outside the vocabulary never reads as healthy", Rank("bogus"), Rank(StateUnknown))
	}
}

func TestFoldTakesTheWorstStateAndCountsTheStepsThatNeedAction(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		states    []State
		overall   State
		attention int
	}{
		{"no step", nil, StateOK, 0},
		{"all ok", []State{StateOK, StateOK}, StateOK, 0},
		{"n/a is ok", []State{StateNA, StateOK, StateNA}, StateOK, 0},
		{"only n/a", []State{StateNA, StateNA}, StateOK, 0},
		{"attention", []State{StateOK, StateAttention, StateNA}, StateAttention, 1},
		{"unknown beats attention", []State{StateAttention, StateUnknown}, StateUnknown, 2},
		{"missing beats unknown", []State{StateUnknown, StateMissing, StateAttention}, StateMissing, 3},
		{"missing first", []State{StateMissing, StateUnknown}, StateMissing, 2},
		{"invalid folds as unknown", []State{StateOK, "bogus"}, StateUnknown, 1},
		{"six steps", []State{StateOK, StateMissing, StateAttention, StateNA, StateOK, StateMissing}, StateMissing, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			overall, attention := Fold(tc.states...)
			if overall != tc.overall || attention != tc.attention {
				t.Errorf("Fold(%v) = (%q, %d), want (%q, %d)", tc.states, overall, attention, tc.overall, tc.attention)
			}
		})
	}
}

func TestSetupFoldReadsTheSixSteps(t *testing.T) {
	t.Parallel()
	s := BotSetup{}
	s.Source.State = StateOK
	s.Repositories.State = StateNA
	s.Triggers.State = StateAttention
	s.Secrets.State = StateMissing
	s.Funding.State = StateOK
	s.FirstRun.State = StateUnknown
	s.Fold()
	if s.Overall != StateMissing || s.AttentionCount != 3 {
		t.Errorf("Setup.Fold = (%q, %d), want (missing, 3)", s.Overall, s.AttentionCount)
	}
}
