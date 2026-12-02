package runpolicy

import (
	"errors"
	"testing"
	"time"
)

func ptr(s string) *string { return &s }

func TestResolveTheNearestLevelThatSetsTheWindowWins(t *testing.T) {
	bot := Level{Source: SourceBot, Policy: &Policy{}}
	team := Level{Source: SourceTeam, Policy: &Policy{HumanPauseWarm: ptr("0s")}}
	org := Level{Source: SourceOrg, Policy: &Policy{HumanPauseWarm: ptr("30m")}}
	platform := Level{Source: SourcePlatform, Policy: &Policy{HumanPauseWarm: ptr("5m")}}

	for _, c := range []struct {
		name   string
		levels []Level
		want   time.Duration
		source string
	}{
		{"nothing set falls to the default", nil, DefaultHumanPauseWarm, SourceDefault},
		{"an empty bot level inherits; a zero team window is an answer", []Level{bot, team, org, platform}, 0, SourceTeam},
		{"org over platform", []Level{bot, {Source: SourceTeam}, org, platform}, 30 * time.Minute, SourceOrg},
		{"platform alone", []Level{platform}, 5 * time.Minute, SourcePlatform},
	} {
		got, err := Resolve(c.levels...)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.HumanPauseWarm != c.want || got.Sources[FieldHumanPauseWarm] != c.source {
			t.Errorf("%s: got %s from %q, want %s from %q", c.name, got.HumanPauseWarm, got.Sources[FieldHumanPauseWarm], c.want, c.source)
		}
		snap := got.Snapshot()
		if d, err := time.ParseDuration(snap.HumanPauseWarm); err != nil || d != c.want || snap.Sources[FieldHumanPauseWarm] != c.source {
			t.Errorf("%s: snapshot %+v does not carry the resolution", c.name, snap)
		}
	}
}

func TestResolveRefusesAStoredWindowThatDoesNotParse(t *testing.T) {
	_, err := Resolve(Level{Source: SourceOrg, Policy: &Policy{HumanPauseWarm: ptr("a while")}})
	if err == nil {
		t.Fatal("a garbage window resolved")
	}
	if _, err := Resolve(Level{Source: SourceTeam, Policy: &Policy{HumanPauseWarm: ptr("-5m")}}); err == nil {
		t.Fatal("a negative window resolved")
	}
}

func TestValidate(t *testing.T) {
	for _, ok := range []*Policy{nil, {}, {HumanPauseWarm: ptr("0s")}, {HumanPauseWarm: ptr("15m")}, {HumanPauseWarm: ptr("24h")}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v refused: %v", ok, err)
		}
	}
	for _, bad := range []*Policy{{HumanPauseWarm: ptr("")}, {HumanPauseWarm: ptr("soon")}, {HumanPauseWarm: ptr("-1s")}} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted: %v", bad, err)
		}
	}
}
