// Package botsetup is the vocabulary of a bot's setup read model: the state of
// each step that connects a bot in a team (source, repositories, triggers,
// secrets, funding, first run), the typed facts each step carries, and the
// fold of the steps into one verdict. It is a leaf: it reads no store, and the
// server fills it from the stores it already owns.
package botsetup

import "time"

// State is the verdict of one setup step.
type State string

const (
	// StateOK is a step that needs nothing.
	StateOK State = "ok"
	// StateAttention is a step that works but carries a warning.
	StateAttention State = "attention"
	// StateMissing is a step the bot needs and the team has not done.
	StateMissing State = "missing"
	// StateUnknown is a step whose source could not be read.
	StateUnknown State = "unknown"
	// StateNA is a step that does not apply to this bot or this server.
	StateNA State = "n/a"
)

// Step ids, in checklist order.
const (
	StepSource       = "source"
	StepRepositories = "repositories"
	StepTriggers     = "triggers"
	StepSecrets      = "secrets"
	StepFunding      = "funding"
	StepFirstRun     = "first_run"
)

// Rank orders states from best to worst: n/a = ok < attention < unknown <
// missing. A state outside the vocabulary ranks as unknown, so a typo can
// never read as healthy.
func Rank(s State) int {
	switch s {
	case StateOK, StateNA:
		return 0
	case StateAttention:
		return 1
	case StateUnknown:
		return 2
	case StateMissing:
		return 3
	default:
		return 2
	}
}

// Worst is the worst of states by Rank. With no state, or only n/a ones, it
// is ok. A state outside the vocabulary folds as unknown.
func Worst(states ...State) State {
	worst := StateOK
	for _, s := range states {
		if !s.Valid() {
			s = StateUnknown
		}
		if Rank(s) > Rank(worst) {
			worst = s
		}
	}
	return worst
}

// Valid reports whether s is one of the five states.
func (s State) Valid() bool {
	switch s {
	case StateOK, StateAttention, StateMissing, StateUnknown, StateNA:
		return true
	}
	return false
}

// NeedsAction reports whether a step in state s counts toward the attention
// count: attention, missing and unknown do.
func NeedsAction(s State) bool {
	return Rank(s) > 0
}

// Fold is the overall verdict of states and the number that need action.
func Fold(states ...State) (overall State, attentionCount int) {
	for _, s := range states {
		if NeedsAction(s) {
			attentionCount++
		}
	}
	return Worst(states...), attentionCount
}

// Status is what every step carries: its state, a one-line summary, and the
// error that made it unknown.
type Status struct {
	State   State  `json:"state"`
	Summary string `json:"summary"`
	Error   string `json:"error,omitempty"`
}

// SetupViewer is what the caller may do with the bot's setup.
type SetupViewer struct {
	CanEditBots bool `json:"can_edit_bots"`
	CanManage   bool `json:"can_manage"`
}

// SourceStep is the step that says where the bot comes from.
type SourceStep struct {
	Status
	// Editable reports that the caller can edit the bot: a team bot and the
	// bot-editing right.
	Editable bool `json:"editable"`
	// Slug and Version name the team bot store row, when the origin is
	// tenant.
	Slug               string   `json:"slug,omitempty"`
	Version            int      `json:"version,omitempty"`
	SchemaError        string   `json:"schema_error,omitempty"`
	InvocationWarnings []string `json:"invocation_warnings,omitempty"`
}

// SetupRepo is one repository the bot is enabled on in the team.
type SetupRepo struct {
	ConnectionID     string `json:"connection_id"`
	RepoFullName     string `json:"repo_full_name"`
	Provider         string `json:"provider"`
	IntegrationID    string `json:"integration_id"`
	ConnectionStatus string `json:"connection_status"`
	ProvisionPending bool   `json:"provision_pending"`
	WebURL           string `json:"web_url,omitempty"`
}

// RepositoriesStep is the step that says which repositories the bot serves.
type RepositoriesStep struct {
	Status
	// NeedsRepo reports that the manifest declares forge or command
	// invocations, or a forge block.
	NeedsRepo bool `json:"needs_repo"`
	// ForgeConnections counts the team's forge connections.
	ForgeConnections int         `json:"forge_connections"`
	Repos            []SetupRepo `json:"repos"`
}

// SetupSubscription is one trigger subscription that launches the bot.
type SetupSubscription struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
}

