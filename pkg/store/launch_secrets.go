package store

import (
	"os"
	"strings"
)

// The launch vars a server mints for one run's forge publish grant: its bearer
// and the endpoints the bearer is presented to.
const (
	ForgePublishURLVar           = "forge_publish_url"
	ForgePublishTokenVar         = "forge_publish_token"
	ForgePRStateURLVar           = "forge_pr_state_url"
	ForgeDeliveryPreflightURLVar = "forge_delivery_preflight_url"
	ForgeDispatchURLVar          = "forge_dispatch_url"
	// ForgeSecurityAlertsURLVar / ForgeDismissAlertsURLVar are the
	// security-alert read and dismiss endpoints, minted only for a grant
	// carrying the matching capability (the security_alerts scope).
	ForgeSecurityAlertsURLVar = "forge_security_alerts_url"
	ForgeDismissAlertsURLVar  = "forge_dismiss_alerts_url"
	// ForgeReviewLaunchURLVar is the review-launch endpoint, minted only for
	// a grant carrying the review_launch capability (forge.review_bots).
	ForgeReviewLaunchURLVar = "forge_review_launch_url"
)

// ServerMintedLaunchVars are the launch vars a server mints for one run: the
// forge publish grant's bearer and the endpoints it is presented to. The
// runner, a resume, a fork and the grant's own lifecycle read them from the run
// record. Every write path a client drives drops all of them
// (DropServerMintedVars): the server binds the bearer to its endpoints, and a
// client able to set an endpoint while the run keeps its bearer would point a
// live grant at a host of its choosing.
var ServerMintedLaunchVars = [...]string{ForgePublishURLVar, ForgePublishTokenVar, ForgePRStateURLVar, ForgeDeliveryPreflightURLVar, ForgeDispatchURLVar, ForgeSecurityAlertsURLVar, ForgeDismissAlertsURLVar, ForgeReviewLaunchURLVar}

// GateAdvisoryBotVar is the launch var the server stamps "true" on a
// PR-targeted launch of a bot that declares no `statuses` token scope: the
// merge-gate claim and repair machinery reads it to leave such a run out of
// the repo's gate.
const GateAdvisoryBotVar = "gate_advisory_bot"

// ServerStampedLaunchVars are launch vars the server writes at launch that no
// workflow declares. They are facts about the launch for the server's own
// readers, never secrets: no read surface masks them and no egress guard
// scopes them. A strict launch check classifies them as injected rather than
// refusing them as inputs naming no var of the workflow.
var ServerStampedLaunchVars = [...]string{GateAdvisoryBotVar}

// ServerMintedEndpointVars are the ServerMintedLaunchVars that name an
// endpoint the bearer is presented to — every one but the bearer itself. The
// run's secret guard scopes the bearer to their hosts, so an endpoint missing
// here would be one the egress gate refuses the grant toward.
var ServerMintedEndpointVars = [...]string{ForgePublishURLVar, ForgePRStateURLVar, ForgeDeliveryPreflightURLVar, ForgeDispatchURLVar, ForgeSecurityAlertsURLVar, ForgeDismissAlertsURLVar, ForgeReviewLaunchURLVar}

// ServerMintedSecretVars are the ServerMintedLaunchVars that are credentials.
// Every read surface that hands a run's inputs out masks them
// (RedactLaunchVars), and the run's secret guard redacts their values from its
// sinks.
var ServerMintedSecretVars = []string{ForgePublishTokenVar}

// RedactedLaunchVar is what a read surface shows in place of a server-minted
// secret var: it says a grant was minted without handing it out.
const RedactedLaunchVar = "[redacted]"

// mintedSecretEnvPrefix prefixes the environment name a server-minted secret
// var travels under to a child process. It reads as a credential
// (IsSecretEnvName: SECRET anywhere), so the engine redacts the name's value
// from its sinks and the platform refuses it as a settable bot var.
const mintedSecretEnvPrefix = "ITERION_LAUNCH_SECRET_"

// ServerMintedSecretEnvName is the environment name under which a
// server-minted secret var reaches a child process iterion spawns, instead of
// its argv: a command line is readable by any co-resident process through
// /proc/<pid>/cmdline for the whole life of the process, while an environment
// is readable by the owning user and root only.
func ServerMintedSecretEnvName(name string) string {
	return mintedSecretEnvPrefix + strings.ToUpper(name)
}

