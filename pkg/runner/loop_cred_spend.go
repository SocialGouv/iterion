package runner

import (
	"context"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/modelroute"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The per-CREDENTIAL half of an attempt's metering (#641), beside
// recordOrgSpend's per-ORG half.
//
// The org bucket charges RunTotals() to the org whatever tier served the
// run, so it answers "how much did this org consume" and never "what did
// this key cost". Two things make the second question answerable, and both
// are load-bearing:
//
//   - the spend is taken per (backend, model) ROUTE, not as a run total: a
//     run can spend a claude_code forfait on its implementer and a platform
//     codex key on its plan review, and one number belongs to neither;
//   - what a route cannot be attributed to is charged to NOBODY. A route
//     whose provider the run holds no credential for would otherwise land on
//     whichever fingerprint a default precedence picked, which is the
//     misattribution the counter exists to remove.

// recordCredentialSpend charges each of the attempt's routes to the
// credential that served it. Best effort throughout: a missing counter, an
// unattributable route or a store failure leave the observation on the
// floor rather than fail a finished run. Detached context (5s) for the same
// reason recordOrgSpend detaches — a cancelled run still spent.
func (r *Runner) recordCredentialSpend(ctx context.Context, msg *queue.RunMessage, usage *metricsEmitter, at time.Time) {
	if usage == nil {
		return
	}
	routes := usage.RouteTotals()
	if len(routes) == 0 {
		// A run that consumed nothing. Ordinary, and the only decline here
		// that is not worth a line.
		return
	}
	// Past this point the attempt DID spend, so every decline below drops a
	// real observation — and says which one. Silence here is what let a
	// production counter sit frozen on EVERY field, runs and cost included,
	// while runs kept completing: nothing in the counter and nothing in the
	// log, so the meter read as "no spend" rather than "not recorded" (#1087).
	if r.cfg.CredUsage == nil {
		if r.cfg.Logger != nil {
			r.cfg.Logger.Warn("runner: run %s spent on %d route(s) but this runner has no per-credential counter wired — nothing metered per credential",
				msg.RunID, len(routes))
		}
		return
	}
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok {
		if r.cfg.Logger != nil {
			r.cfg.Logger.Warn("runner: run %s spent on %d route(s) but its context carries no credentials — nothing metered per credential",
				msg.RunID, len(routes))
		}
		return
	}
	// Detached from the attempt's cancellation, never from the run its
	// delivery picked up: the repository is read from that incarnation
	// (carryPickedRun), and a run born again under its ID since is
	// attributed to no repository rather than charged to the successor's.
	bg, cancel := context.WithTimeout(carryPickedRun(context.Background(), ctx), spendWriteTimeout)
	defer cancel()
	repoID := r.repoForSpend(bg, msg)
	for route, totals := range routes {
		// An env-funded route drops BEFORE the declined warnings: the
		// deployment's gateway, the pod's env, a host login or a backend's
		// own config books on nobody by design — the route meter
		// (loop_metrics/loop_spend) and the org bucket already carry its
		// spend, and "no credential iterion can name" would be a lie about a
		// route iterion names exactly. Once per route, same as the declines,
		// so an operator sees the shape and only once.
		slot, envFunded := ledgerSlot(creds, route)
		if envFunded {
			if r.cfg.Logger != nil && usage.noteDeclinedRoute(route) {
				r.cfg.Logger.Info("runner: run %s spent %d tokens on %s/%s — env-funded (%s), not metered per credential",
					msg.RunID, totals.tokens(), route.backend, route.model, envFundedChannel(route))
			}
			continue
		}
		if slot == "" {
			// Declined for good: the attempt is over and nothing will name
			// this route's credential later, so the decline is a warning —
			// a debug line is silent on a production runner. Once per route.
			if r.cfg.Logger != nil && usage.noteDeclinedRoute(route) {
				r.cfg.Logger.Warn("runner: run %s spent %d tokens ($%.4f) on %s/%s with no credential iterion can name (wire %q) — not metered per credential",
					msg.RunID, totals.tokens(), totals.costUSD,
					route.backend, route.model, wireForRoute(route.backend, route.model))
			}
			continue
		}
		fp := creds.Fingerprint(slot)
		if fp == "" {
			// A slot with no fingerprint names a SLOT, not an account:
			// counting it would merge every unstamped credential of that
			// provider into one bucket.
			//
			// Declined like its sibling above, and said out loud for the same
			// reason: the drop leaves NOTHING in the counter, so silence here
			// is indistinguishable from a run that spent nothing.
			if r.cfg.Logger != nil && usage.noteDeclinedRoute(route) {
				r.cfg.Logger.Warn("runner: run %s spent %d tokens ($%.4f) on %s/%s but its %s credential carries no fingerprint — not metered per credential",
					msg.RunID, totals.tokens(), totals.costUSD,
					route.backend, route.model, slot)
			}
			continue
		}
		spend := credusage.Spend{
			Key: credusage.Key{
				Fingerprint: fp,
				Provider:    slot,
				Tier:        credentialTier(creds, slot),
				TenantID:    msg.TenantID,
				RepoID:      repoID,
			},
			Nature:          credentialNature(slot),
			Backend:         route.backend,
			CostUSD:         totals.costUSD,
			InputTokens:     totals.inputTokens,
			OutputTokens:    totals.outputTokens,
			AggregateTokens: totals.aggregateTokens,
		}
		if err := r.cfg.CredUsage.AddSpend(bg, at, spend); err != nil && r.cfg.Logger != nil {
			r.cfg.Logger.Warn("runner: credential spend record for %s (run %s): %v", fp, msg.RunID, err)
		}
	}
}

// repoForSpend names the repository this attempt's spend is attributed to,
// or "" when iterion cannot say.
//
// The value is store.Run.ProjectPath — the forge slug the launch surfaces
// already stamp and the studio already groups runs by, not a second identity
// derived here from a clone URL. Read from the run document rather than added
// to the queue message on purpose: the RunMessage schema is the contract
// between a server and runner pods that deploy independently, and widening it
// for an accounting field would couple this to a rollout order for no gain.
//
// Best-effort like everything on this path, and SILENT about a miss: a run
// that legitimately targets no repository is the common case, so a warning
// here would fire on most local and non-webhook runs. An attempt whose repo
// cannot be read meters without one — charged to the credential, attributed
// to nobody — which is the same rule the route attribution follows: never
// guess a subject.
func (r *Runner) repoForSpend(ctx context.Context, msg *queue.RunMessage) string {
	if r.cfg.Store == nil || msg == nil || msg.RunID == "" {
		return ""
	}
	run, err := readRun(store.WithIdentity(ctx, msg.TenantID, msg.OwnerID), r.cfg.Store, msg.RunID)
	if err != nil || run == nil {
		return ""
	}
	return strings.TrimSpace(run.ProjectPath)
}

// credentialNature says what a credential's dollar figure MEANS.
//
// An OAuth slot is a subscription: the provider bills nothing per call, and
// the figure a CLI prints is what those calls WOULD have cost metered. An
// API-key slot is real money on someone's invoice. Same line
// credpool.CredentialSource.Metered() draws for a lent credential, applied
// to the slot shape here so pkg/credusage stays a leaf.
func credentialNature(slot string) credusage.Nature {
	if secrets.OAuthKind(slot).Valid() {
		return credusage.NatureEstimate
	}
	return credusage.NatureMetered
}

// credentialTier names which resolution tier supplied the slot. The tier is
// part of the meter's identity, not a label: a key lent through the pool and
// the same key used by its owner are two different economic facts.
func credentialTier(creds secrets.Credentials, slot string) credusage.Tier {
	switch {
	case creds.IsPoolSourced(slot):
		return credusage.TierPool
	case creds.IsPlatformSourced(slot):
		return credusage.TierPlatform
	case creds.IsOrgSourced(slot):
		return credusage.TierOrg
	default:
		return credusage.TierTeam
	}
}

// gatewayWire is the wire name a gateway-served route reports: not a
// provider credential, an endpoint the deployment's environment serves.
const gatewayWire = "openai_compatible"

// credentialSlotForRoute names the credential slot a (backend, model) route
// spent, or "" when the run holds none for it.
//
// The MODEL names the provider where it carries a prefix, because a route is
// the pair: a claw node can be pointed at any provider the registry knows,
// so the backend alone does not say what was spent. Without a prefix the
// backend's own wire decides — claude_code and claw default to the anthropic
// wire, codex to the openai one. A backend that resolves its credentials
// from its own config (kimi, grok, opencode) names nothing whatever its spec
// says, because iterion did not supply what they spent.
//
// Within a wire the slot follows the backend's own precedence: claude_code's
// is secrets.AnthropicWireSlotOrder, the list anthropicCredEnvForCLI is
// itself written against; claw's anthropic provider spends the Anthropic
// key, then the forfait where its walk under hint spends it
// (model.ClawForfaitServes: not behind a destination other than the real
// Anthropic wire, not under the subscription switch), in process and
// sandboxed alike — past both the pod's env, no slot of the run's — never a
// Moonshot key, and never the run's z.ai key on a claude id: a GLM id is
// z.ai's (below), and any other id the registry resolves past the z.ai key,
// which the crossing hands to a GLM node alone; pi
// on `anthropic/…` or `openai/…` reads only that provider's key, the run's
// default one then one pinned for the route (piRouteEnv) — never a forfait
// nor a facade (its `openai-codex/…` provider, which spends the ChatGPT
// forfait, is no iterion provider id and books on nobody); on the openai
// wire, the API key then the codex forfait — for a claw `openai/…` route,
// the forfait only while the runner lets it serve, then a key pinned for the
// route. Reading it differently here would credit a credential the backend
// did not use.
//
// hint is the route's provider hint where its caller carries one (the
// pre-flight); "" reads the hint-less walk.
func credentialSlotForRoute(creds secrets.Credentials, backend, modelName, hint string) string {
	// A gateway-served route is env-funded: the deployment's
	// OPENAI_COMPATIBLE_* pair, no credential slot — booking it on a held
	// key would charge a credential that never served it.
	if modelroute.Parse(modelName).Gateway() {
		return ""
	}
	switch backend {
	case delegate.BackendKimi, delegate.BackendGrok, delegate.BackendOpenCode:
		return ""
	}
	// A GLM id on the anthropic wire is z.ai's (model.GLMOnAnthropicWire):
	// each of these backends routes it to the z.ai key — the run's default
	// one, or the key a shared tier pinned for it beside a forfait holding
	// the wire. The head of the wire's precedence would be that forfait.
	if routesGLMToZAI(backend) && model.GLMOnAnthropicWire(modelName) {
		return heldForRoute(creds, string(secrets.ProviderZAI))
	}
	wire := wireForRoute(backend, modelName)
	switch wire {
	case anthropicWire:
		switch backend {
		case delegate.BackendClaw:
			// A claw spec NAMES its provider: `anthropic/…` spends an
			// Anthropic key the run holds for that route — its default one,
			// or one a shared tier pinned for it — in process
			// (APIKeyForRoute) and sandboxed (the pinned key crosses for the
			// node that names it) alike.
			if providerFromModel(modelName) == anthropicWire {
				if slot := heldForRoute(creds, string(secrets.ProviderAnthropic)); slot != "" {
					return slot
				}
			}
			if slot := firstHeldSlot(creds, string(secrets.ProviderAnthropic)); slot != "" {
				return slot
			}
			if model.ClawForfaitServes(creds, modelName, hint) {
				return string(secrets.OAuthKindClaudeCode)
			}
			return ""
		case delegate.BackendPi:
			if providerFromModel(modelName) == anthropicWire {
				return heldForRoute(creds, string(secrets.ProviderAnthropic))
			}
		}
		return firstHeldSlot(creds, secrets.AnthropicWireSlotOrder...)
	case openaiWire:
		// A claw `openai/…` spec is the pin, in claw's own order: the run's
		// key, then its ChatGPT forfait while this runner lets it serve
		// (model.OpenAIForfaitServes — the check ResolveWithContext and the
		// sandbox make), then a key a shared tier pinned for the route.
		if backend == delegate.BackendClaw && providerFromModel(modelName) == openaiWire {
			switch {
			case creds.APIKey(secrets.ProviderOpenAI) != "":
				return string(secrets.ProviderOpenAI)
			case model.OpenAIForfaitServes(creds):
				return string(secrets.OAuthKindCodex)
			}
			return heldForRoute(creds, string(secrets.ProviderOpenAI))
		}
		if backend == delegate.BackendPi && providerFromModel(modelName) == openaiWire {
			return heldForRoute(creds, string(secrets.ProviderOpenAI))
		}
		// codex never reads a pinned key.
		return firstHeldSlot(creds,
			string(secrets.ProviderOpenAI),
			string(secrets.OAuthKindCodex),
		)
	case "":
		return ""
	default:
		// A single-shape provider (xai, openrouter, moonshot, …) named by
		// the spec: the slot IS that provider, held for the route — a key
		// a shared tier pinned for it included, since the spec is the pin
		// that spends it — or nobody.
		return heldForRoute(creds, wire)
	}
}

// ledgerSlot names the run slot one route's spend books on, and whether that
// spend is the environment's — a credential the runner's environment holds
// (or a backend's own config), which books on nobody by design.
//
// A route whose events carried the credential keys (ADR-161 decision 8) books
// on their slot, never re-derived: the process that built the call named it,
// and a spend on no slot of the run's is the environment's. A route without
// them keeps the derivation: a gateway-served route is the deployment's
// OPENAI_COMPATIBLE_* pair — except on a STAMPED run, whose held gateway
// credential is the only one its gateway routes can spend (the stamp declares
// the deployment's env gateway outside the run's trust domain) — and every
// other route is read by routeSlot.
func ledgerSlot(creds secrets.Credentials, route routeKey) (slot string, envFunded bool) {
	if route.credential.Channel != "" {
		return route.credential.Slot, !route.credential.RunSlot()
	}
	if modelroute.Parse(route.model).Gateway() {
		if creds.AmbientRefused {
			if slot := heldForRoute(creds, string(secrets.ProviderOpenAICompatible)); slot != "" {
				return slot, false
			}
		}
		return "", true
	}
	return routeSlot(creds, route), false
}

// envFundedChannel names what funded an env-funded route, for its decline.
func envFundedChannel(route routeKey) string {
	if route.credential.Channel != "" {
		return string(route.credential.Channel)
	}
	return "the deployment's gateway"
}

// routeSlot names the credential slot one route spent, for a route whose
// events carried no credential keys (ledgerSlot reads those first). A
// claude_code session names it itself: the source label it stamped
// (delegate_finished's `fingerprint`) carries what its provider hint decided
// — a node pinned `provider: zai` spends the z.ai key whatever holds the
// wire's default. Every other route, and a session whose label names no
// slot, is read from its (backend, model) pair, under the hint-less walk:
// the route carries no hint.
func routeSlot(creds secrets.Credentials, route routeKey) string {
	if route.backend == delegate.BackendClaudeCode {
		if slot, named := slotOfSource(route.source); named {
			return slot
		}
	}
	return credentialSlotForRoute(creds, route.backend, route.model, "")
}

// slotOfSource maps a claude_code session's source label onto the slot it
// spent, and says whether the label names one at all. Unlike the usage meter's
// reading (runCredKeys.slotForSource) an unstamped label is never answered
// with the bundle's precedence: the ledger charges what it can name.
// "anthropic-env" names the pod's ambient env — no bundle credential, "" .
// The fingerprinted members of the family (delegate.AmbientSourceFingerprint)
// name the inherited account for the USAGE meter; the ledger books slots, and
// an ambient spend holds no slot of the run — so they are named-no-slot like
// the bare form. Left unnamed, the label would fall through to the
// (backend, model) booking and charge the pod's or a node's own spend to the
// bundle default the session never touched.
func slotOfSource(source string) (slot string, named bool) {
	switch {
	case strings.HasPrefix(source, "facade:"):
		if s := delegate.AnthropicWireFacadeSlot(source); s != "" {
			return s, true
		}
	case source == "anthropic-direct":
		return string(secrets.ProviderAnthropic), true
	case source == "anthropic-oauth":
		return string(secrets.OAuthKindClaudeCode), true
	case delegate.IsAmbientSource(source):
		return "", true
	}
	return "", false
}

// planProviderFor names the provider a route's observation joins the
// publisher's plan on (#2288): the claude_code label's slot first — the
// session's own word for what it spent — then codex's one provider, then
// the model's own prefix, with the GLM rule the slot resolution itself
// applies. "" names nothing the plan could key on.
//
// codex answers openai whatever its model reads: the CLI serves the run's
// openai key or its codex forfait and nothing else, and takes a bare id
// (`gpt-5`) that names no prefix — the same word the executor stamps for a
// codex element (servingProvider).
func planProviderFor(route routeKey) string {
	if route.backend == delegate.BackendClaudeCode {
		if slot, named := slotOfSource(route.source); named && slot != "" {
			if p := model.OAuthProvider(slot); p != "" {
				return p
			}
			return slot
		}
	}
	if route.backend == delegate.BackendCodex {
		return string(secrets.ProviderOpenAI)
	}
	if routesGLMToZAI(route.backend) && model.GLMOnAnthropicWire(route.model) {
		return string(secrets.ProviderZAI)
	}
	return providerFromModel(route.model)
}

// routesGLMToZAI names the backends whose executors send a GLM id on the
// anthropic wire to z.ai: claude_code and pi through the routing hint, claw
// through its anthropic provider's z.ai endpoint.
func routesGLMToZAI(backend string) bool {
	switch backend {
	case delegate.BackendClaudeCode, delegate.BackendPi, delegate.BackendClaw:
		return true
	}
	return false
}

// heldForRoute returns slot when the run holds a key a route NAMING it may
// spend (secrets.Credentials.APIKeyForRoute), "" otherwise.
func heldForRoute(creds secrets.Credentials, slot string) string {
	if creds.APIKeyForRoute(secrets.Provider(slot)) != "" {
		return slot
	}
	return ""
}

const (
	anthropicWire = "anthropic"
	openaiWire    = "openai"
)

// wireForRoute resolves a route to the credential wire it draws on, or ""
// when iterion cannot say.
func wireForRoute(backend, modelName string) string {
	// A gateway-served route runs on its own wire — it is neither vendor
	// vocabulary nor a credential slot (credentialSlotForRoute books it on
	// nobody), and reading it as the backend's default (anthropic, for a
	// bare-prefix claw route) would book the deployment's gateway spend on
	// the run's first anthropic credential.
	if modelroute.Parse(modelName).Gateway() {
		return gatewayWire
	}
	if prov := providerFromModel(modelName); prov != "" {
		return prov
	}
	switch backend {
	// claw and claude_code both default to the anthropic wire when the
	// model carries no provider prefix.
	case delegate.BackendClaudeCode, "claw":
		return anthropicWire
	case delegate.BackendCodex:
		return openaiWire
	}
	// pi, kimi, grok and anything new: a bare model id says nothing, and
	// kimi/grok resolve their own credentials anyway.
	return ""
}

// providerFromModel reads the `provider/model` prefix iterion's model specs
// carry, normalised to a secrets.Provider name. "" for a bare id or an
// unknown provider — an unknown one must charge nobody rather than fall onto
// a default.
func providerFromModel(modelName string) string {
	idx := strings.Index(modelName, "/")
	if idx <= 0 {
		return ""
	}
	prov := secrets.Provider(strings.ToLower(strings.TrimSpace(modelName[:idx])))
	if !prov.Valid() {
		return ""
	}
	return string(prov)
}

// firstHeldSlot returns the first named slot the run actually carries a
// credential for.
func firstHeldSlot(creds secrets.Credentials, slots ...string) string {
	for _, slot := range slots {
		if secrets.OAuthKind(slot).Valid() {
			if creds.OAuthDir(slot) != "" {
				return slot
			}
			continue
		}
		if creds.APIKey(secrets.Provider(slot)) != "" {
			return slot
		}
	}
	return ""
}