// SetupSchedule is one schedule that launches the bot: a cron, or a keepalive
// interval.
type SetupSchedule struct {
	ID string `json:"id"`
	// Cron is the 5-field cadence; empty for a keepalive schedule.
	Cron string `json:"cron"`
	// IntervalSeconds is a keepalive schedule's period: the bot relaunches
	// every IntervalSeconds. Zero for a cron schedule.
	IntervalSeconds int    `json:"interval_seconds,omitempty"`
	Timezone        string `json:"timezone"`
	Enabled         bool   `json:"enabled"`
	// IntegrationID is the repository integration that provisioned the
	// schedule, if one did; RepoFullName is its repository when that
	// integration serves the bot.
	IntegrationID string     `json:"integration_id,omitempty"`
	RepoFullName  string     `json:"repo_full_name,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	NextRunAt     *time.Time `json:"next_run_at,omitempty"`
}

// SetupWebhook is one webhook configuration that may launch the bot. It never
// carries the webhook's secret, token or hook URL.
type SetupWebhook struct {
	ID             string     `json:"id"`
	Enabled        bool       `json:"enabled"`
	Name           string     `json:"name"`
	RepoFullName   string     `json:"repo_full_name,omitempty"`
	LastDeliveryAt *time.Time `json:"last_delivery_at,omitempty"`
}

// TriggersStep is the step that compares what the manifest declares with what
// the team wired.
type TriggersStep struct {
	Status
	// Declared lists the invocation kinds the manifest declares.
	Declared      []string            `json:"declared"`
	Subscriptions []SetupSubscription `json:"subscriptions"`
	Schedules     []SetupSchedule     `json:"schedules"`
	Webhooks      []SetupWebhook      `json:"webhooks"`
}

// SetupBoundSecret is a required secret name and what resolves it.
type SetupBoundSecret struct {
	Name       string `json:"name"`
	SecretName string `json:"secret_name"`
	// BindingID is empty when a team secret of the same name resolves the
	// name without a binding.
	BindingID string `json:"binding_id,omitempty"`
	// WebhookID and WebhookName are set when only a webhook's secret
	// override resolves the name: it is bound for that webhook's deliveries
	// alone.
	WebhookID   string `json:"webhook_id,omitempty"`
	WebhookName string `json:"webhook_name,omitempty"`
	// SubscriptionID is set when only a trigger subscription's secret
	// override resolves the name: it is bound for that subscription's
	// launches alone.
	SubscriptionID string `json:"subscription_id,omitempty"`
	// RepoIntegrationID and RepoFullName are set when the forge token a
	// launch on that repository pins resolves the name: it is bound for the
	// bot's launches on its repositories.
	RepoIntegrationID string `json:"repo_integration_id,omitempty"`
	RepoFullName      string `json:"repo_full_name,omitempty"`
}

// SetupSecretOverride is an enabled webhook's or trigger subscription's
// secret override of a declared name: that source's launches resolve the name
// to SecretName before any binding or team secret. WebhookID is set for a
// webhook, SubscriptionID for a subscription.
type SetupSecretOverride struct {
	Name           string `json:"name"`
	SecretName     string `json:"secret_name"`
	WebhookID      string `json:"webhook_id,omitempty"`
	WebhookName    string `json:"webhook_name,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
}

// SetupSecretSource describes a configured candidate, never a resolved value.
// Launch context and decryptability decide which candidate actually supplies
// a run. Personal candidates belong only to the requesting user.
type SetupSecretSource struct {
	Name              string `json:"name"`
	SecretName        string `json:"secret_name"`
	Origin            string `json:"origin"`                // team, binding, personal, repository, webhook, subscription
	Unavailable       bool   `json:"unavailable,omitempty"` // configured override whose target is not a visible, bindable team secret
	BindingID         string `json:"binding_id,omitempty"`
	RepoIntegrationID string `json:"repo_integration_id,omitempty"`
	RepoFullName      string `json:"repo_full_name,omitempty"`
	WebhookID         string `json:"webhook_id,omitempty"`
	WebhookName       string `json:"webhook_name,omitempty"`
	SubscriptionID    string `json:"subscription_id,omitempty"`
}

// SetupDanglingBinding is a binding of the bot the launch drops: its secret
// no longer exists, or is not a team secret of this team.
type SetupDanglingBinding struct {
	Name      string `json:"name"`
	BindingID string `json:"binding_id"`
}

