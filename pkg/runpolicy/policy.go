// Package runpolicy is the run policy: how a run behaves while it executes,
// set per level of the configuration cascade (platform, org, team, bot) and
// resolved once per run at its launch (ADR-183).
//
// Its one field today is the warm window of a pause at a human gate: how long
// the runner keeps the run's sandbox and slot up, so an answer continues the
// run in place, before it parks the run as a cold pause.
package runpolicy

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

// DefaultHumanPauseWarm is the warm window of a pause at a human gate when no
// level sets one.
const DefaultHumanPauseWarm = 15 * time.Minute

// FieldHumanPauseWarm names the field in a resolution's sources.
const FieldHumanPauseWarm = "human_pause_warm"

// The levels, nearest first. SourceDefault answers a field no level set.
const (
	SourceBot      = "bot"
	SourceTeam     = "team"
	SourceOrg      = "org"
	SourcePlatform = "platform"
	SourceDefault  = "default"
)

// Policy is one level's run policy. A nil field inherits from the level
// above; a set field answers for every level below, a zero window included.
type Policy struct {
	// HumanPauseWarm is a Go duration ("15m", "90s"). "0s" parks a human-gate
	// pause at once, as before the warm window existed.
	HumanPauseWarm *string `json:"human_pause_warm,omitempty" bson:"human_pause_warm,omitempty"`
}

// ErrInvalid marks a policy refused before it is stored.
var ErrInvalid = errors.New("invalid run policy")

// Validate refuses a policy whose fields would not resolve: a window that does
// not parse, or a negative one. No upper bound: the eviction keeps a long
// window from starving launches (ADR-183 point 4).
func (p *Policy) Validate() error {
	if p == nil || p.HumanPauseWarm == nil {
		return nil
	}
	if _, err := parseWindow(*p.HumanPauseWarm); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrInvalid, FieldHumanPauseWarm, err)
	}
	return nil
}

func parseWindow(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	return d, nil
}

// Level is one level's stored policy, as the fold reads it. Policy is nil
// when the level stores none.
type Level struct {
	Source string
	Policy *Policy
}

// Resolved is a run's effective policy, with the level that won each field.
type Resolved struct {
	HumanPauseWarm time.Duration
	Sources        map[string]string
}

// Resolve folds the levels, nearest first: per field, the first level that
// sets it answers. A stored value that does not parse is an error naming its
// level — the routes validate on write, so only a hand-edited record or a
// rolling deploy reaches it, and a run must not be launched on a guess.
func Resolve(levels ...Level) (Resolved, error) {
	out := Resolved{HumanPauseWarm: DefaultHumanPauseWarm, Sources: map[string]string{FieldHumanPauseWarm: SourceDefault}}
	for _, l := range levels {
		if l.Policy == nil || l.Policy.HumanPauseWarm == nil {
			continue
		}
		d, err := parseWindow(*l.Policy.HumanPauseWarm)
		if err != nil {
			return Resolved{}, fmt.Errorf("run policy: %s level: %s: %w", l.Source, FieldHumanPauseWarm, err)
		}
		out.HumanPauseWarm = d
		out.Sources[FieldHumanPauseWarm] = l.Source
		break
	}
	return out, nil
}

// Snapshot is the resolution as the run document carries it.
func (r Resolved) Snapshot() *store.RunPolicySnapshot {
	sources := make(map[string]string, len(r.Sources))
	for k, v := range r.Sources {
		sources[k] = v
	}
	return &store.RunPolicySnapshot{HumanPauseWarm: r.HumanPauseWarm.String(), Sources: sources}
}

// Scope ids of the stored levels: one document per level in the run-policy
// collection, the credential-pool attachment's composite-id shape.
const ScopePlatform = "platform"

func OrgScopeID(orgID string) string       { return "org:" + orgID }
func TeamScopeID(teamID string) string     { return "team:" + teamID }
func BotScopeID(teamID, bot string) string { return "bot:" + teamID + "/" + bot }

// SourceUnavailable marks a field whose levels could not be read at launch.
const SourceUnavailable = "unavailable"

// Unavailable is the snapshot of a run whose levels could not be read: its
// human-gate pauses park at once, the behaviour that holds nothing on a
// guess, and the run document says why its window is zero.
func Unavailable() *store.RunPolicySnapshot {
	return &store.RunPolicySnapshot{HumanPauseWarm: time.Duration(0).String(), Sources: map[string]string{FieldHumanPauseWarm: SourceUnavailable}}
}
