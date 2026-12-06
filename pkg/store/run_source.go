package store

// Repository binding provenance is distinct from a run's clone/workspace URL.
// Unknown or malformed states must not establish scoped history membership.
const (
	RunRepoBindingNone        = "none"
	RunRepoBindingIntegration = "integration"
	RunRepoBindingWebhook     = "webhook"
)
