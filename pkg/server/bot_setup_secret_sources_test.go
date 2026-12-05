package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/botsetup"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

func TestBotSetupSecretSourcesPreserveFallbackAndEveryScopedOverride(t *testing.T) {
	visible := []secrets.GenericSecret{
		{ID: "team", ScopeTeamID: "t1", Name: "forge_token", Last4: "NEVER_FRAGMENT", Fingerprint: "NEVER_FINGERPRINT", SealedSecret: []byte("NEVER_SEALED")},
		{ID: "bound", ScopeTeamID: "t1", Name: "bot_identity"},
		{ID: "repo1", ScopeTeamID: "t1", Name: "repository_one"},
		{ID: "repo2", ScopeTeamID: "t1", Name: "repository_two"},
		{ID: "own", ScopeTeamID: "t1", ScopeUserID: "alice", Name: "forge_token"},
		{ID: "other", ScopeTeamID: "t1", ScopeUserID: "bob", Name: "other_person"},
		{ID: "webhooks", ScopeTeamID: "t1", Name: "webhooks"},
	}
	bindings := []secrets.BotSecretBinding{
		{ID: "b1", SecretID: "bound", SecretNameForWorkflow: "forge_token"},
		{ID: "broken", SecretID: "deleted", SecretNameForWorkflow: "webhooks"},
		{ID: "private", SecretID: "other", SecretNameForWorkflow: "other_person"},
		{ID: "ctx", Kind: secrets.BindingKindContext, SecretNameForWorkflow: "context"},
	}
	out := botsetup.SecretsStep{Required: []string{"forge_token", "other_person"}, Optional: []string{"webhooks"}}
	matchSecrets(&out, visible, bindings, []launchOverrides{
		{webhookID: "w1", webhookName: "PRs", overrides: map[string]string{"forge_token": "repo1", "undeclared": "repo2"}},
		{subscriptionID: "s1", overrides: map[string]string{"forge_token": "repo2"}},
	}, []repoLaunchPin{{integrationID: "r1", repoFullName: "org/one", secretID: "repo1"}, {integrationID: "r2", repoFullName: "org/two", secretID: "repo2"}}, "t1", "alice")
	want := []botsetup.SetupSecretSource{
		{Name: "forge_token", SecretName: "bot_identity", Origin: "binding", BindingID: "b1"},
		{Name: "forge_token", SecretName: "forge_token", Origin: "team"},
		{Name: "forge_token", SecretName: "forge_token", Origin: "personal"},
		{Name: "webhooks", SecretName: "webhooks", Origin: "team"},
		{Name: "forge_token", SecretName: "repository_one", Origin: "webhook", WebhookID: "w1", WebhookName: "PRs"},
		{Name: "forge_token", SecretName: "repository_two", Origin: "subscription", SubscriptionID: "s1"},
		{Name: "forge_token", SecretName: "repository_one", Origin: "repository", RepoIntegrationID: "r1", RepoFullName: "org/one"},
		{Name: "forge_token", SecretName: "repository_two", Origin: "repository", RepoIntegrationID: "r2", RepoFullName: "org/two"},
	}
	if !slices.Equal(out.Sources, want) {
		t.Fatalf("sources = %+v, want %+v", out.Sources, want)
	}
	if len(out.Bound) != 2 || out.Bound[0].BindingID != "b1" || out.Bound[1].Name != "webhooks" {
		t.Fatalf("coverage changed: %+v", out.Bound)
	}
	if !slices.Contains(out.Dangling, "webhooks") {
		t.Fatal("dangling binding must remain visible beside its fallback")
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"NEVER_", "last4", "fingerprint", "sealed_secret", "plaintext", "scope_user_id"} {
		if strings.Contains(string(b), forbidden) {
			t.Fatalf("metadata response includes forbidden field/fixture %q", forbidden)
		}
	}
	// An unattended caller has no personal override; another user's secret
	// must not become a team fallback even if a store returns it.
	out = botsetup.SecretsStep{Required: []string{"forge_token", "other_person"}}
	matchSecrets(&out, visible, nil, nil, nil, "t1", "")
	if len(out.Sources) != 1 || out.Sources[0].Origin != "team" {
		t.Fatalf("unattended sources: %+v", out.Sources)
	}
}

func TestBotSetupSecretSourcesKeepUnavailableOverridesWithoutTargetMetadata(t *testing.T) {
	out := botsetup.SecretsStep{Required: []string{"forge_token"}}
	visible := []secrets.GenericSecret{
		{ID: "team", ScopeTeamID: "t1", Name: "forge_token"},
		{ID: "private", ScopeTeamID: "t1", ScopeUserID: "alice", Name: "NEVER_PERSONAL_TARGET"},
	}
	matchSecrets(&out, visible, nil, []launchOverrides{
		{webhookID: "w1", overrides: map[string]string{"forge_token": "deleted"}},
		{subscriptionID: "s1", overrides: map[string]string{"forge_token": "private"}},
	}, []repoLaunchPin{{integrationID: "r1", repoFullName: "org/one", secretID: "deleted"}}, "t1", "alice")
	if len(out.Sources) != 4 {
		t.Fatalf("broken overrides disappeared: %+v", out.Sources)
	}
	for _, s := range out.Sources[1:] {
		if !s.Unavailable || s.SecretName != "" {
			t.Fatalf("inaccessible target metadata: %+v", s)
		}
	}
	if len(out.Bound) != 1 || out.Bound[0].SecretName != "forge_token" || len(out.Overrides) != 0 {
		t.Fatalf("coverage changed: %+v", out)
	}
}
