package reviewtopology

import (
	"strings"

	"github.com/SocialGouv/iterion/pkg/backend/detect"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// The family inventory: the credential-level fact a bot cannot probe —
// which review families a host (or a sealed run bundle) can back — as the
// plan-review pair and llm_families read it.
//
// The fold (operator decision): {anthropic, zai} are the SAME family
// "claude" — there is no true cross-family verification between them — and
// {openai} is "gpt". A subscription backs the family of its vendor (the
// Claude forfait backs claude, the ChatGPT forfait backs gpt). The ChatGPT
// forfait is read from the credential — the openai row on a host, the sealed
// codex OAuth kind in the cloud — never from the codex CLI. Cloud providers
// (foundry/bedrock/vertex) do not participate.

// FamilyInventory is the fact set about the review families on one launch
// surface: what a build read (a host detection report, or a run's sealed
// credential names).
type FamilyInventory struct {
	facts routeFacts
}

// routeFacts is what a launch surface knows about credentials and
// backends, flattened to the family questions.
type routeFacts struct {
	claudeForfait  bool // claude_code OAuth (the claude forfait)
	anthropicKey   bool
	zaiKey         bool
	openaiCred     bool // OPENAI_API_KEY, or on a host the ChatGPT login too
	chatGPTForfait bool // a sealed ChatGPT subscription (the codex OAuth kind)
}

// Families derives the folded family set the plan-review pair and
// llm_families read.
func (inv FamilyInventory) Families() FamilySet {
	fams := make(FamilySet, 2)
	if f := inv.facts; f.claudeForfait || f.anthropicKey || f.zaiKey {
		fams[FamilyClaude] = true
	}
	if f := inv.facts; f.openaiCred || f.chatGPTForfait {
		fams[FamilyGPT] = true
	}
	return fams
}

// InventoryFromReport builds the inventory from a host detection report.
// The gpt family is the openai provider row alone: detect marks it available
// on OPENAI_API_KEY or on a ChatGPT-mode login in the Codex auth.json, with
// or without a codex CLI. The codex backend row — the CLI plus any auth.json —
// is a harness, not a credential, and is not read.
func InventoryFromReport(rep detect.Report) FamilyInventory {
	var f routeFacts
	for _, b := range rep.Backends {
		if b.Name == detect.BackendClaudeCode {
			f.claudeForfait = b.Available
		}
	}
	for _, p := range rep.Providers {
		if !p.Available {
			continue
		}
		switch p.Name {
		case "anthropic":
			f.anthropicKey = true
		case "zai":
			f.zaiKey = true
		case "openai":
			f.openaiCred = true
		}
	}
	return FamilyInventory{facts: f}
}

// InventoryFromCredentialNames is the cloud publisher's counterpart of
// InventoryFromReport: it knows what sealed into the run's bundle, not what
// a host probe would see. providers are the bundle's API-key providers,
// oauthKinds the kinds of its OAuth subscriptions (secrets.OAuthKind).
func InventoryFromCredentialNames(providers, oauthKinds []string) FamilyInventory {
	var f routeFacts
	for _, p := range providers {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "anthropic":
			f.anthropicKey = true
		case "zai":
			f.zaiKey = true
		case "openai":
			f.openaiCred = true
		}
	}
	for _, k := range oauthKinds {
		switch secrets.OAuthKind(strings.ToLower(strings.TrimSpace(k))) {
		case secrets.OAuthKindClaudeCode:
			f.claudeForfait = true
		case secrets.OAuthKindCodex:
			f.chatGPTForfait = true
		}
	}
	return FamilyInventory{facts: f}
}