// ServerMintedSecretEnv splits vars for a child process iterion spawns: the
// vars that ride its command line, and the "NAME=value" environment entries
// carrying the server-minted secrets that must not. ONE decision answers both
// halves, so no var can end up on neither channel or on both.
//
// A var with no value is not a credential — it is a caller withdrawing one, as
// DropServerMintedVars reads it — so it stays on the argv the child reads its
// var set from, where it says exactly that.
func ServerMintedSecretEnv(vars map[string]string) (argv map[string]string, env []string) {
	for name, v := range vars {
		if IsServerMintedSecretVar(name) && mintedSecretValue(v) {
			env = append(env, ServerMintedSecretEnvName(name)+"="+v)
			continue
		}
		if argv == nil {
			argv = make(map[string]string, len(vars))
		}
		argv[name] = v
	}
	return argv, env
}

// TakeServerMintedSecretVarsFromEnv returns the server-minted secret vars the
// spawning process passed through the environment and REMOVES them from it:
// the launch is their only reader, and a value left in the environment is
// inherited by every tool process the run goes on to spawn. Call it once, at
// the launch boundary, before the first node runs.
//
// The unset is about the CHILDREN: this process's own /proc/<pid>/environ
// keeps the initial environment for its whole life, readable by the owning
// user and by root. That residue is the exposure this carriage accepts in
// exchange for keeping the grant out of a command line, which any co-resident
// process reads.
func TakeServerMintedSecretVarsFromEnv() map[string]string {
	var out map[string]string
	for _, name := range ServerMintedSecretVars {
		envName := ServerMintedSecretEnvName(name)
		v, ok := os.LookupEnv(envName)
		if !ok {
			continue
		}
		// Unset whatever was passed, value or not: a name the parent set is
		// a name no tool process may inherit.
		_ = os.Unsetenv(envName)
		if !mintedSecretValue(v) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(ServerMintedSecretVars))
		}
		out[name] = v
	}
	return out
}

// recordedMintedLaunchVar is the value a run's record holds under a
// server-minted launch var name, and whether it is one to replay: a blank (a
// withdrawn grant, or a value that is no string, which reads as one here) and
// the read surfaces' mask are not.
func recordedMintedLaunchVar(r *Run, name string) (string, bool) {
	v, _ := r.Inputs[name].(string)
	if strings.TrimSpace(v) == "" || v == RedactedLaunchVar {
		return "", false
	}
	return v, true
}

// MintedLaunchVarsOfRun returns the server-minted launch vars a run's record
// holds, as the strings an executor's launch vars take: the bearer and the
// endpoints it is presented to.
//
// A resume hands its executor no launch vars: the runner builds them from a
// message that carries none, and the CLI and the run service pass none. The
// engine re-resolves the run's other inputs from the record, but a minted one
// reaches a tool process only through the executor's own vars — the guard
// serves the bearer to an authored command from there, and scopes it to the
// endpoints named beside it. A resumed run that reads them nowhere else
// cannot post its gate status: built with no launch var, the executor's guard
// holds no bearer to serve, and a seeded one it inlines on a tool process's
// command line.
//
// Only the record handed in is read. A caller that already holds launch vars
// replays them through ReplayMintedLaunchVars, which keeps its own.
func MintedLaunchVarsOfRun(r *Run) map[string]string {
	if r == nil {
		return nil
	}
	var out map[string]string
	for _, name := range ServerMintedLaunchVars {
		v, ok := recordedMintedLaunchVar(r, name)
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(ServerMintedLaunchVars))
		}
		out[name] = v
	}
	return out
}

// ReplayMintedLaunchVars returns the executor's launch vars holding every
// server-minted launch var of the run's record. One the vars already carry
// stays as it is: a launch message is the authority over its own vars, and the
// resume of a launch delivery keeps what that delivery says. vars is never
// mutated — the result is a new map when anything is added, vars itself
// otherwise.
func ReplayMintedLaunchVars(vars map[string]string, r *Run) map[string]string {
	var out map[string]string
	for name, v := range MintedLaunchVarsOfRun(r) {
		if _, carries := vars[name]; carries {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(vars)+len(ServerMintedLaunchVars))
			for k, existing := range vars {
				out[k] = existing
			}
		}
		out[name] = v
	}
	if out == nil {
		return vars
	}
	return out
}

