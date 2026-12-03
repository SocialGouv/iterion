package removed

// backends are the Tier A backends ADR-178 retires in v8
// (docs/adr/178-claw-is-the-only-harness.md, "Tier A — retired in v8"). The
// table declares the decision: the five names are still registered and run
// until the v8 pruning release unregisters them (unit L3-04, #3455), and the
// refusals that release ships read their remedy from here. claude_code is not
// in it: ADR-178 freezes it as a bridge and retires it in v9.
var backends = []Removed{
	{
		Kind:      KindBackend,
		Name:      "codex",
		RemovedIn: V8,
		Remedy: "Use backend claw with an OpenAI model; the ChatGPT subscription stays reachable on claw " +
			"through the chatgpt_forfait credential.",
		Anchor: "backend-codex",
	},
	{
		Kind:      KindBackend,
		Name:      "pi",
		RemovedIn: V8,
		Remedy:    "Use backend claw with the same provider and model.",
		Anchor:    "backend-pi",
	},
	{
		Kind:      KindBackend,
		Name:      "kimi",
		RemovedIn: V8,
		Remedy:    "Use backend claw with a Moonshot model on a metered key; the Kimi CLI subscription does not reach claw.",
		Anchor:    "backend-kimi",
	},
	{
		Kind:      KindBackend,
		Name:      "grok",
		RemovedIn: V8,
		Remedy:    "Use backend claw with an xAI model on a metered key; the Grok CLI subscription does not reach claw.",
		Anchor:    "backend-grok",
	},
	{
		Kind:      KindBackend,
		Name:      "opencode",
		RemovedIn: V8,
		Remedy:    "Use backend claw with the provider and model opencode was routing to.",
		Anchor:    "backend-opencode",
	},
}
