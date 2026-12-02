package store

import (
	"maps"
	"reflect"
	"testing"
)

// grantedRun is a run record as a launch that was minted a forge publish
// grant leaves it: the bearer, the endpoints it is presented to, and two
// inputs of the workflow's own.
func grantedRun(token string) *Run {
	return &Run{Inputs: map[string]any{
		ForgePublishTokenVar:         token,
		ForgePublishURLVar:           "https://iterion.example/api/v1/forge/publish-review",
		ForgePRStateURLVar:           "https://iterion.example/api/v1/forge/pr-state",
		ForgeDeliveryPreflightURLVar: "https://iterion.example/api/v1/forge/delivery-preflight",
		ForgeDispatchURLVar:          "https://iterion.example/api/v1/forge/dispatch",
		ForgeSecurityAlertsURLVar:    "https://iterion.example/api/v1/forge/security-alerts",
		ForgeDismissAlertsURLVar:     "https://iterion.example/api/v1/forge/dismiss-alerts",
		ForgeReviewLaunchURLVar:      "https://iterion.example/api/v1/forge/launch-review",
		"pr_url":                     "https://github.com/org/repo/pull/7",
		"base_ref":                   "main",
	}}
}

// A resume reads the run's forge publish grant from its record: every
// server-minted launch var the record holds, and nothing else — the other
// inputs are the engine's to re-resolve.
func TestMintedLaunchVarsOfRun_ReturnsWhatTheRecordHoldsUnderTheMintedNames(t *testing.T) {
	got := MintedLaunchVarsOfRun(grantedRun("tok-record"))
	want := map[string]string{
		ForgePublishTokenVar:         "tok-record",
		ForgePublishURLVar:           "https://iterion.example/api/v1/forge/publish-review",
		ForgePRStateURLVar:           "https://iterion.example/api/v1/forge/pr-state",
		ForgeDeliveryPreflightURLVar: "https://iterion.example/api/v1/forge/delivery-preflight",
		ForgeDispatchURLVar:          "https://iterion.example/api/v1/forge/dispatch",
		ForgeSecurityAlertsURLVar:    "https://iterion.example/api/v1/forge/security-alerts",
		ForgeDismissAlertsURLVar:     "https://iterion.example/api/v1/forge/dismiss-alerts",
		ForgeReviewLaunchURLVar:      "https://iterion.example/api/v1/forge/launch-review",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("MintedLaunchVarsOfRun = %v, want the record's eight minted launch vars and no other input", got)
	}
}

// A blank (a withdrawn grant), the read surfaces' mask and a value that is no
// string are not a grant to replay.
func TestMintedLaunchVarsOfRun_SkipsWhatIsNotARecordedGrant(t *testing.T) {
	r := grantedRun("tok-record")
	r.Inputs[ForgePublishTokenVar] = RedactedLaunchVar
	r.Inputs[ForgePublishURLVar] = "  "
	r.Inputs[ForgeDispatchURLVar] = 42

	got := MintedLaunchVarsOfRun(r)
	for _, name := range []string{ForgePublishTokenVar, ForgePublishURLVar, ForgeDispatchURLVar} {
		if _, has := got[name]; has {
			t.Errorf("MintedLaunchVarsOfRun returns %s = %q: a mask, a blank or a non-string is not a recorded grant", name, got[name])
		}
	}
	for _, name := range []string{ForgePRStateURLVar, ForgeDeliveryPreflightURLVar} {
		if got[name] == "" {
			t.Errorf("MintedLaunchVarsOfRun drops %s, which the record holds as a real value", name)
		}
	}
}

// No run, or a run whose record holds no grant (a local run, an untrusted
// launch): nothing is replayed, and a nil map says so.
func TestMintedLaunchVarsOfRun_NothingWithoutAGrant(t *testing.T) {
	if got := MintedLaunchVarsOfRun(nil); got != nil {
		t.Fatalf("MintedLaunchVarsOfRun(nil) = %v, want nil", got)
	}
	if got := MintedLaunchVarsOfRun(&Run{Inputs: map[string]any{"pr_url": "https://github.com/org/repo/pull/7"}}); got != nil {
		t.Fatalf("MintedLaunchVarsOfRun(record without a grant) = %v, want nil", got)
	}
}

// A minted var the executor already carries is never rewritten from the
// record: a launch message is the authority over its own vars.
func TestReplayMintedLaunchVars_KeepsWhatTheVarsCarry(t *testing.T) {
	vars := map[string]string{
		ForgePublishTokenVar: "tok-message",
		"pr_url":             "https://github.com/org/repo/pull/8",
	}

	got := ReplayMintedLaunchVars(vars, grantedRun("tok-record"))

	if got[ForgePublishTokenVar] != "tok-message" {
		t.Errorf("the replayed token = %q, want the one the vars carry: a message is the authority over its own grant", got[ForgePublishTokenVar])
	}
	if got["pr_url"] != "https://github.com/org/repo/pull/8" {
		t.Errorf("the replayed pr_url = %q, want the one the vars carry", got["pr_url"])
	}
	if got[ForgePublishURLVar] != "https://iterion.example/api/v1/forge/publish-review" {
		t.Errorf("the replayed %s = %q, want the record's endpoint, which scopes the bearer", ForgePublishURLVar, got[ForgePublishURLVar])
	}
	if len(got) != 1+len(ServerMintedLaunchVars) {
		t.Errorf("the replayed vars hold %d names, want pr_url and the %d minted ones", len(got), len(ServerMintedLaunchVars))
	}
	if _, carries := vars[ForgePublishURLVar]; carries {
		t.Error("ReplayMintedLaunchVars wrote into the caller's vars")
	}
}

// With nothing to add the vars come back as they are: the same map, or nil.
func TestReplayMintedLaunchVars_ReturnsTheVarsThemselvesWhenNothingIsAdded(t *testing.T) {
	vars := MintedLaunchVarsOfRun(grantedRun("tok-record"))

	got := ReplayMintedLaunchVars(vars, grantedRun("tok-record"))
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(vars).Pointer() {
		t.Error("ReplayMintedLaunchVars copies vars that already carry every minted launch var")
	}

	if got := ReplayMintedLaunchVars(nil, &Run{}); got != nil {
		t.Errorf("ReplayMintedLaunchVars(nil, record without a grant) = %v, want nil", got)
	}
	if got := ReplayMintedLaunchVars(nil, nil); got != nil {
		t.Errorf("ReplayMintedLaunchVars(nil, nil) = %v, want nil", got)
	}
}