// SecretsStep is the step that compares the secrets the compiled workflow
// requires with what the team can resolve, by name. No value is read.
type SecretsStep struct {
	Status
	// Sources preserves the alternatives hidden by Bound's coverage verdict:
	// same-name team fallback, caller's personal secret and every launch pin.
	// No decryption, secret fragment or fingerprint is part of this view.
	Sources  []SetupSecretSource `json:"sources"`
	Required []string            `json:"required"`
	// Optional lists the declared `optional: true` secrets: a run starts
	// without them, and the steps reading one skip or degrade.
	Optional []string           `json:"optional"`
	Bound    []SetupBoundSecret `json:"bound"`
	Unbound  []string           `json:"unbound"`
	// UnboundOptional lists the optional secrets nothing resolves.
	UnboundOptional []string `json:"unbound_optional"`
	// Dangling lists the workflow names of the bindings the launch drops:
	// their secret no longer exists, or is not a team secret of this team.
	Dangling []string `json:"dangling"`
	// DanglingBindings are the same bindings with their ids, to unbind or
	// rebind them.
	DanglingBindings []SetupDanglingBinding `json:"dangling_bindings"`
	// Overrides lists the secret overrides of the webhooks naming the bot
	// that resolve a declared name to a team secret.
	Overrides []SetupSecretOverride `json:"overrides"`
}

// FundingStep is a compact projection of the credential preview of the caller's
// own launch of the bot.
type FundingStep struct {
	Status
	Provider        string `json:"provider,omitempty"`
	CredentialLabel string `json:"credential_label,omitempty"`
	CredentialTier  string `json:"credential_tier,omitempty"`
	Reason          string `json:"reason,omitempty"`
	// Wants lists the credential kinds the launch asks for (the preview's
	// pool wants, e.g. "api_key:anthropic"): what to add when none funds it.
	Wants []string `json:"wants"`
	// Unfunded lists the providers the launch attributes to the run that no
	// predicted credential funds: their routes rely on the runner's
	// environment.
	Unfunded        []string `json:"unfunded"`
	Warnings        []string `json:"warnings"`
	DailyCapReached bool     `json:"daily_cap_reached"`
}

// SetupRun is the newest run of the bot in the window.
type SetupRun struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// FirstRunStep is the step that says whether the bot has run lately.
type FirstRunStep struct {
	Status
	WindowDays int       `json:"window_days"`
	LastRun    *SetupRun `json:"last_run,omitempty"`
}

// BotSetup is a bot's whole setup in one team.
type BotSetup struct {
	TeamID         string      `json:"team_id"`
	Bot            string      `json:"bot"`
	Origin         string      `json:"origin"`
	Overall        State       `json:"overall"`
	AttentionCount int         `json:"attention_count"`
	Viewer         SetupViewer `json:"viewer"`
	ObservedAt     time.Time   `json:"observed_at"`

	Source       SourceStep       `json:"source"`
	Repositories RepositoriesStep `json:"repositories"`
	Triggers     TriggersStep     `json:"triggers"`
	Secrets      SecretsStep      `json:"secrets"`
	Funding      FundingStep      `json:"funding"`
	FirstRun     FirstRunStep     `json:"first_run"`
}

// States lists the six step states in checklist order.
func (s *BotSetup) States() []State {
	return []State{s.Source.State, s.Repositories.State, s.Triggers.State, s.Secrets.State, s.Funding.State, s.FirstRun.State}
}

// Fold sets Overall and AttentionCount from the six steps.
func (s *BotSetup) Fold() {
	s.Overall, s.AttentionCount = Fold(s.States()...)
}

// BotSetupSummaryEntry is one bot's chip in the team's setup summary.
type BotSetupSummaryEntry struct {
	Overall        State `json:"overall"`
	AttentionCount int   `json:"attention_count"`
	// Configured reports that the team wired anything for the bot: an
	// integration, a subscription, a schedule, a webhook or a secret binding.
	Configured bool `json:"configured"`
	// Partial lists the steps the summary did not evaluate; they do not count
	// in Overall.
	Partial []string `json:"partial"`
}

// BotSetupSummary is the setup chip of every bot the team owns or wired.
type BotSetupSummary struct {
	TeamID     string                          `json:"team_id"`
	ObservedAt time.Time                       `json:"observed_at"`
	Bots       map[string]BotSetupSummaryEntry `json:"bots"`
}