// IsServerMintedSecretVar reports whether name is one of ServerMintedSecretVars.
func IsServerMintedSecretVar(name string) bool {
	for _, n := range ServerMintedSecretVars {
		if n == name {
			return true
		}
	}
	return false
}

func isServerMintedLaunchVar(name string) bool {
	for _, n := range ServerMintedLaunchVars {
		if n == name {
			return true
		}
	}
	return false
}

// mintedSecretValue reports whether v is a value a mask stands for: a var
// declared with an empty default carries no grant, and masking it would say
// one was minted.
func mintedSecretValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(t) != ""
	default:
		return true
	}
}

// HasServerMintedSecret reports whether vars holds a server-minted secret var
// with a value.
func HasServerMintedSecret[V any](vars map[string]V) bool {
	for k, v := range vars {
		if IsServerMintedSecretVar(k) && mintedSecretValue(v) {
			return true
		}
	}
	return false
}

// RedactLaunchVars returns vars with every server-minted secret var that holds
// a value masked: a copy when one is present, vars itself otherwise. vars is
// never mutated — the caller's map may be the run record's own.
func RedactLaunchVars(vars map[string]any) map[string]any {
	if !HasServerMintedSecret(vars) {
		return vars
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		if IsServerMintedSecretVar(k) && mintedSecretValue(v) {
			v = RedactedLaunchVar
		}
		out[k] = v
	}
	return out
}

// RedactLaunchStringVars is RedactLaunchVars for a STRING-valued var map — a
// board card's bot args, a tracker's vars: a copy with every server-minted
// secret var that holds a value masked, or vars itself when it holds none.
// vars is never mutated — the caller's map may be the stored record's own.
//
// Separate from RedactLaunchVars rather than generic over the value type: the
// mask IS a string, so a map[string]V could not receive it.
func RedactLaunchStringVars(vars map[string]string) map[string]string {
	if !HasServerMintedSecret(vars) {
		return vars
	}
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		if IsServerMintedSecretVar(k) && mintedSecretValue(v) {
			v = RedactedLaunchVar
		}
		out[k] = v
	}
	return out
}

// DropServerMintedVars returns vars without any VALUE sent under one of
// ServerMintedLaunchVars — a copy when one was present, vars itself
// otherwise. For the write paths a client drives (fork inputs, board-card bot
// args): the server mints these, and whatever a client sends under their
// names — the mask it was shown, a stale token, an endpoint of its own — is
// not them.
//
// An EMPTY value is kept: it grants nothing and names nowhere, so the only
// thing it can do is withdraw. A fork launched with forge_publish_token: ""
// is the operator asking for a child that does not publish, and dropping it
// would hand that child its parent's live grant instead — overriding an
// explicit choice with the opposite one.
func DropServerMintedVars[V any](vars map[string]V) map[string]V {
	drop := func(k string, v V) bool { return isServerMintedLaunchVar(k) && mintedSecretValue(any(v)) }
	present := false
	for k, v := range vars {
		if drop(k, v) {
			present = true
			break
		}
	}
	if !present {
		return vars
	}
	out := make(map[string]V, len(vars))
	for k, v := range vars {
		if !drop(k, v) {
			out[k] = v
		}
	}
	return out
}

// RedactCheckpoint masks server-minted vars and removes approval authority
// from read surfaces without mutating the engine's resume state.
func RedactCheckpoint(cp *Checkpoint) *Checkpoint {
	if cp == nil || (len(cp.BackendPermissionInput) == 0 && !HasServerMintedSecret(cp.Vars)) {
		return cp
	}
	out := *cp
	out.Vars = RedactLaunchVars(cp.Vars)
	out.BackendPermissionInput = nil
	return &out
}

// RedactRunForOutput is r for a surface that prints the whole record (a CLI
// dump): a shallow copy with its inputs and checkpoint vars masked, or r
// itself when neither holds a server-minted secret var. r is never mutated.
func RedactRunForOutput(r *Run) *Run {
	if r == nil {
		return nil
	}
	checkpoint := RedactCheckpoint(r.Checkpoint)
	if r.ToolApprovalClaim == nil && checkpoint == r.Checkpoint && !HasServerMintedSecret(r.Inputs) {
		return r
	}
	out := *r
	out.Inputs = RedactLaunchVars(r.Inputs)
	out.Checkpoint = checkpoint
	out.ToolApprovalClaim = nil
	return &out
}
