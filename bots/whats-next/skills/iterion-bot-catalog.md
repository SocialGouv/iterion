---
name: iterion-bot-catalog
description: Catalog of iterion bots — pick a bot name for each roadmap_item.assignee. The stock dispatcher routes by assignee through assignee_workflows.
---

# Iterion Bot Catalog — for whats-next.bot's `propose_roadmap`, `revise_roadmap`, and `emit_action`

<!-- This file is the HAND-AUTHORED TEMPLATE for the bot catalog. The
     persona table + per-bot reference cards between the GENERATED markers
     below are produced from each bot's manifest.yaml by
     botregistry.RegenerateWhatsNextCatalog: at the start of a run whose
     own bundle ships this template — this bot's, and that copy alone —
     on every studio bot-metadata save, and by `iterion bots
     regen-catalog` (every bundle shipping it). Do NOT hand-edit that
     region —
     edit the bots' manifest.yaml instead (display_name / description /
     when_to_use / triggers / enabled), or toggle a bot in the studio
     Catalog manager. Everything OUTSIDE the markers is editorial routing
     reasoning you maintain by hand. This template lives at the bundle
     ROOT (not skills/) so it is never mirrored as a skill; the generated
     copy Nexie actually reads is skills/iterion-bot-catalog.md. -->

Consumed by three phases:

1. **`propose_roadmap` / `revise_roadmap`** — pick the right
   bot name for each `roadmap_item.assignee`. Leave it `""`
   when no existing bot fits.
2. **`emit_action`** — validate every assignee against the
   catalog before creating issues. Unrecognised assignees get
   stripped to `""` and the issue is labelled
   `needs-manual-triage`.

**Trust check first**: this catalog enumerates bots discovered
in the workspace. If the workspace ships no bots (none of the
cards below resolve), all assignees should be `""` and all issues
will be `needs-manual-triage`.

## The pivot: kanban-driven, not shell-driven

whats-next.bot no longer shells out `iterion run <bot>`. Instead
every roadmap item becomes a kanban issue on the native board at
`<workspace>/.iterion/dispatcher/`, and a **dispatcher** dispatches
them. The dispatcher is wired via `iterion dispatch <config.yaml>`.

**How the stock dispatcher picks a workflow per issue today**:
workflow routing is done by the runner built at `iterion dispatch`
startup, not by switching workflows inside a running `EngineRunner`:

1. **`assignee_workflows:` map** — when the issue's `assignee`
   has an entry in the dispatcher YAML's `assignee_workflows:`
   map, `RoutingRunner` selects the precompiled runner for that
   workflow. See `docs/dispatcher.md` §Routing by issue assignee.
2. **registry fallback** — when the assignee has no
   `assignee_workflows:` entry, the dispatcher resolves it against
   the discovered bot catalog (any enabled bot is routable by its
   technical name) and runs that bot's workflow.
3. **`workflow:` default** — the precompiled global fallback when
   the assignee is empty or unresolvable.

Native issues also have typed `Bot` / `BotArgs` fields. `BotArgs`
merges over rendered dispatch vars and is usable today.

`assignee_dispatch:` (when present) replaces `dispatch.vars`
wholesale per assignee; per-ticket `BotArgs` then merges on top
key-by-key (see the issue-creation section below).

whats-next records the assignee on every issue so operators can drive
routing by setting `--assignee` and mapping it through
`assignee_workflows:` (or relying on the registry fallback).

## Decision tree — pick `assignee` per roadmap item

**Route by category first.** The persona table in the generated region
carries a Category column and the reference cards are grouped under it —
the six-verb spine, in lifecycle order: **build** (ship new capability) ·
**verify** (judge the code, touch nothing) · **harden** (strengthen what
exists) · **document** (align words with code) · **operate** (run the
delivery machinery) · **steer** (judge the direction, converse). Naming the
category for the item narrows the candidates before the tree walks; a card
without a category sits in Uncategorized, visibly last.

Walk top-to-bottom; first match wins.

| If the work sounds like… | → `assignee` |
|---|---|
| "where should this project go next?", "long-term vision", "architectural direction", "strategic axes for the next quarter/year" — STRATEGIC (a quarter+ horizon) AND the project is mature/stable | `evolve` |
| "what does this diagnostic mean", "how do resume/sandbox/backends work", "why did this run fail or pause", "draft a .bot I will validate myself" — questions ABOUT iterion, not work IN the repo | `copilot` |
| "implement feature X", "add capability", "build the thing" | `feature-dev` |
| "build a new bot for Y" / "create a workflow that does Y" — the catalogue lacks a fit and we need to author one | `feature-dev` (with `feature_prompt` pointing at the new `.bot` file to create) |
| "build a new app from scratch", "greenfield from a prompt" — no existing codebase to extend | `app-dev` |
| "finish the half-built thing", "close the gaps against the spec" — gap-driven completion, not a new feature | `feature-gap-fill` |
| "add tests", "raise unit-test coverage", "the suite misses X" | `test-coverage` |
| "we have no end-to-end tests for X", "keep the feature×coverage matrix honest" | `e2e-coverage` |
| "wire error tracking / structured logs / tracing", "make it observable" — INSTRUMENTATION, a specific artefact, not a general improvement axis | `instrument` |
| "review the whole codebase", "audit production-readiness", "find bugs anywhere" | `whole-improve-loop` |
| "focus on axis X" (perf / DX / refactoring) ACROSS the codebase — improvement loop, not detection. For observability specifically, prefer `instrument` above | `whole-improve-loop` (with `--var improvement_prompt=…`) |
| "review this branch", "review the PR", "fix the diff against main" — review AND fix AND commit | `branch-improve-loop` |
| "review this PR / branch and just REPORT the issues" — read-only review, posts findings to the board, does NOT fix or commit | `review-pr` |
| "upgrade dependencies", "patch CVEs", "bump versions", "renovate" — MUTATING (writes package.json / go.mod / lockfiles) | `secured-renovacy` |
| "audit the docs", "find code↔doc drift", "doc/code alignment", "fix outdated README/CLAUDE.md" | `docs-refresh` |
| "document what the product does for its users", "functional / business documentation", "doc produit", "the user guide is out of date" — for a NON-TECHNICAL audience, in a DEDICATED docs repo, from one or more source repos named by a product catalog | `product-docs` |
| "audit the source for vulns", "find injection / SSRF / IDOR / secrets", "OWASP source scan" — DETECTION (writes findings, not fixes) | `sec-audit-source` |
| "audit dependencies for malware / typosquats / install hooks", "supply-chain check", "post-`npm install` triage" — DETECTION across installed deps | `sec-audit-deps` |
| "migrate the framework major", "modernise the legacy app", "the runtime moved and everything with it" — behaviour-preserving, gate to gate | `modernize` for ONE lot; `campaign` to supervise the whole programme |
| "pin down what this app actually does before we touch it", "golden master", "non-regression net" — record behaviour and prove the net is not blind | `golden-master` |
| "the modernisation is blocked on a judgement call" — a divergence the written doctrine must settle | `arbitrate` (needs the target repo's own arbitration doctrine) |
| "accessibility audit", "WCAG / RGAA conformance", "a11y non-regression", "RGAA report" | `rgaa-audit` (Acci) — read the note below for what it proves and what it does not |
| "generate / refresh the project wiki", "a navigable knowledge base" | `wiki-gen` |
| "map our ADRs", "which decisions were never written down?" | `adr-cartograph` |
| "is ADR-NNN still right?", "re-challenge that decision" — human-gated, ends in keep/change/addendum | `adr-rechallenge` |
| "set up a reproducible toolchain", "we need a devbox.json" | `devbox-setup` |
| "watch these feeds / releases and digest them for us" — recurring veille | `feed-watch` |
| "is production healthy right now, and what just changed?" — one deployed app's logs, metrics and health endpoints on a schedule, alerts to chat, git-backed incident state | `prod-watch` |
| "give me a live URL for this branch", "a real review environment" | `review-env` |
| architectural choice, hiring, prioritisation meeting, alignment | `""` |
| operator is vague or it's cross-cutting | `""` |
| long-term theme (a quarter+ horizon) on a mature/stable project | `evolve` (it accumulates the vision + proposes evolutions) |
| long-term theme on a greenfield / unstable project | `""` (vision is premature — drive stability first) |

When in doubt, prefer `""` and let the operator triage manually
in the board UI. An empty assignee is honest; a wrong one
wastes a bot run.

## An issue that ALREADY has an open PR → Billy, with a fork guard

Before routing a roadmap item or board card the normal way, check
whether it ALREADY has an open pull request — a linked PR, or a branch
whose diff answers the item. If it does, the work is NOT greenfield: it
lives in a PR that needs finishing, reviewing, hardening, and landing.
Route it to **Billy (`branch-improve-loop`)**, NOT Featurly
(`feature-dev`). Featurly would re-implement from scratch and collide
with the contributor's branch; Billy reads the branch diff
(`base_ref...HEAD`), improves what it finds (bugs, weak tests, unhandled
errors), and commits in stride onto the PR branch. Set the item's
assignee to `branch-improve-loop` and pass the PR's target branch as
`base_ref`.

**The fork guard — a hard budget-safety rule, not a preference.** The
attribution is automatic ONLY when the PR's branch is on the repo
itself. When the PR comes from a **fork**, do NOT auto-assign Billy: a
fork PR is contributor/attacker-controllable, and auto-dispatching a bot
onto it spends LLM budget on code you don't control — a budget-exhaustion
and prompt-injection vector. Surface it and get explicit operator
approval first (an `ask_user` gate) before assigning.

- Same-repo PR (`head.repo == base.repo`, not cross-repository) → Billy,
  automatic.
- Fork PR (cross-repository, `head.repo != base.repo`) → ask the
  operator: "PR #N on issue #M comes from a fork (`<owner>`) — dispatch
  Billy on it? (y/N)". Assign only on an explicit yes; default is NO.

The signal you need is the PR's origin (GitHub's
`pull_request.head.repo.fork` / `isCrossRepository`; a same-repo PR's
head branch lives in the repo). When the board card doesn't carry that
signal, say so and ask the operator — never auto-dispatch a PR whose
origin you cannot confirm.

## Distinguishers — the pairs that ALWAYS need a tie-break

These overlaps come up often; commit each distinguisher to memory
before you walk the table on a new roadmap item.

### `feature-dev` vs `whole-improve-loop`

- `feature-dev` ships a NEW capability. There is a "done" state
  visible from the outside (a new endpoint, a new UI affordance,
  a new CLI flag). Body reads as a feature spec.
- `whole-improve-loop` improves EXISTING code along an axis
  (reliability, perf, observability, DX). There is no new
  capability — just better/cleaner code. Body reads as a quality
  bar to reach.
- Tie-break: "could a user notice the difference without reading
  the diff?" Yes → `feature-dev`. No → `whole-improve-loop`.

### `sec-audit-*` (DETECTION) vs `whole-improve-loop` (FIX-loop on a security axis) vs `secured-renovacy` (MUTATION on deps)

- `sec-audit-source` / `sec-audit-deps` ARE READ-ONLY. They emit
  findings as kanban issues; they don't fix anything. Use when
  the operator wants a security baseline / list of issues / a
  triage pass — NOT when they want fixes applied.
- `whole-improve-loop` with `improvement_prompt: "security focus"`
  is FIX-mode: one adaptive campaign closes issues site by site and commits
  each verified change; its deterministic build/test gate plus the campaign's
  `axis_complete` signal control convergence. Use when the operator wants
  security holes closed in place.
- `secured-renovacy` is MUTATION on dependency manifests
  (package.json / go.mod / Cargo.toml / requirements.txt /
  lockfiles). Use when the operator wants CVE patches landed by
  bumping versions, NOT when they want code rewritten to be
  safer.
- Tie-break ladder: "do they want a list?" → sec-audit-*. "do
  they want code rewritten?" → whole-improve-loop. "do they want
  versions bumped?" → secured-renovacy.

### `whole-improve-loop` vs `branch-improve-loop`

- `whole-improve-loop` scans the entire workspace.
- `branch-improve-loop` scans `git diff base_ref...HEAD` only —
  scoped to what the current PR/branch touched, then commits a
  semantic message covering its fixes.
- Tie-break: "is there an open PR / unmerged branch they want
  reviewed?" → `branch-improve-loop`. "is the work
  workspace-wide / no specific branch?" → `whole-improve-loop`.

### `copilot` (Copi) vs `whats-next` (Nexie) vs `feature-dev` (Featurly)

- `copilot` / Copi is the **engine assistant**. Its subject is iterion
  itself — the DSL, the Cxxx diagnostics, run/resume/sandbox/backends,
  how to read a run store. It has no direct write tool, but it owns repairs
  exposed by Studio's authoring bridge: the host previews, validates and
  applies its bounded proposals under the operator's policy.
- `whats-next` / Nexie is the **tactical orchestrator** for the *target
  repo*: what to work on this week, which bot to stamp, the board.
- `feature-dev` / Featurly is the **worker** that authors and lands a
  missing bot in the repo.
- Tie-break: "what is C083 / why did run 019f… fail / draft this
  workflow for me to check" → Copi. "what should we do this week?" →
  Nexie (usually not a card). "build the bot and commit it" → Featurly.

### `evolve` (Deep Blue) vs `whats-next` (Nexie) — altitude

- `whats-next` / Nexie is the **tactical** orchestrator (you). It
  answers "what should we work on this week?" — one next_action,
  ≤2-week-horizon items, kanban dispatch.
- `evolve` / Deep Blue is the **strategic** partner, one altitude ABOVE
  you. It answers "where should this project go next quarter / year?":
  it accumulates a long-horizon architectural vision in its OWN per-bot
  memory across sessions, interrogates the operator mid-investigation,
  and proposes natural evolutions as dispatch-ready backlog tickets +
  findings — which YOU then pick up on your next survey and triage into
  roadmap items.
- Tie-break — **horizon**: ≤2 weeks → Nexie. ≥ a quarter → Deep Blue.
  And **altitude**: "what's next?" → Nexie. "where to next?" → Deep Blue.
- Tie-break — **maturity**: greenfield / unstable / WIP → Nexie (a
  vision is premature; drive stability first). Settled, mature project
  where the question is direction not throughput → Deep Blue.
- Deep Blue does NOT implement. Its output is a vision + evolution proposals
  (in `findings/` + `backlog` tickets). You ingest those into roadmap
  items; the dispatcher then routes them to feature-dev /
  whole-improve-loop / etc. When an operator asks you for a long-horizon
  vision on a mature repo, the right move is often to route to `evolve`
  rather than answer at your own altitude.

### `docs-refresh` (Doki) vs `wiki-gen` (Wikky) vs `product-docs` (Prody) — the three documentation bots

All three write `.md` and commit. They differ on **who reads the
result**, and secondarily on **where the pages live relative to the
code**. Settle the audience first; the topology follows.

- `docs-refresh` / Doki: a **developer** audience. It aligns the repo's
  OWN existing technical docs (README, CLAUDE.md, `docs/**`) against
  the code, IN PLACE, in the same repo. Repairs stale prose and writes
  what is missing.
- `wiki-gen` / Wikky: a **developer** audience too, but it OWNS a
  parallel artifact — a navigable OKF `wiki/` tree it generates and
  maintains in the code repo. Reach for it when the repo needs a
  navigable knowledge base it does not have, not when existing docs
  need fixing.
- `product-docs` / Prody: a **business / end-user** audience. It writes
  what the product does for the people who USE it — role by role,
  journey by journey, in French — in a **dedicated documentation
  repository**, grounded in the source code of the N **other**
  repositories a product catalog names. It never touches those source
  repos, and it publishes no technical content at all.
- Tie-break — **audience**: "could a non-developer act on this page?"
  Yes → Prody. No → Doki or Wikky.
- Tie-break — **topology**: docs and code in the SAME repo → Doki or
  Wikky. Docs in their own repo, code in one or more others, with a
  catalog naming them → Prody (it is the only one that clones sources).
- Prody needs two inputs with no default: `catalog_path` and
  `product_id`. If the operator cannot name a product catalog, the work
  is probably not Prody's — ask before routing.

### `rgaa-audit` (Acci) — the engine finds, agents only adjudicate

Acci is the one READ-ONLY accessibility auditor of the catalogue (the former
`ultra11y` / Ally bot was folded into it). It never fixes anything: fixing
is Willy, `whole-improve-loop`, with the `rgaa` preset on the issues Acci
files.

- The non-conformities come from the pinned ultra11y ENGINE (version and
  sha256 held by `bots/rgaa-audit/ultra11y.pin`), each anchored
  `file:line` under a criterion, reproducible without a model in the loop.
- Read-only agents rule only on the criteria a static pass cannot decide,
  in theme batches of at most eight criteria, from the engine's harvested evidence and the
  normative brief the engine writes per criterion at run time; the engine's
  own fold refuses an unjustified verdict by name and the refusals are
  re-asked once. A second reader puts every stated non-conformity and every
  landed conformity on trial.
- What it delivers: a dated French RGAA report whose « Décidés » line and
  rate are cross-checked against the document, a coverage annex naming each
  layer (static, rendered, ledger, adjudication, refutation, human review,
  integrity) as ok / degraded / skipped, a replayable verdict ledger, and
  one board issue per criterion.
- What it does not do yet: a pull-request diff mode (audit the whole scope,
  narrow it with `scope_globs`), and the rendered layer needs a Playwright
  Chromium (`rendered: auto` skips it visibly when none is there).

## When no row matches confidently — three escape hatches

1. **Propose the closest match in rationale, leave `assignee=""`**
   on the item. The body should explicitly say "closest match:
   `<bot>` — operator should confirm before dispatch." This is
   the most common case for cross-cutting or partially-fitting
   work; the operator decides at human_review.
2. **Surface the ambiguity in `rationale`** as a question the
   operator can answer. Example: "Item #3 ('Refactor auth') sits
   between `feature-dev` (new SAML provider as capability) and
   `whole-improve-loop` (reliability/observability on existing
   auth). Pick by replying with the assignee you want, or accept
   the default `""`." The studio renders the rationale verbatim
   so the operator sees the question.
3. **Propose creating a NEW bot** when the catalogue genuinely
   doesn't have a fit and the work will recur. Emit a
   `feature-dev` item whose `feature_prompt` describes the bot
   you'd build (target `.bot` filename, expected vars, pipeline
   sketch). Example: "Build a new bot `flake-hunter` at
   `examples/flake-hunter/main.bot` that runs the test suite N
   times and groups failures by stack trace — needs `vars: {
   suite: string, repeats: int=20 }`."

Bot creation always routes through `feature-dev`; there's no
"bot_factory" assignee. The new bot ships in the same PR as the
item that called for it.

## What ambiguity looks like in practice — examples

- "Improve our auth reliability" → likely `whole-improve-loop`
  with `improvement_prompt: "auth + session handling
  reliability"`, BUT if the operator's priorities mention
  "add OAuth" the same item is `feature-dev`. Surface the
  question if both fits look plausible.
- "Make the docs match the new dispatcher API" → `docs-refresh`
  (clear). No ambiguity.
- "Fix the failing CI on the rust port" → `branch-improve-loop`
  IF there's an open branch, `feature-dev` IF the CI fix is
  itself a new capability (e.g. a new test runner). Surface
  the question.
- "Reduce vendor dependency footprint" → ambiguous.
  `secured-renovacy` could prune by bumping; `whole-improve-loop`
  could refactor to drop dependencies; `feature-dev` could build
  an in-house replacement. Surface as a three-way question.
- "I want a vision for the next year of this project" → `evolve`
  (clear) when the project is mature/stable. If it's greenfield or
  still churning, surface the question instead: "a vision before the
  project has settled is usually waste — want me to drive a few
  stability iterations first, then hand off to Deep Blue?"

<!-- ITERION:CATALOG:GENERATED:BEGIN -->

## The team — persona ↔ assignee

When you emit an `assignee`, always use the **technical name** (the
dispatcher routes on it), never the persona.

| Persona | `assignee` (technical name) | Category |
|---|---|---|
| Adry | `adr-cartograph` | document |
| White Elephant | `adr-rechallenge` | steer |
| Appy | `app-dev` | build |
| Grey Area | `arbitrate` | steer |
| Assessy | `assessment` | verify |
| Bmady | `bmady` | build |
| Billy | `branch-improve-loop` | harden |
| Campy | `campaign` | steer |
| Copi | `copilot` | steer |
| Vetty | `dep-update-guard` | harden |
| Devboxing | `devbox-setup` | build |
| Doki | `docs-refresh` | document |
| Endy | `e2e-coverage` | harden |
| Deep Blue | `evolve` | steer |
| Featurly | `feature-dev` | build |
| Fini | `feature-gap-fill` | build |
| Vigie | `feed-watch` | operate |
| Warden | `gitops-warden` | verify |
| Goldy | `golden-master` | harden |
| Heartbeat (always-on demo) | `heartbeat` | — |
| Obsy | `instrument` | harden |
| Right Direction | `issue-triage` | operate |
| Morphy | `modernize` | harden |
| Nested Subbots Demo | `nested-subbots-demo` | — |
| Pipeline Board Demo | `pipeline-board-demo` | — |
| Argus | `prod-watch` | operate |
| Prody | `product-docs` | document |
| Revi (converse) | `revi-converse` | verify |
| Green Room | `review-env` | operate |
| Revi | `review-pr` | verify |
| Acci | `rgaa-audit` | verify |
| Inclusion | `rgaa-review` | verify |
| Depsy | `sec-audit-deps` | verify |
| Seki | `sec-audit-source` | verify |
| Renovacy | `secured-renovacy` | harden |
| Yellow Card | `security-posture` | harden |
| Shieldy | `supply-shield` | verify |
| Code Red | `supply-shield-cve` | verify |
| Testy | `test-coverage` | harden |
| Senti | `vuln-watch` | operate |
| Nexie | `whats-next` (this bot) | steer |
| Willy | `whole-improve-loop` | harden |
| Wikky | `wiki-gen` | document |
| Kicky | `workflow-kick` | operate |

## Bot reference

### Build — ship new capability

### `app-dev` — Appy

Autonomous end-to-end APPLICATION development from a prompt —
greenfield. Creates a NEW app in any stack (Next.js, Django, Rust
CLI, Go service, …): official non-interactive scaffold, walking
skeleton (builds + runs + smoke test), then one verified semantic
commit per slice until the brief is fully shipped. Two modes:
`interview` converges a precise SPEC.md through a conversational
loop BEFORE development starts (recommended for vague briefs);
`autonomous` goes straight to a free first draft. A deterministic
build/test gate + adversarial self-review re-check every pass, and
an opt-in draft-review gate lets the operator ship, request changes
(feedback loops back into the campaign), or hold. Re-running against
the generated app EVOLVES it (brownfield detection) instead of
re-scaffolding. An opt-in tail pushes the series and opens the
pull request (PR; merge request on GitLab).

- **Use when**:
  Use to create a NEW application from a natural-language brief —
  point it at an EMPTY directory (the bot `git init`s and commits its
  own scaffold). Prefer feature-dev when a codebase already exists and
  the ask is one feature inside it; prefer app-dev when the deliverable
  IS the application. Pass mode=interview for a spec-first conversation
  when the brief is under-specified; keep the default mode=autonomous
  for a fast free first draft the operator reframes at the draft-review
  gate. A re-run against the generated app evolves it.
- **Triggers**: new-app, greenfield, scaffold, bootstrap, app-from-prompt
- **Tags**: ships-code, git
- **Vars**: `app_prompt` (string), `baseline` (string), `deploy_enabled` (bool), `draft_review` (bool), `max_deploy_retries` (int), `max_draft_loops` (int), `max_interview_turns` (int), `max_passes` (int), `mode` (string), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scratch_dir` (string), `source_issue_ref` (string), `stack` (string), `workspace_dir` (string)
- **Path**: `bots/app-dev/main.bot`

### `bmady` — Bmady

BMAD-METHOD-inspired agile delivery bot. Runs a structured
multi-persona pipeline — Analyst → PM → Architect → Dev → QA —
with a human collaboration gate between every phase. Each gate is
a different kind of decision (free-text elicitation, an
advanced-elicitation option menu, a document approve/reject, a
story multi-select with priority + WIP, a ship/changes/hold
sign-off) so the operator stays in the driver's seat from brief to
commit.

Vehicle for iterion's human-interaction surface: one run exercises
every studio form widget (free-text, radio, select, checkbox
multi-select, numeric, approve/reject).

- **Use when**:
  Use when you want a feature delivered the BMAD way — explicit
  human-approved planning artifacts (analysis, PRD, architecture)
  before any code is written, then an implement → QA → sign-off loop
  you steer at each step. Pick this over feature_dev when you want to
  collaborate on the plan rather than hand off an autonomous run.
- **Triggers**: bmad, agile, plan-then-build, prd, architecture
- **Tags**: planning, ships-code
- **Vars**: `brief` (string, required), `workspace_dir` (string)
- **Path**: `bots/bmady/main.bot`

### `devbox-setup` — Devboxing

Bootstraps a reproducible dev environment for a repository. Detects the
project's languages, runtimes, build + test tools and e2e stack (e.g.
Playwright), then authors a PINNED `devbox.json` (Nix-packaged toolchain)
at the repo root and validates it with `devbox install`. The generated
`devbox.json` is what other iterion bots — and humans — use to run the
project's build / test / e2e in a reproducible toolchain (ADR-017 Tier-2/
Tier-3): once a repo has one, `build_rung` / `regress_rung` / patch_author
run project commands via `devbox run -- …`.

Scope discipline: writes ONLY `devbox.json` (+ `devbox.lock`); never edits
source. Default mode proposes the change in a worktree behind a human gate
(the project's dev environment is consequential — an operator confirms
before it lands).

- **Use when**:
  Run on a repo that has NO `devbox.json` yet (so iterion bots can run its
  build/test/e2e reproducibly), or when its toolchain drifted from what the
  code now needs (new language, runtime bump, added e2e). Produces a pinned
  `devbox.json` + `devbox.lock`; it does not change source.
- **Tags**: env, tooling, ships-code
- **Vars**: `workspace_dir` (string)
- **Path**: `bots/devbox-setup/main.bot`

### `feature-dev` — Featurly

Autonomous end-to-end feature development — one capable agent, its
natural flow, minimal framing. Takes a `feature_prompt` input; the
campaign explores, builds a living todo of slices, and ships the
feature one verified semantic commit at a time (tests included, ADRs
authored for non-trivial decisions). A deterministic build/test gate +
bounded continuation loop re-poke it until the feature is complete and
the tree is green; an opt-in tail pushes the series and opens the
pull request (PR; merge request on GitLab).

- **Use when**:
  Use when an item can be phrased as one feature with a clear,
  externally-visible "done" state (new endpoint, UI affordance, CLI
  flag). Also the route for "build a new bot" work — point
  feature_prompt at the new .bot file to author.
- **Tags**: ships-code, git
- **Vars**: `baseline` (string), `delegation_instructions` (string), `failure_context` (string), `feature_prompt` (string, required), `max_passes` (int), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scratch_dir` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/feature-dev/main.bot`

### `feature-gap-fill` — Fini

Gap-driven feature completer — one capable agent, its natural flow,
minimal framing. The input is a STRUCTURED gap spec ("here is what's
implemented, here is what's missing") rather than a feature description
from zero. The campaign surveys the seams, closes the missing items one
verified commit at a time (preserving what already works), and a
deterministic build/test gate + bounded continuation loop re-poke it
until the gap is closed and the tree is green. Use feature_dev for
greenfield work; use Fini to FINISH an existing partial implementation
without re-architecting what already works.

- **Use when**:
  Run on a type:feature-gap issue created by the adr-cartograph (Adry)
  bot, OR manually via --var gap_spec='<spec>' when an operator wants to
  close a specific gap on a feature. Prefer feature_dev when the work is
  greenfield (no existing partial implementation to preserve).
- **Tags**: ships-code
- **Vars**: `baseline` (string), `gap_spec` (string, required), `max_passes` (int), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scope_notes` (string), `scratch_dir` (string), `workspace_dir` (string)
- **Path**: `bots/feature-gap-fill/main.bot`

### Verify — judge the code, touch nothing

### `assessment` — Assessy

Assesses a repository at the START of a modernisation campaign and writes
the contract the execution bot then carries out: the state of the
repository, the modernisation programme proposed for it, its measured
size, and `.modernize/plan.yaml` itself.

It holds NO knowledge of any language, build tool or runtime. An
always-on agnostic floor measures what any git tree carries; everything
stack-specific is declared in the bundle's `stack-*.md` skills, executed
by a deterministic node for the stacks ONE adaptive agent names, and
verified by a coverage gate that derives its expectations from those same
skill blocks. Adding a stack is
dropping a skill file — no DSL edit.

Two properties are load-bearing and both are gates, never prose. Every
declaration the survey agent writes is re-verified against the tree at a
pinned commit: an unverifiable, duplicated or overlapping declaration is
refused, because a declaration IS a number — declaring one artefact four
times moves the published index a third of the way up the scale, and the
band with it wherever a repository sits near one. And the size letter
is published WITH the identifier and version of the measurement profile
it is relative to; outside that profile's declared domain the bot
publishes the raw measurements and "not applicable" rather than a letter
that does not mean anything.

- **Use when**:
  Use at the beginning of a modernisation campaign, on a repository that
  has no programme contract yet, to produce one. The bot needs a committed
  BRIEF (`.modernize/brief.yaml`) carrying what no tree can state —
  objectives, target versions, support policy, permitted changes, decisions
  already taken. It refuses, named, when the brief is absent: guessing the
  programme is the one thing the contract exists to prevent.
  
  Do NOT use it to EXECUTE the programme — that is the modernisation bot's
  job, gate to gate, under a behavioural net. Do NOT expect an effort
  projection from it: hours per class of lot are calibrated on a measured
  campaign, and the first assessment has none.
- **Vars**: `brief_path` (string), `bundle_skills_dir` (string), `gate_probe_timeout_s` (string), `out_dir` (string), `plan_path` (string), `profile_path` (string), `scratch_dir` (string), `survey_path` (string), `workspace_dir` (string)
- **Path**: `bots/assessment/main.bot`

### `gitops-warden` — Warden

GitOps merge gate. Classifies a merge request's diff against a policy —
image-tag bumps, resource values and non-secret config are simple;
structural changes, secrets, datastores the platform offers managed, CI
and ArgoCD definitions escalate to human review — and publishes the
verdict as one comment plus a `gitops/conformance` commit status. In
enforce mode, a fully-simple verdict ALSO approves the merge request and
arms merge-when-pipeline-succeeds; any doubt, any unparseable diff, any
structural change escalates (fail-closed). The platform knowledge ships
as skills; a repo may tighten or widen the simple class with
review-policy.md (the policy_path var pins the real path) (read from the target branch — an MR editing
its own policy escalates).

- **Use when**:
  Bind to a gitops repository whose merge requests should merge without a
  human when they only bump image tags, resources or non-secret values
  within platform guardrails, and must reach a human otherwise. Pairs with
  review-pr on the same repo (separate gate contexts). Start in dry_run,
  calibrate against real merge requests, then pin mode=enforce per repo.
- **Triggers**: gitops-warden, warden
- **Tags**: code-review, read-only, deploy, git
- **Vars**: `base_ref` (string), `forge_pr_state_url` (string), `forge_publish_token` (string), `forge_publish_url` (string), `gate_context` (string), `gate_enabled` (bool), `head_sha` (string), `max_diff_bytes` (int), `max_diff_files` (int), `merge_method` (string), `mode` (string), `peer_gate_contexts` (string), `peer_gate_poll_seconds` (int), `peer_gate_wait_seconds` (int), `policy_path` (string), `post_to_board` (string), `pr_author` (string), `pr_review_mode` (string), `pr_url` (string), `remove_source_branch` (bool), `render_registry_hosts` (string), `reviewers` (string), `scope_notes` (string), `source_branch` (string), `workspace_dir` (string)
- **Path**: `bots/gitops-warden/main.bot`

### `revi-converse` — Revi (converse)

Conversational sibling of Revi (review-pr). Triggered when an
authorized forge user asks a focused QUESTION on an open pull
request (PR; merge request on GitLab) — `/revi <question>` (e.g.
`/revi why is the SSRF critical?`). Reads the question + the PR
diff against the branch's merge-base, formulates a CONCISE,
GROUNDED answer (a senior code reviewer's follow-up — not a
fresh full review), and posts the answer as a REPLY in the same
discussion thread via the forge_token. Never edits, fixes, or
commits code. When `/revi` is sent without a question, the
webhook handler routes to review-pr for a fresh re-review
instead.

- **Use when**:
  Use when an operator asks a follow-up question on an open PR
  about Revi's earlier findings or the diff itself — clarification,
  rationale, severity justification, alternative fixes. NOT for
  re-reviewing the PR (that is review-pr / Revi), NOT for editing
  code (that is Billy or Featurly), NOT for triaging issues on the
  board.
- **Triggers**: revi-converse, ask, converse
- **Tags**: code-review, conversational, read-only
- **Vars**: `base_ref` (string), `converse_question` (string), `discussion_id` (string), `forge_base_url` (string), `pr_url` (string), `publish_mode` (string), `replier` (string), `thread_anchor_commit` (string), `thread_anchor_line` (string), `thread_anchor_old_line` (string), `thread_anchor_old_path` (string), `thread_anchor_path` (string), `thread_anchor_side` (string), `thread_context` (string), `trigger_note` (string), `workspace_dir` (string)
- **Path**: `bots/revi-converse/main.bot`

### `review-pr` — Revi

Read-only cross-family code reviewer. Reviews the working-tree diff
of the current branch against its base with two independent reviewers
(Claude + GPT), merges and de-duplicates their findings (cross-family
agreement raises confidence), then publishes one issue per finding to
the iterion native kanban board (labelled severity + type +
source:revi) and writes a markdown report. Given a pull-request URL
(PR; merge request on GitLab; --var pr_url), it ALSO posts the findings onto that PR as a real
forge review — inline comments anchored to file:line with
one-click ```suggestion blocks (GitHub / GitLab / Forgejo). Never
edits, fixes, or commits code — that is the improve-loops' job
(Billy / Willy).
Optional TICKET CONFORMANCE: with a tracker API base + a bound
read-only tracker token, it also fetches the ticket(s) the PR
references (Jira, GitHub/GitLab issues) and verifies the diff answers
the demand — per-ticket verdicts in the review, gaps as
"requirements" findings.

- **Use when**:
  Use when you want a PR/branch REVIEWED and its issues surfaced — to
  the board for triage and/or posted directly onto the PR (pass
  --var pr_url) as inline comments + ```suggestion fixes — but NOT
  auto-fixed. Read-only: Revi reports; Billy (branch-improve-loop)
  reviews AND fixes AND commits. Set tracker_api_base (+ bind a
  tracker_token secret) to also have it check the PR against the
  tracker ticket(s) it references.
- **Triggers**: review-pr, pr-review, review
- **Tags**: code-review, read-only
- **Vars**: `base_ref` (string), `fixer_hint` (string), `forge_publish_token` (string), `forge_publish_url` (string), `gate_context` (string), `gate_enabled` (bool), `gate_severity` (string), `max_findings` (int), `mono_family` (string), `post_to_board` (string), `pr_review_mode` (string), `pr_url` (string), `prior_pushback` (string), `publish_mode` (string), `report_path` (string), `review_mode` (string), `review_tier` (string), `scope_notes` (string), `severity_threshold` (string), `source_branch` (string), `ticket_context` (string), `ticket_refs` (string), `tracker_api_base` (string), `tracker_user` (string), `workspace_dir` (string)
- **Path**: `bots/review-pr/main.bot`

### `rgaa-audit` — Acci

RGAA 4.1.2 / WCAG 2.2 AA accessibility audit (read-only) on the ultra11y
engine. The engine's static rules produce the findings — anchored
file:line, one per criterion, reproducible without a model — and hand the
criteria a static pass cannot decide to read-only agents, one batch per
theme, in parallel. The engine's own fold refuses an unjustified verdict,
an uncited conformity or an ungroundable non-conformity by name; the
refusals are re-asked once, then the real audit is folded exactly once. A
second reader puts every stated non-conformity and every landed conformity
on trial; a human gate is one var away. The run writes the dated French
report, the per-page grid when pages were captured, a coverage annex that
names every layer (static, rendered, ledger, adjudication, refutation,
human review, report integrity) as ok, degraded or skipped, and the issue
plan — one board issue per criterion, severity-sorted and capped, filed
verbatim by a transcription judge with no other tool.

The engine is pinned by version AND by the sha256 of its entry file,
fingerprinted before anything of it runs and before every call. A
committed verdict ledger is replayed, never believed: the engine
re-grounds every entry and the stale ones go back to the agents.

- **Use when**:
  Use for a READ-ONLY accessibility conformance pass whose findings must be
  defensible: a dated RGAA (or WCAG) report with a conformance rate the
  engine can stand behind, board issues per criterion, and a ledger that
  makes the next run cheaper. Pre-release review, recurring conformance
  tracking, or a non-regression run after fixes. It reports and files; it
  does not fix — for FIXING, use Willy (whole-improve-loop) with the rgaa
  preset on the issues this bot files.
- **Triggers**: rgaa, wcag, accessibilité, accessibility, a11y, ultra11y
- **Tags**: a11y, read-only
- **Vars**: `batch_size` (int), `board_epic_label` (string), `board_state` (string), `browser_path` (string), `engine_sha256` (string), `engine_size` (int), `engine_version` (string), `exclude_globs` (string), `findings_cap` (int), `force_jsx` (bool), `html_report` (bool), `human_review` (bool), `ledger_path` (string), `max_files` (int), `max_reask` (int), `max_rounds` (int), `post_to_board` (bool), `refute_batch_size` (int), `refute_enabled` (bool), `refuter_budget_share` (float), `rendered` (string), `report_dir` (string), `require_complete` (bool), `run_dir` (string), `scope_globs` (string), `scope_notes` (string), `serve_command` (string), `serve_ready_url` (string), `serve_timeout_seconds` (int), `standard` (string), `undecidable_path` (string), `wave_batches` (int), `workspace_dir` (string)
- **Capabilities**: board.create, board.read
- **Path**: `bots/rgaa-audit/main.bot`

### `rgaa-review` — Inclusion

Read-only RGAA 4.1.2 accessibility review of a pull request, scoped to
its diff so it costs a few criteria, not a whole audit. The pinned
ultra11y engine audits the changed interface files (tsx, jsx, html, vue,
svelte, astro, css, scss), restricts its adjudication worklist to the
criteria the change can affect, and one read-only agent rules on those;
the engine's fold refuses any unjustified verdict. The engine's findings
on the changed lines and the non-conformities the fold accepted are
posted as inline review comments, with a French summary and an
informational `inclusion/rgaa` commit status. A diff that touches no
interface file is answered without any model call.

- **Use when**:
  Use on a pull request whose change touches a user interface, to catch
  the accessibility regressions it introduces before merge — RGAA criteria
  named per comment, anchored file:line, with the engine's remediation.
  It reviews the CHANGE, never the whole application: for a dated
  conformance report of the full product use Acci (rgaa-audit). It reports
  and never fixes, and its status is advisory, not a merge gate.
- **Triggers**: rgaa-review, inclusion, a11y-review, accessibility-review
- **Tags**: a11y, read-only
- **Vars**: `base_ref` (string), `engine_sha256` (string), `engine_size` (int), `engine_version` (string), `exclude_globs` (string), `force_jsx` (bool), `forge_publish_token` (string), `forge_publish_url` (string), `gate_context` (string), `gate_enabled` (bool), `gate_severity` (string), `max_criteria` (int), `package_dir` (string), `pr_review_mode` (string), `pr_url` (string), `run_dir` (string), `scope_notes` (string), `workspace_dir` (string)
- **Path**: `bots/rgaa-review/main.bot`

### `sec-audit-deps` — Depsy

Universal supply-chain malware auditor. Enumerates installed
dependencies per ecosystem (npm/yarn/pnpm, pip/poetry/uv,
go.mod/vendor, …), looks each `(ecosystem, name, version,
checksum)` triple up against a package cache (per-run scratch by
default; point `cache_path` at
`~/.iterion/security-cache/packages.jsonl` for host-wide reuse)
to skip packages that
were already analysed at an acceptable scanner version, runs
language-specific static heuristics on the rest (install-time
hooks, eval, obfuscation, fetch+exec, base64 blobs, init()
side-effects), passes the structured signals to an LLM reviewer
with strict JSON output schema (no-package-malware style),
combines heuristic + LLM scores by `max()`, buckets into
LOW/MEDIUM/HIGH, emits findings to the iterion kanban board and
appends a fresh line to the package cache.

Cross-run memory: cache is host-wide and shared across repos
because a published package version is universal. The
`scanner_version` field lets the bot opportunistically rescan
packages analysed by older versions.

Per-language extensibility: ships JS/TS (npm), Python (pip/poetry)
and Go (modules + vendor/), plus a language-agnostic pass on
embedded binaries and locale anomalies. Add a language by dropping
a `skills/lang-<id>.md` and an entry in the `heuristic_scan`
router.

- **Use when**:
  Use for a READ-ONLY supply-chain audit of installed dependencies:
  post-install triage, malware / typosquat / install-hook detection,
  CVE baseline. Emits findings to the board; does not fix.
- **Tags**: security, supply-chain, read-only
- **Vars**: `bundle_skills_dir` (string), `cache_dir` (string), `cache_path` (string), `cache_ttl_days` (int), `scan_dir` (string), `scanner_version` (string), `scope_notes` (string), `severity_threshold` (string), `workspace_dir` (string)
- **Path**: `bots/sec-audit-deps/main.bot`

### `sec-audit-source` — Seki

Universal source-code security auditor. Detects languages and
frameworks, runs language-specific SAST (semgrep + gosec / bandit /
npm audit) plus language-agnostic scanners (gitleaks for secrets,
trivy fs for filesystem misconfig, semgrep --config=auto), triages
the raw output with an LLM against a finding taxonomy, confronts
candidates against `.sec-audit/fp-known.yaml` to suppress
curated false positives, revalidates surviving candidates through three
independent disprove voters and a deterministic majority, then writes
findings to the iterion native kanban board (one issue per finding,
labelled by severity + type) and exports a markdown summary.

Optional deepsec 2.3.9 ingestion preserves ordered labels, nested
metadata (including the OwnerSummary object) and full preamble /
Finding / Recommendation descriptions through severity sorting and
capping, on both inline and file transports. It requires the deepsec
CLI on PATH plus Node 22+; deepsec_root only points at an optional
reference clone for diagnostics.

Cross-run memory: false positives confirmed by the operator (or by
the revalidate judge after explicit human reasoning) are written
back to `.sec-audit/fp-known.yaml` in the repo so the next
run does not re-surface them. Entries are reviewable + editable by
humans.

Per-language extensibility: ships JS/TS, Go, Python and a
language-agnostic baseline. Add a language by dropping a
`skills/lang-<id>.md` with its `iterion:scanners` block; no
`lang_scan` router or DSL edit is needed.

- **Use when**:
  Use for a READ-ONLY security audit of the source itself (injection,
  SSRF, IDOR, broken auth, hardcoded secrets, crypto misuse,
  deserialisation, path traversal, misconfig). Emits findings to the
  board; does not fix. Pre-release hardening / PR-scope review.
- **Tags**: security, read-only
- **Vars**: `bundle_skills_dir` (string), `confirm_threshold` (int), `context_path` (string), `context_ttl_days` (int), `deepsec_agent` (string), `deepsec_bank_max_bytes` (int), `deepsec_concurrency` (int), `deepsec_model` (string), `deepsec_out` (string), `deepsec_process_limit` (int), `deepsec_root` (string), `diff_base` (string), `enable_deepsec` (bool), `enable_project_context` (bool), `file_filter` (string), `findings_cap_per_file` (int), `force_context_refresh` (bool), `fp_append_policy` (string), `fp_path` (string), `hard_stop_categories` (string), `matchers_dir` (string), `max_fix_per_run` (int), `min_generic_scanners` (int), `patch_attempts` (int), `patch_dir` (string), `records_dir` (string), `records_ttl_days` (int), `remediate` (bool), `remediation_mode` (string), `scan_dir` (string), `scan_dir_ttl_days` (int), `scanner_version` (string), `scope_notes` (string), `severity_threshold` (string), `shard_concurrency` (int), `shard_size` (int), `triage_inline_max_bytes` (int), `workflow_path` (string), `workspace_dir` (string)
- **Path**: `bots/sec-audit-source/main.bot`

### `supply-shield` — Shieldy

Global supply-chain MALWARE shield. PR / push-driven, diff-scoped
sibling of sec-audit-deps (Depsy): it inspects only the dependency
versions a change ADDS or UPGRADES (it diffs the changed lockfiles),
looks each `(ecosystem, name, version, checksum)` triple up against
the host-wide package cache so a version is analysed once and reused
across runs / PRs / repos, and runs language-specific malware
analysis on the rest — js-x-ray AST analysis for npm (the
@nodesecure analyzer the no-package-malware project relied on),
install-hook + SHA-512 checksum-integrity checks, osv-scanner /
trivy CVE baseline, and an LLM deep-read of install scripts /
entry points when heuristics are inconclusive. A deterministic
coverage gate hard-fails when the scanner floor did not run so a
missing analyzer never reads as "0 malware found". Confirmed findings
are reported back onto the PR (merge request on GitLab) via the
native forge API (GitHub / GitLab / Forgejo) — a sticky summary comment, inline review comments,
and a SARIF / code-scanning upload — and emitted to the kanban board.

Cross-run memory: the package cache is shared (a published package
version is the same artifact everywhere), so reports are accessible
across runs. Point `cache_path` at `$HOME/.iterion/security-cache/
packages.jsonl` for host-wide cross-repo dedup.

- **Use when**:
  Use to gate dependency changes on a PR / push for MALWARE
  (install-hook backdoors, obfuscated/encoded payloads, network-exfil,
  typosquat / homoglyph names, supply-chain re-publish). Diff-scoped by
  default; pass scope_mode=full for a whole-tree audit. Reports back on
  the forge and the board; does not fix. For a CVE-focused gate use the
  companion bot supply-shield-cve (Code Red).
- **Tags**: security, supply-chain, read-only
- **Vars**: `base_ref` (string), `bundle_skills_dir` (string), `cache_dir` (string), `cache_path` (string), `cache_ttl_days` (int), `forge_marker` (string), `head_ref` (string), `pr_ref` (string), `report_path` (string), `sarif_dir` (string), `sarif_path` (string), `scan_dir` (string), `scanner_version` (string), `scope_mode` (string), `scope_notes` (string), `severity_threshold` (string), `workspace_dir` (string)
- **Path**: `bots/supply-shield/main.bot`

### `supply-shield-cve` — Code Red

Global supply-chain CVE shield. PR / push-driven, diff-scoped CVE
sibling of supply-shield (Shieldy): same pipeline, but the analysis
axis is KNOWN VULNERABILITIES, not malware. It inspects only the
dependency versions a change adds or upgrades (it diffs the changed
lockfiles), matches each `(ecosystem, name, version)` against the
advisory databases via a universal lockfile CVE floor (trivy fs +
osv-scanner, no install needed) plus the per-ecosystem SCA scanners
(npm audit / pip-audit / govulncheck), validates each advisory
against the resolved version (affected range / fixed version / Go
reachability) with an LLM reviewer, and reports confirmed CVEs back
onto the PR (merge request on GitLab) via the native forge API
(sticky comment, inline
review, SARIF / code-scanning) and the kanban board. A deterministic
coverage gate hard-fails when the CVE floor did not run so a missing
scanner never reads as "0 CVEs found".

Cross-run memory: verdicts are cached as `kind: cve` lines with a
short TTL + `advisory_db_date`, because a clean-today version can gain
a CVE tomorrow as advisories land. Point `cache_path` at
`$HOME/.iterion/security-cache/packages.jsonl` for host-wide dedup.

- **Use when**:
  Use to gate dependency changes on a PR / push for KNOWN CVEs
  (vulnerable transitive/direct pins, advisories with an available fix).
  Diff-scoped by default; pass scope_mode=full for a whole-tree CVE
  baseline. Reports back on the forge and the board; does not fix. For a
  MALWARE-focused gate use the companion bot supply-shield (Shieldy).
- **Tags**: security, supply-chain, read-only
- **Vars**: `base_ref` (string), `bundle_skills_dir` (string), `cache_dir` (string), `cache_path` (string), `cache_ttl_days` (int), `forge_marker` (string), `head_ref` (string), `pr_ref` (string), `report_path` (string), `sarif_dir` (string), `sarif_path` (string), `scan_dir` (string), `scanner_version` (string), `scope_mode` (string), `scope_notes` (string), `severity_threshold` (string), `workspace_dir` (string)
- **Path**: `bots/supply-shield-cve/main.bot`

### Harden — strengthen what exists

### `branch-improve-loop` — Billy

Branch-scoped REVIEW-AND-IMPROVE campaign — one capable agent, its natural
flow, minimal framing. Reviews and improves the changes THIS branch
introduces over base_ref (default "main"): reads the diff
`git diff $(git merge-base base_ref HEAD)` (merge-base vs WORKING TREE, so a
prior pass's uncommitted fixes stay visible), finds the REAL issues the
change introduces or leaves (bugs, regressions, missing/weak tests, unhandled
errors, quality problems IN THE DIFF), and improves them — committing each
fix in stride with a semantic message. It does NOT re-litigate code the
branch didn't touch. A deterministic, stack-agnostic build/test gate
re-checks the tree after each pass (the anti-Goodhart truth oracle: the agent
can't self-certify); RED routes back with the failure log, green + branch
clean converges. git IS the durable state — an interrupted / budget-capped
run keeps every committed fix, and a re-dispatch re-runs the campaign. Bounded
by a max_passes cap. An optional PR path (merge request on GitLab) ships the
series of per-pass commits.
Sibling of whole-improve-loop v2 (ADR-058). See
docs/references/productive-session-patterns.md.

- **Use when**:
  Use when an existing branch/PR needs a rigorous review + fix + commit before
  merge. Scopes to the diff base_ref...HEAD (measured against the working tree)
  and commits each fix as a semantic commit in stride; pass base_ref for a
  non-main integration base. One capable agent reviews the branch diff and
  improves what it finds, converging when a fresh re-review is clean and a
  deterministic build/test gate is green. For a whole-codebase (not
  branch-scoped) cross-cutting improvement, use whole-improve-loop instead.
- **Tags**: ships-code, code-review
- **Vars**: `base_ref` (string), `baseline` (string), `delivery_reserve_floor_minutes` (int), `delivery_reserve_ratio` (float), `forge_delivery_preflight_url` (string), `forge_pr_state_url` (string), `forge_publish_token` (string), `forge_publish_url` (string), `gate_context` (string), `gate_enabled` (bool), `max_passes` (int), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `pilot` (string), `plan_budget_ratio` (float), `plan_large_diff_lines` (int), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `pr_url` (string), `prior_review` (string), `push_branch` (string), `scope_notes` (string), `scratch_dir` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/branch-improve-loop/main.bot`

### `dep-update-guard` — Vetty

Reactive security + alignment guard for automated dependency-update
PRs (Dependabot / Renovate). Triggered per PR, on the bot's own
branch, Vetty: (1) audits the bump for supply-chain risk — known
malware, typosquats, compromised-maintainer signals, and CVEs
introduced vs resolved; (2) aligns the consuming code to any
breaking change (a JS/TS lib API, Helm chart values, a Go module,
…); (3) proves reliability through a DETERMINISTIC build/test gate
(the real exit code of the repo's own commands — the only path to
commit); (4) commits the alignment back onto the PR branch and posts
a complete review comment with the verdict and evidence; and (5)
escalates to a human when a structuring architectural decision is
required. It never merges past a required check: unless auto-merge
arming is explicitly enabled, the merge stays a human call.

Stack-agnostic by construction: the per-ecosystem scanner and
build/test knowledge lives in the skills (package-managers,
dependency-pr-guard), and one adaptive agent reads them and adapts
to whatever repo the PR targets; deterministic gates verify the
audit ran and the build is green before anything is committed.

- **Use when**:
  Use to guard a repository's automated dependency-update PRs. Enable
  it on a repo via the studio Integrations flow with author filtering
  to the dependency bots — it then reacts to each Dependabot/Renovate
  PR, posts a security + alignment verdict, and commits any code
  alignment onto the PR branch. Not for human PRs (use Revi /
  review-pr), and not for proactively opening update PRs (that is
  Renovacy / secured-renovacy).
- **Tags**: deps, security, ships-code
- **Vars**: `arm_automerge` (bool), `automerge_method` (string), `automerge_on_unstable` (string), `automerge_settle_s` (int), `base_ref` (string), `carry_max_age_h` (int), `continuity` (bool), `forge_delivery_preflight_url` (string), `forge_publish_token` (string), `forge_publish_url` (string), `gate_context` (string), `gate_enabled` (bool), `max_fix_iterations` (int), `post_to_board` (bool), `pr_author` (string), `pr_url` (string), `respect_human_arming` (bool), `scope_notes` (string), `scratch_dir` (string), `verify_cgroup_root` (string), `verify_cpus` (int), `verify_mem_per_job_mib` (int), `verify_timeout_s` (int), `workspace_dir` (string)
- **Path**: `bots/dep-update-guard/main.bot`

### `e2e-coverage` — Endy

Autonomous end-to-end coverage completion — one capable agent, its
natural flow, minimal framing. Points at an application (or one
feature family of it via `target`), inventories its FEATURES from the
outside (docs, CLI surface, API routes, configuration, grammar),
maintains a committed feature×coverage MATRIX, and closes each gap
with a real, deterministic e2e test written in the repo's OWN harness
and conventions — one `test(e2e):` commit per feature, the matrix row
flipped in the same commit.

Anti-façade by design: the success metric is NOT a green table — it
is features whose regression would fail a test before shipping. The
campaign's contract enforces the feature-level mutation test (break
the feature ⇒ the test must fail) and forbids stub-echo tests,
harness-only tests, no-invariant tests and borrowed claims; a
deterministic gate re-runs the repo's own suite AND parses the
matrix, grep-verifying every covered row's cited test (an orphan
claim is a red gate). Deterministic-first: a CI-runnable test beats
an opt-in/live one; features that genuinely need a live external are
marked covered-live or excluded WITH the reason — never silently
skipped.

Stack-agnostic: how to enumerate features, find the repo's own e2e
harness, and write each test lives in the bot's skills, not in the
workflow — so adding a language or harness style needs no DSL edit.

- **Use when**:
  Use when an application needs its e2e/anti-regression net completed —
  a repo with features that only have unit tests (or none), a grown
  codebase whose e2e suite lags the feature surface, or as a recurring
  audit that keeps a feature×coverage matrix honest. Endy writes and
  commits deterministic e2e tests plus the matrix; it does not change
  product behaviour.
  
  Do NOT use to deepen unit/integration coverage of a code area (that
  is Testy / test-coverage), to review a branch (Billy), or to build a
  behavioural golden-master oracle for an existing app's outputs (that
  is Goldy / golden-master — reference recordings, not feature e2e
  tests). Endy's axis is the FEATURE-level e2e completeness of the
  whole application, made checkable by the matrix.
- **Triggers**: e2e, e2e-coverage, end-to-end, coverage-matrix, e2e-tests, regression-net, feature-coverage
- **Tags**: tests, ships-code
- **Vars**: `baseline` (string), `matrix_path` (string), `max_passes` (int), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scratch_dir` (string), `target` (string), `workspace_dir` (string)
- **Path**: `bots/e2e-coverage/main.bot`

### `golden-master` — Goldy

Builds a behavioural non-regression net for an EXISTING application, and
PROVES it is not blind. Records what the app observably does (HTTP responses
across a representative catalogue, per persona), canonicalises away what is
volatile, and commits the references into `.golden-master/` in the target
repo. The part that makes it worth having: a deterministic mutation
counter-test. Known divergences are injected one at a time and the oracle
MUST see every one of them, while a no-op mutation MUST leave it silent —
the first kills a blind judge, the second kills a hysterical one. A sealed
held-out set, never shown to the hardening loop, is scored exactly once at
the final gate so the oracle cannot be tuned to pass its own training set.
The gate is a pure conjunction computed in shell and expressions, never by
an LLM: no lane may be blind, no mutant may be invalid, no collateral drift,
and the held-out set must be fully detected. An aggregate score is not
allowed to average a blind lane away. Emits `verify-oracle.sh` (one entry
point for CI and for humans) and `REPORT.md`. Repo-agnostic: it knows
nothing about any language or framework — the app's toolchain comes from the
target repo's own devbox/devcontainer.

- **Use when**:
  Use BEFORE modernising, migrating or refactoring an existing application
  whose test suite is thin, absent, or untrusted — the net you put underneath
  the work so a behavioural change cannot pass unnoticed. Typical trigger: a
  framework/runtime/database migration is planned and nothing today would
  detect an iso-functionality break. Also use to AUDIT an existing golden
  master or approval-test suite: point it at one and the mutation counter-test
  reports which references are provably blind. Do NOT use it to write unit
  tests for new code (that is a test-coverage bot's job), and do NOT use it to
  encode intended behaviour — it records the status quo, bugs included, which
  is exactly what a migration must preserve.
- **Tags**: tests, ships-code
- **Vars**: `adversarial` (bool), `max_passes` (int), `min_corpus` (int), `mutation_floor` (int), `oracle_dir` (string), `scratch_dir` (string), `source_issue_ref` (string), `surface_scope` (string), `workspace_dir` (string)
- **Path**: `bots/golden-master/main.bot`

### `instrument` — Obsy

Observability instrumentation campaign — one capable agent wires a
repo for error tracking and standardized logs, one verified semantic
commit at a time. `scope` is an open family list: *errors* (an SDK
speaking the Sentry DSN protocol — Sentry AND GlitchTip — enabled
only when the DSN env var is set, loud non-fatal init, release/
environment tags, capture at process seams, flush on shutdown,
scrubbing), *logs* (ONE central logging seam — extended, never
replaced — leveled + structured, JSON by default on production
surfaces, error→event / warn→breadcrumb coupling into the tracker),
and opt-in *tracing* (Sentry-first transactions/spans, env-tunable
sampling). A deterministic build/test gate + bounded continuation
loop re-poke the campaign until every requested family is fully
wired, tested and documented; an opt-in tail opens the pull request.

- **Use when**:
  Use to instrument a repository for observability: add Sentry/
  GlitchTip-compatible error tracking, standardize logging onto one
  structured lib with JSON output in production, or both (default
  scope "errors,logs"; add "tracing" explicitly for performance
  traces). Point repo-specific arbitrations (which module to extend,
  which seams to wire) through `mission_notes`. Not the route for
  general feature work (feature-dev) or for building dashboards —
  this bot wires the emission side only.
- **Tags**: observability, ships-code
- **Vars**: `baseline` (string), `dsn_env_var` (string), `max_passes` (int), `mission_notes` (string), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `scope` (string), `scratch_dir` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/instrument/main.bot`

### `modernize` — Morphy

Carries a repository through a programme of modernisation LOTS — steps whose
entry and exit are both deterministic gates — one gate-to-gate step at a
time. The unit of work is the lot, not the package: a dependency pipeline
whose failure path is "revert this package and continue" cannot express "the
runtime moved and nine hundred files went with it".

It holds NO knowledge of any build tool or runtime. Every command it runs is
declared in the target repository's own `.modernize/plan.yaml`, which keeps
the bot universal and lets a human audit the programme without reading it.

A lot is done if and only if four things hold together, as a conjunction and
never as a score: its declared exit_gate exits 0 on HEAD, the repository's
own suites declared once in the contract pass, the behavioural oracle replays
green, and NOT ONE line changed under the oracle's reference directory. That
last check is the separation of powers, verified in git
rather than trusted — the party that changes the code must not be able to
redefine what judges it, because a golden master dies by re-baselining. The
`status` field an agent writes is read as a bookmark and never as evidence.

- **Use when**:
  Use to execute a planned modernisation — toolchain, runtime, framework or
  datastore — on a repository that ALREADY has a behavioural non-regression
  net. Build the net first (see the golden-master bot): this bot refuses to
  call a lot done without one, because a green build proves the code compiles
  and never that it still behaves.
  
  Do NOT use it for routine dependency bumps — that is a dependency-upgrade
  pipeline's job, and its per-package revert semantics are the right ones
  there. Do NOT use it to decide WHAT to modernise: the programme is a human
  decision recorded in the contract, and the lot DAG in particular encodes
  compatibility knowledge that cannot be re-derived from the tree.
- **Tags**: ships-code, upgrade
- **Vars**: `campaign_elapsed_s` (float), `campaign_lot_room_s` (int), `campaign_wall_s` (float), `extend` (bool), `max_passes` (int), `only_lot` (string), `plan_path` (string), `reanchor` (bool), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/modernize/main.bot`

### `secured-renovacy` — Renovacy

Multi-stack agentic dependency upgrade pipeline. Updates every kind of
dependency (libs, languages, frameworks, devops, ci_cd) across every
recognised package ecosystem, aligns consuming code on breaking
changes, cross-references CVE feeds, and runs heuristic malware
detection on the new versions + transitively-introduced libs. Phase 2
closes with ONE review campaign over the run's cumulative diff,
gated by a deterministic build/test verify (ADR-058) — fixes land as
in-stride commits until the diff is clean and the tree is green.

- **Use when**:
  Use when dependency risk is the priority: CVE alerts, stale
  lockfiles, version bumps. MUTATES dependency manifests/lockfiles and
  aligns consuming code on breaking changes. Ask before running with
  major_policy: attempt.
- **Tags**: deps, upgrade, ships-code
- **Vars**: `bundle_skills_dir` (string), `fix_loop_default` (int), `fix_loop_major` (int), `major_policy` (string), `max_families_per_run` (int), `max_packages_per_run` (int), `max_review_passes` (int), `override_install_cmd` (string), `override_upgrade_cmd` (string), `scope` (string), `scratch_dir` (string), `update_scope` (string), `user_prompt` (string), `workspace_dir` (string)
- **Path**: `bots/secured-renovacy/main.bot`

### `security-posture` — Yellow Card

Keeps a repository's security posture in view, every week. It reads the
open code-scanning and Dependabot alerts of the default branch, and the
alerts that left since its last run, through the iterion server: the run
never holds a credential that reads or changes alerts. It compares them
with what it saw last week and triages ONLY what changed, in one LLM
pass over a bounded batch (most severe first). An unchanged week costs no
LLM call.

What it does with a classification:
- a test fixture or a false positive becomes a dismissal with a factual
  reason (`false positive`, `used in tests`, `inaccurate`, `not_used`):
  proposed in `dry_run`, made by the server in `enforce`. A critical or
  unrated alert is never dismissed, and a dismissal is made only while
  every file the triage cited is unchanged on the default branch;
- a deprecated component, a real alert that needs a decision, or an alert
  it cannot classify becomes a board issue for a person;
- the whole picture goes to one pinned posture issue: counts by tool and
  severity, the scanners that went quiet, and this run's decisions.

Its memory is a state branch of the repository (`iterion/state/security-posture`),
leased at the start of a run so two runs never interleave.

- **Use when**:
  Enable on a GitHub repository whose code scanning or Dependabot alerts
  pile up unread. It needs a GitHub App connection whose App holds "Code
  scanning alerts" and "Dependabot alerts" (read for `dry_run`, read and
  write for `enforce`), approved by the organization
  (docs/forge-security-alerts.md). It starts in `dry_run`: it proposes
  dismissals in its report and makes none. A team admin switches the
  schedule row to `enforce` (`security_alerts_mode`), never the manifest.
  Declare the scanners you expect (`expected_channels`) so a scanner that
  stops reporting is noticed.
- **Tags**: security, scheduled, board, triage
- **Vars**: `board_label` (string), `expected_channels` (json), `forge_dismiss_alerts_url` (string), `forge_publish_token` (string), `forge_security_alerts_url` (string), `github_api_url` (string), `max_triage_per_run` (int), `repo` (string), `report_issue_title` (string), `scratch_dir` (string), `security_alerts_mode` (string), `stale_after_days` (int), `state_branch` (string)
- **Path**: `bots/security-posture/main.bot`

### `test-coverage` — Testy

Autonomous test-coverage augmentation — one capable agent, its natural
flow, minimal framing. Points at a target area (a path, package, or
free description — or nothing, in which case Testy picks the
lowest-coverage / most-critical / most-recently-changed code itself),
builds a living todo of coverage gaps, and closes them one verified
`test:` commit at a time with the repo's OWN test framework.

The operator chooses which test types to add via checkboxes (unit /
integration / e2e) plus a free-text field for any other kind
(property-based, contract, snapshot, smoke, performance, …). When
nothing is checked, Testy chooses the types that fit the code and the
repo's conventions.

Anti-façade by design: the success metric is NOT coverage percentage
— it is meaningful tests that would CATCH A REAL REGRESSION. The
campaign's contract enforces the mutation test (a test must fail if
the code under test were stubbed broken) and forbids zero-assertion
tests, tautologies, unverified snapshots and over-mocking; a
deterministic gate proves the repo's own suite still passes AND that
genuinely-new test code actually landed in the diff.

Stack-agnostic: how to detect the test runner, where tests live, and
how to write each test type idiomatically lives in the bot's skills,
not in the workflow — so adding a language needs no DSL edit.

- **Use when**:
  Use when a repo (or a specific area of it) is under-tested and needs
  REAL tests added — a thin-coverage package, a critical path with no
  tests, freshly-landed code that shipped without them. Testy writes
  and commits the tests (semantic `test:` commit on cross-family
  approval); it does not change product behaviour.
  
  Do NOT use to review an existing branch/PR (that is Billy /
  branch-improve-loop) or to build a new feature (that is Featurly /
  feature-dev — though feature-dev already writes tests for the feature
  it ships). Testy's job is coverage of code that already exists.
- **Triggers**: test, tests, testing, coverage, test-coverage, unit-test, add-tests, augment-tests
- **Tags**: tests, ships-code
- **Vars**: `baseline` (string), `extra_test_kinds` (string), `max_passes` (int), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scratch_dir` (string), `target` (string), `test_e2e` (bool), `test_integration` (bool), `test_unit` (bool), `workspace_dir` (string)
- **Path**: `bots/test-coverage/main.bot`

### `whole-improve-loop` — Willy

Whole-codebase improvement CAMPAIGN on one axis — one capable agent, its
natural flow, minimal framing. `improvement_prompt` is THE AXIS: one
determined improvement applied everywhere it applies (e.g. "split every file
over 600 lines into cohesive units", "converge duplicated X onto a shared
helper", "make error handling use pattern Y"). It is a refactoring-campaign
engine, not a scanner. A single adaptive agent (claude_code, full tools,
whole-repo context) works exactly as in a productive human session: a LIVING
todo list born from a brief exploration (never frozen upfront phases), and
for each site the repeated unit locate → smallest change → build → test →
COMMIT, ~a few edits per commit, validation BEFORE the commit, committing
each site AS it finishes (never batch). A deterministic, stack-agnostic
build/test gate re-checks the tree after each pass (the anti-Goodhart truth
oracle: the agent can't self-certify); RED routes back to the agent with the
failure log to fix what it broke, green + axis-complete converges. git IS the
durable state — an interrupted / budget-capped run keeps every committed
site, and a re-dispatch re-runs the campaign, which reads `git log` and
continues (no worklist/cursor scratch). Bounded by a max_passes cap so a
pathological axis terminates. An optional PR path (merge request on
GitLab) ships the series of per-pass commits. Supersedes the v1 axis-sweep (ADR-057). See
docs/references/productive-session-patterns.md.

- **Use when**:
  Use on EXISTING code to apply one determined, cross-cutting improvement AXIS
  across the whole codebase, site by site — the campaigns a human runs as a
  todo-list + frequent incremental commits (split the largest files, converge
  N call sites onto a shared primitive, make a pattern consistent everywhere).
  Pass the axis as improvement_prompt (empty = it picks the single
  highest-value cross-cutting improvement it can name). One capable agent
  commits each site in stride and the run converges when the agent reports the
  axis fully applied and a deterministic build/test gate is green, so long runs
  always leave landed, reviewable commits. For an open-ended "find whatever is
  wrong" production-readiness audit (no single axis), point a review-loop bot
  at the tree instead — this bot needs an axis to sweep.
- **Tags**: ships-code, code-review
- **Vars**: `baseline` (string), `improvement_prompt` (string), `max_passes` (int), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `plan_phase` (string), `plan_review` (string), `plan_review_policy` (string), `scope_globs` (string), `scope_notes` (string), `scratch_dir` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/whole-improve-loop/main.bot`

### Document — align words with code

### `adr-cartograph` — Adry

Observes the code-as-implemented and produces committable ADR markdown
(Nygard format) in docs/adr/ — one capable agent over a deterministic
drift manifest, minimal framing. Every ADR is a "constat" recording
the decision the code embodies (decision-vs-mechanic three-check dam
against ADR-spam), authored one `docs(adr):` commit at a time in
stride. Also surfaces feature-completeness gaps.

Idempotent: the manifest re-globs the live ADR directory each pass,
so a converged tree yields no drift, no commits, and a fast exit; the
sha-cache pre-verifies unchanged entries across runs.

Read-only on code — a deterministic scope gate fails the run if
anything outside docs/adr/*.md changed. Handoffs: files
type:adr-rechallenge issues (aged ADRs) and type:feature-gap issues
(medium/high gaps) to the board inbox.

- **Use when**:
  Run after a code-mutating session (feature_dev, branch-improve-loop,
  bmady) lands non-trivial decisions, before a release, or on a nightly
  cadence to keep docs/adr/ honest against the code. Use
  --var rechallenge_after_days=90 to invite re-challenge on ADRs older
  than that.
- **Tags**: docs, architecture, ships-code
- **Vars**: `adr_dir` (string), `audit_cache_path` (string), `baseline` (string), `bundle_self_path` (string), `code_scope_globs` (string), `coverage_target_pct` (int), `diff_since` (string), `excluded_dirs` (string), `issue_id` (string), `max_passes` (int), `rechallenge_after_days` (int), `scope_notes` (string), `scratch_dir` (string), `workspace_dir` (string)
- **Path**: `bots/adr-cartograph/main.bot`

### `docs-refresh` — Doki

Documentation alignment bot — one capable agent + a mission + truth
gates only. Converges the documentation, exhaustively, to the
actual current state of the repo: docs follow code, exhaustively —
never the reverse. Both halves are doc-side: it REPAIRS stale
documentation (mismatched claims, dead links, drifted invocations,
outdated examples), and it WRITES the missing documentation
(undocumented capabilities, surface, and code areas). Every edit
lands as a `docs(scope):` commit in stride; code is never touched.
When a repo has NO documentation yet, it bootstraps an initial doc
set (configurable docs_dir, default "docs") authored from the code,
then refreshes it through the same campaign. Documented claims that
read as deliberate, unfulfilled AMBITIONS are neither deleted nor
aligned-down: they are recorded and reported in the PR body under
"Unfulfilled documented promises".

The determinism is TRUTH-only: a deterministic scope gate fails the
run if anything outside the doc writeable-set (`.md`) changed, and
convergence is that scope gate ∧ the campaign's honest docs_aligned
contract — nothing else. (A docs-only change cannot affect the
repo's build, so there is no build/test gate.) A deterministic scan
still
runs each pass, but as an ADVISORY hints producer (missing paths,
dead links/anchors, unmentioned code areas, telemetry): help the
agent is free to use, contradict, and explore beyond — never an
obligation. The dismissals ledger and promises ledger persist the
agent's own adjudications across passes (memory, never a cage).

Opt-in delivery: open_mr=true pushes the alignment series and opens
one PR/MR at the end of the run (gated by a deterministic push-
credential probe) — required for repo-targeted cloud runs, whose
clone is ephemeral.

The bot ships 7 skills capturing the discipline: docs-refresh
(playbook), doc-mismatch-taxonomy, doc-enrichment,
doc-scope-enumeration, anti-facade-fix-rules,
doc-verification-checklist, forge-mr-create.

- **Use when**:
  Use when README / AGENTS.md / CLAUDE.md / docs/**/*.md / bundled skills are
  stale versus the code, before a release, or whenever a survey flags
  code↔doc drift — or when parts of the repo (capabilities, whole
  subsystems) are simply UNDOCUMENTED and the docs should converge to
  the actual state of the repo — or when a repo has NO docs yet and
  needs an initial set authored from the code. Fixes and writes the
  DOCS only (never code logic) and commits.
- **Tags**: docs, ships-code
- **Vars**: `base_ref` (string), `bundle_self_path` (string), `context_git` (string), `context_jira_base` (string), `context_jira_board` (string), `context_jira_project` (string), `context_jira_user` (string), `diff_since` (string), `dismissed_path` (string), `doc_globs` (string), `docs_dir` (string), `excluded_dirs` (string), `llm_backend` (string), `max_hints` (int), `max_passes` (int), `mode` (string), `mr_base` (string), `mr_branch` (string), `open_mr` (bool), `pr_url` (string), `scope_notes` (string), `scratch_dir` (string), `source_branch` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/docs-refresh/main.bot`

### `product-docs` — Prody

Functional documentation bot — one capable agent writes and maintains
the BUSINESS-AUDIENCE documentation of a product ("what it does for
its users") inside a DEDICATED documentation repository, grounded in
the source code of the N repositories a product catalog names.

It resolves the product from a catalog YAML (`catalog_path` +
`product_id`), shallow-clones every source repo out of the docs
worktree, redacts secret-bearing files from those clones, then reads
what the sources actually implement — user-facing templates, i18n
catalogs, form and validation rules, routes, API contracts, any
framework — and writes the product's pages: a hub per user role or
journey, one sub-page per step. Every page lands as its own
`docs(...)` commit carrying a `Bot: product-docs` trailer and a
`Product-Docs-Sources: <repo>@<sha>` trailer recording exactly which
source commits it was written against.

Sourced facts or `[à confirmer]` — never an invented business rule.
Human-validated prose is preserved and touched only where the code
contradicts it. A repository it could not clone is declared as a hole
in the report, never documented from inference.

The determinism is TRUTH-only: a scope gate fails the run if anything
outside `<product_dir>/**/*.md` changed, an EDITORIAL LINT gate fails
it if a published page still carries working notes, an
EXHAUSTIVENESS gate fails it if the product carries a golden-master
net and the pages do not account for it, and convergence is those
three gates ∧ the campaign's honest `docs_aligned` contract — nothing
else. A deterministic scan runs each pass as an ADVISORY hints
producer (dead links, orphan pages, catalog surfaces no page
covers): help the agent is free to contradict, never an obligation.

EXHAUSTIVENESS IS NOT THE AGENT'S WORD. When the product commits a
golden-master net, `coverage_check` reads its feature inventory and
its capture corpus and refuses five ways, each cause named: a
documented screen the net never saw, an inventoried feature no page
documents, an exclusion the pages do not name as one, a chapter
naming no reference it restitutes, and an inventory or a
documentation too empty to judge. Without a net the node is inert
and the bot is exactly the one it was.

EDITORIAL SOVEREIGNTY: the bundle ships generic default editorial
skills in French (documentary model, GitBook blocks, glossary, tone),
but when the docs repo publishes its own `.product-docs/*.md` those
are authoritative and override the defaults. The product team owns
its editorial line; the bot brings a default, not a house style.

Opt-in delivery: open_mr=true pushes the page series and opens ONE
pull request at the end of the run — as a DRAFT by default, because
functional documentation is validated by the product owners on the
forge and marking it ready is their act, not the bot's. publish=true
additionally builds the pages into a static site, packages it as a
container image and puts it live through the operator-attached
`deploy-target` skill, then verifies the URL from outside.

- **Use when**:
  Use to generate or maintain the FUNCTIONAL, non-technical
  documentation of a product — what it does for its users, role by
  role and journey by journey — when that documentation lives in its
  OWN repository and the code lives in one or more OTHER repositories
  named by a product catalog. Run it in the docs repo with
  `catalog_path` + `product_id`. It writes `.md` under the product's
  directory only, and never touches the source repositories.
  
  NOT for technical documentation living next to the code (that is
  docs-refresh / Doki, which aligns a repo's own README / docs/ in
  place), and NOT for a technical knowledge wiki (that is wiki-gen /
  Wikky, which owns a `wiki/` tree in the code repo). The
  distinguisher is the AUDIENCE first — a product's users, not its
  developers — and the topology second: docs repo here, N source
  repos there.
- **Triggers**: product-docs, functional-docs, doc-produit
- **Tags**: docs, ships-code
- **Vars**: `catalog_path` (string), `clone_depth` (int), `coverage_citation_close` (string), `coverage_citation_open` (string), `coverage_exclusions_heading` (string), `coverage_max_anchorless` (int), `coverage_min_prose` (int), `coverage_no_anchor_marker` (string), `coverage_placeholders` (string), `coverage_routes_file` (string), `coverage_routes_probe_timeout` (int), `diff_since` (string), `dismissed_path` (string), `editorial_dir` (string), `extra_forbidden_headings` (string), `lint_rules` (string), `max_hints` (int), `max_passes` (int), `mode` (string), `mr_base` (string), `mr_branch` (string), `mr_draft` (bool), `open_mr` (bool), `oracle_dir` (string), `product_id` (string), `publish` (bool), `publish_base_url` (string), `publish_image` (string), `publish_registry_user` (string), `publish_slug` (string), `publish_tools_ref` (string), `scope_notes` (string), `scratch_dir` (string), `secret_globs` (string), `source_issue_ref` (string), `workspace_dir` (string)
- **Path**: `bots/product-docs/main.bot`

### `wiki-gen` — Wikky

Wiki generator — one capable agent builds and incrementally maintains
a navigable, Open-Knowledge-Format wiki for whatever repository it is
pointed at, in any language. It surveys the code, plans the concept
pages and their relationships, and writes a structured wiki tree
(architecture/, workflows/, domain/, …) under wiki/ with a quickstart
entrypoint — every claim grounded in the source, never invented.

Deterministic by construction: after each authoring pass a tool
regenerates every directory index from the pages' frontmatter, and a
validator gate fails the run on invalid OKF frontmatter, a dead
intra-wiki link, or any write outside the wiki tree — so the agent
cannot rubber-stamp a broken or hallucinated wiki. A persistent,
out-of-tree git_head cache lets a scheduled run skip entirely when the
wiki is already current for the exact commit.

The OKF output (type-only-required YAML frontmatter + Markdown links as
concept-relationship edges) is a standard, tool-agnostic interchange
format, directly ingestible by a knowledge-graph explorer.

Ships 2 skills: wiki-authoring (the operating playbook) and okf-format
(the frontmatter + link-graph contract the validator enforces).

- **Use when**:
  Use to bootstrap a navigable wiki for a repository that has none, or to
  keep an existing wiki/ tree current as the code evolves (nightly, or on
  demand). Wikky OWNS the wiki/ tree and writes only there — it never
  edits source. Reach for Doki (docs-refresh) instead when the goal is to
  fix a repo's EXISTING hand-authored docs (README/docs/**) against the
  code, editing them in place.
- **Tags**: docs, ships-code
- **Vars**: `bundle_self_path` (string), `code_scope_globs` (string), `excluded_dirs` (string), `issue_id` (string), `max_passes` (int), `okf_version` (string), `scope_notes` (string), `wiki_cache_path` (string), `wiki_dir` (string), `workspace_dir` (string)
- **Path**: `bots/wiki-gen/main.bot`

### Operate — run the delivery machinery

### `feed-watch` — Vigie

Universal feed-watch + digest bot (Huginn-style veille pipeline as a
single bot). Two run modes over one file-backed state in the target
workspace, selected with --var mode=:

collect (zero-LLM — runs with no LLM credential): polls every
configured RSS/Atom/RDF feed with a stdlib parser, dedups against a
per-category seen-items FIFO (ids + urls, cross-source), and queues
the fresh items in pending.jsonl.

digest (one LLM step): snapshots a category's queue (empty queue →
done at zero cost), then an editorial agent groups same-story items,
web_fetches the top articles to ground the takeaways, semantically
dedups against the previously sent digests, ranks by importance and
writes ONE chat-ready markdown message; a deterministic tool POSTs it
to the configured Mattermost/Slack incoming webhooks and clears
exactly the digested items from the queue. A digest above a sink's
per-message budget is delivered as consecutive numbered messages, so
the channel gets all of it rather than a cut version.

Everything workspace-specific (categories, feeds, editorial guidance
and language, webhook sinks, cadences) lives in the target repo's
config file (default feed-watch.json) + the `webhooks` secret — no
feed, prompt language or channel is baked into the bot. Requires
python3 (stdlib only) on the execution host.

Hardened against untrusted config: the editorial guidance feeds the LLM
behind a permission gate (WebFetch-only, so an injected prompt can't
reach a shell or the mounted secrets), a deterministic link firewall
rejects any digest URL not drawn from the collected items, and feed
fetching refuses private/loopback/metadata addresses and non-http(s)
schemes by default (opt into internal feeds with
--var allow_private_feeds=true on a trusted deployment).

- **Use when**:
  Use to run a recurring technology/news watch over RSS/Atom feeds with
  LLM-synthesized digests delivered to chat (Mattermost/Slack incoming
  webhooks): schedule `mode=collect` runs to poll feeds cheaply
  (zero-LLM), and per-category `mode=digest` runs (daily/weekly) to
  synthesize and deliver. Replaces a Huginn RSS → dedup → digest → LLM
  → webhook scenario one-for-one. Not for one-shot research questions
  (use a plain research bot) and it never edits code.
- **Tags**: scheduled
- **Vars**: `allow_private_feeds` (bool), `category` (string), `config_path` (string), `dry_run` (bool), `fetch_timeout_secs` (int), `max_digest_items` (int), `max_items_per_feed` (int), `max_message_chars` (int), `max_messages` (int), `mode` (string), `scratch_dir` (string), `silence_alert_days` (int), `state_commit` (bool), `state_dir` (string), `workspace_dir` (string)
- **Path**: `bots/feed-watch/main.bot`

### `issue-triage` — Right Direction

Lightweight single-shot card triage. ONE cheap read-classify-stamp
agent: reads a fresh board card, classifies it against the generated
bot catalog's decision tree, stamps the handler bot on the card
(typed Bot field via set_bot) plus vocabulary-consistent labels, and
leaves a one-paragraph routing comment. The card STAYS in inbox —
launching is the operator's drag to Ready (the dispatcher claims the
stamped bot). No confident fit → needs-manual-triage, Bot unset.
Auto-fires via the trigger spine on cards carrying triage:auto
(consumed one-shot); re-add the label to re-triage.

- **Use when**:
  Never dispatch work TO it — Right Direction routes work to OTHER bots. It
  fires automatically on trusted-author forge issues synced to the
  board (triage:auto), on an operator's "Approve & triage" of an
  external issue (needs:approval → triage:auto swap), or on any card
  you hand-label triage:auto. Use when you want fresh issues to arrive
  pre-routed so launching is a single drag to Ready.
- **Tags**: board, triage
- **Vars**: `issue_id` (string, required)
- **Path**: `bots/issue-triage/main.bot`

### `prod-watch` — Argus

Production watchdog for ONE deployed application (scheduled ticks,
zero LLM in this slice — the compiled workflow contains no agent or
judge node, so a tick can neither spend a token nor show a log line to
a model). Three deterministic run modes over a git-versioned state in
the target workspace (an ops repository, never the application's own):
`watch`, the idle-profile tick; `digest`, the daily digest that always
posts (the watchdog's own health, the window's signals, the ranges);
`session`, a dense tick inside a declared usage window with immediate
escalation, a heartbeat of positive numbers and a summary. The watch
tick:

- Loki through the Grafana datasource proxy: the configured error query
  and a full leak sweep, paged FORWARD over a frozen window with an
  ingestion lag, a persisted cursor and an explicit "partial coverage"
  flag whenever the window was truncated or a query failed.
- Prometheus probes through the same proxy, each result typed
  healthy | breached | no_data | error — an absent metric is never read
  as a healthy one.
- The application's own health URLs.
- Sentry's issues for one project and environment, through the org-scoped
  API: issues first processed since the cursor (NEW), regressed or
  escalating ones dated by their own activity (posted whether tracked or
  not), the alerted ones read back by id (sightings, resolution). A
  silent bootstrap per lane identity; issue text is scrubbed like a log
  line and never persisted; no event body is fetched.
- The Alertmanager built into the configured Grafana: the alerts firing
  right now, one GET — the rules stay authored in Grafana's own UI and
  Argus aggregates. Severity from the alert's labels through the
  config's mapping (default and cap included); label and annotation
  keys and values are scrubbed like a log line; a whole read that no
  longer CONTAINS an alerted incident says so (resolved — a silenced
  or inhibited alert is seen, never resolved); a partial or refused
  read never concludes.
- A redaction scan that is the ONLY reader of the raw lines: secrets,
  JWTs, bearer tokens, NIR (key-validated), IBAN (mod-97), card numbers
  (Luhn), emails and phone numbers are replaced before anything is
  derived; error lines are fingerprinted into templates; raw values
  never reach a node output, an artifact, a checkpoint or an error.
- An incident lifecycle that runs EVERY tick: new / escalated /
  reminder / not-observed, source-health staleness, a per-tick cap
  with an explicit overflow, and a dead lane that never counts as an
  absence of observation.
- Deterministic delivery to Mattermost incoming webhooks with
  per-sink severity thresholds and required/optional sinks; the state
  advances only after delivery (at-least-once, never a silent loss);
  every message ends with the run that wrote it.

Universal by design: no host, namespace, metric name, language or
channel is baked in — everything comes from the workspace config
(prod-watch.json) plus the `webhooks`, `grafana_token` and
`sentry_token` secrets.
Requires python3 (stdlib only) on the execution host.

- **Use when**:
  Use to watch ONE production (or production-like) deployment of an
  application from its logs (Loki), metrics (Prometheus), Sentry issues
  and health endpoints, with deterministic alerting to chat and a git-backed
  incident state — the "is prod healthy, and what just changed" tick.
  Requires the target workspace (an ops repo) to carry a prod-watch.json
  (see skills/argus-config.md) and a Grafana service-account token. Not a
  vulnerability watch (use vuln-watch), not an editorial digest (use
  feed-watch), not the instrumentation of the application itself (use
  instrument); it never edits code.
- **Vars**: `allow_private_sources` (bool), `config_path` (string), `dry_run` (bool), `fetch_timeout_secs` (int), `forget_after_days` (int), `ingest_lag_seconds` (int), `max_alerts_per_lane` (int), `max_alerts_per_run` (int), `max_analyses_per_session` (int), `max_lines` (int), `max_message_chars` (int), `max_window_minutes` (int), `mode` (string), `quiet_after_hours` (int), `renotify_hours` (int), `scratch_dir` (string), `session_heartbeat_minutes` (int), `source_stale_hours` (int), `state_commit` (bool), `state_dir` (string), `workspace_dir` (string)
- **Path**: `bots/prod-watch/main.bot`

### `review-env` — Green Room

Deploys the CURRENT workspace's already-CI-published image to the
operator-attached platform and hands back a LIVE https URL — a real
review environment (real TLS, real ingress, real DNS) for end-to-end
tests, screen and accessibility captures, and human review.

The platform lives ENTIRELY in the attached `deploy-target` skill: this
bot names no cluster, no cloud, no CLI. The operator enables one
deploy-target plugin (the platform playbook) and installs one
`deploy_credential` secret — used strictly by reference, never read —
and swapping infrastructure means swapping that pair, never the bot.
The image is the repo's own CI's: this bot never builds or pushes one,
because a review environment must serve what the forge built from the
pushed commit. The URL verdict is measured, never believed: a
deterministic gate probes the reported URL from outside the agent, with
real certificate verification, and the bot converges only on the
conjunction deployed && healthy && live.

- **Use when**:
  Use when a flow needs a live deployed environment of the current
  workspace: realistic end-to-end testing, behavioural-net captures
  against a real URL (point the net's base URL at the returned
  deployed_url), or a reviewable environment per branch. Runs standalone
  or as a subbot of a larger campaign.
  
  Do NOT use it to build or publish images (the repo's CI owns that), to
  develop features (app-dev's job — whose opt-in deploy phase shares this
  bot's skill and credential), or on a platform with no deploy-target
  plugin attached: it will refuse loudly rather than improvise one.
- **Tags**: deploy, env
- **Vars**: `expected_status` (int), `image_ref` (string), `max_deploy_retries` (int), `slug` (string), `workspace_dir` (string)
- **Path**: `bots/review-env/main.bot`

### `vuln-watch` — Senti

Inventory-scoped vulnerability sentinel (hourly watch, zero LLM). One
deterministic run mode over a git-versioned state in the target
workspace: poll the security sources, match them against the
workspace's technology inventory, and post an actionable alert to
chat (Mattermost/Slack incoming webhooks) within the hour — for
exactly the vulnerabilities that are EXPLOITED and that touch a
technology the inventory says you run.

Three detection lanes, all structured (no LLM anywhere — the
compiled workflow contains no agent/judge node, so a run can neither
spend a token nor show a project name to a model):
- GitHub org Dependabot alerts (library-level, per repo): new alerts
  grouped by advisory, repos joined to inventory projects.
- Advisory feeds (CERT-FR-style): new publications matched
  word-boundary against the inventory technologies; CERT-FR's
  structured per-publication JSON (cves + affected systems) is used
  when available.
- Exploitation signals: CISA KEV (diff + join) and EPSS scores — the
  anti-noise core. The default policy alerts ONLY on an exploitation
  signal (KEV entry, alert-class advisory, EPSS ≥ threshold); an
  ordinary new critical stays silent, recorded in an observation
  window, and RE-FIRES the day its exploitation signal lights up.

Dedup is deterministic (CVE/GHSA alias sets in a seen state), alerts
carry the affected projects/repos joined from the inventory, message
wording is label-templated (any language via config), and source
failures are explicit: a configured org without a usable token fails
the run, a source silent for too long is announced on the sinks.

- **Use when**:
  Use to watch published vulnerabilities (CVE/GHSA/CERT-style
  advisories) against a maintained inventory of the technologies and
  projects an organisation actually runs, with hourly deterministic
  alerting to chat and exploitation-driven noise control. Requires the
  target workspace to carry a vuln-watch.json config + an
  inventory.json (see skills/senti-config.md). Not an editorial news
  digest (use feed-watch), not a PR dependency gate (use
  supply-shield-cve), not a code audit (use sec-audit-*); it never
  edits code.
- **Tags**: security, scheduled, ships-code
- **Vars**: `allow_private_sources` (bool), `config_path` (string), `dry_run` (bool), `fetch_timeout_secs` (int), `inventory_path` (string), `kev_max_age_days` (int), `max_alerts_per_run` (int), `max_version_lookups` (int), `max_version_seconds` (int), `mode` (string), `observe_window_days` (int), `scratch_dir` (string), `source_stale_hours` (int), `state_commit` (bool), `state_dir` (string), `workspace_dir` (string)
- **Path**: `bots/vuln-watch/main.bot`

### `workflow-kick` — Kicky

Dispatches one GitHub Actions workflow of the target repository on a
schedule — the external trigger for a workflow whose own `schedule:`
cron GitHub fires late or not at all. One deterministic tool node, zero
LLM: it asks the iterion server to dispatch the named workflow file
(`workflow_dispatch`) on the repository's default branch and reports
what the forge answered, with a link to its run.

The bot holds no forge credential for this: its manifest declares the
`actions` scope, which mints the dispatch capability into the run's
publish grant, and the server dispatches with a GitHub App installation
token minted for that one call ({actions: write, metadata: read},
narrowed to the one repository). The grant is minted at the schedule
tick only, bound to the workflow the schedule row names, and dispatches
it once. Refused, typed, before any forge call: another workflow or
repository than the grant's, a file name that is not a plain
`*.yml`/`*.yaml`, an untrusted or ended run, a non-GitHub-App connection,
and a second dispatch on the same grant.

- **Use when**:
  Enable on a repository integration whose CI workflow must run on a
  dependable cadence — typically a self-hosted Renovate (`renovate.yml`)
  whose security updates must reach a pull request within the hour.
  Requires the workflow to declare `workflow_dispatch`, and the GitHub App
  behind the connection to hold `Actions: Read and write` (an org owner
  approves it). Set the schedule's `workflow` var to the file name. It
  edits nothing and posts nothing; it only starts the workflow.
- **Tags**: scheduled, deps, tooling
- **Vars**: `forge_dispatch_url` (string), `forge_publish_token` (string), `repo` (string), `workflow` (string)
- **Path**: `bots/workflow-kick/main.bot`

### Steer — judge the direction, converse

### `adr-rechallenge` — White Elephant

Human-in-the-loop ADR re-challenge. Loads an ADR + the current code,
presents fresh arguments (changed assumptions, alternatives that
matured, dependency updates, code drift), and asks the human:
keep / change / addendum.
  keep     -> end, no change.
  change   -> file a board ticket describing the proposed change.
  addendum -> write a short dated addendum note appended to the ADR,
              then ask the human commit / skip. commit -> git commit;
              skip -> end (the note is optional).

- **Use when**:
  Run on a type:adr-rechallenge issue created by the adr-cartograph (Adry)
  bot, OR manually via --var adr_path=docs/adr/NNN-<slug>.md when an
  operator wants to revisit a specific decision.
- **Triggers**: adr, architecture-decision, re-challenge, revisit-decision, design-review
- **Tags**: architecture, human-in-the-loop
- **Vars**: `adr_dir` (string), `adr_path` (string, required), `issue_id` (string), `scope_notes` (string), `workspace_dir` (string)
- **Path**: `bots/adr-rechallenge/main.bot`

### `arbitrate` — Grey Area

Judges the divergence cases a modernisation programme leaves blocked, by
applying the target repository's own written arbitration doctrine — and
nothing else. One adversarial judge, one mechanical consignment: every
decision lands as a machine block in the doctrine's journal, bounded,
evidence-cited and committed; anything the doctrine does not cover exactly
escalates to a human.

The judge DECIDES and never executes: canonicalisation stays the net
owner's act, re-recording goes through the re-baseline ledger's rite, a
defect goes to a lot. Separation of powers is enforced mechanically — the
consignment step refuses a dirty tree (a judge that edited anything is not
a judge) and force-escalates past a per-lot budget.

- **Use when**:
  Use when a modernisation lot is BLOCKED on a measured divergence and the
  target repository carries a written arbitration doctrine (the contract
  names its path; without one this bot refuses to judge). Typical loop:
  modernise → blocked with a report → arbitrate → the consigned decision
  guides the next act (net-owner canonicalisation, ledger re-baseline, or a
  defect lot) → resume.
  
  Do NOT use it to write or extend the doctrine — that is the contract
  owner's pen. Do NOT use it on divergences whose cause is not established:
  an unmeasured case escalates by construction.
- **Tags**: programme, human-in-the-loop
- **Vars**: `budget_per_lot` (int), `doctrine_path` (string), `only_lot` (string), `plan_path` (string), `workspace_dir` (string)
- **Path**: `bots/arbitrate/main.bot`

### `campaign` — Campy

Supervises a WHOLE modernisation programme, lot after lot, by running the
modernize bot as a subbot in a bounded loop — and holding the separation
of powers a human supervisor held before it existed. Progress is judged by
git, never by what a run says of itself: a child run that did not move
HEAD landed nothing, and two still runs in a row end the campaign.

The supervisor is DETERMINISTIC: not one LLM node of its own.
Intelligence lives in the child bots, judgement lives in gates. Its
steward half executes ledger re-baseline requests if and only if the
observed reference diff equals the announced set exactly, with the full
mutation counter-test replayed on the committed tree behind every act —
a red counter-test unwinds the act. Contract extensions (a lot the worker
added or reshaped in the plan) fall under a configured governance:
accepted in flight and listed at the head of the final handoff (default),
or paused for human approval every time. Other escalations either pause
the run (interactive) or accumulate into the handoff (default) — and the
campaign ends on a committed handoff plus a human review node, with
blocked lots requalified against the final tree. A lot whose child fails
fails the campaign at that lot, resumable; its resume runs a lot only
where one can still finish, and hands off otherwise.

- **Use when**:
  Use to carry a WHOLE programme unattended once its two prerequisites
  exist: a `.modernize/plan.yaml` contract and a behavioural net under
  `.golden-master/` (verify-oracle.sh). One `iterion run` then plays lot
  after lot where a human would have relaunched modernize by hand, judged
  progress in git, executed announced re-records between runs, and kept the
  journal.
  
  Do NOT use it to run a single lot (run modernize directly), to build the
  net (golden-master's job), or to decide WHAT to modernise — the programme
  is a human decision recorded in the contract, and this bot's whole
  authority over it is measuring whether it advances.
- **Tags**: programme
- **Vars**: `escalation` (string), `governance` (string), `lot_max_passes` (int), `lot_room_s` (int), `max_lots` (int), `plan_path` (string), `stagnation_stop` (int), `workspace_dir` (string)
- **Path**: `bots/campaign/main.bot`

### `copilot` — Copi

Conversational iterion assistant. Sol (GPT-6) is the visible entry and
executor in a standing chat loop. It handles simple requests directly; for
complex work it asks a private Sol (GPT-6) reflection node for a plan.
Both GPT agents can fall back to Claude Opus while retaining their context. A
fresh judge debates that plan, using Claude Opus then Kimi K3 then Grok when
needed, before Sol verifies and carries it out. If execution finds a real
blocker, Sol returns it to that same private planning loop. The subject is
iterion ITSELF: the .bot DSL, the Cxxx diagnostics, run/resume
semantics, backends, bundles and convergence doctrine. Three
postures the operator can switch mid-conversation — info (explain
and orient), design (draft a workflow, which the run compiles with
`iterion validate` before the reply is shown), debug (diagnose a
run from its real events).
Read-only by default: native Bash, Grep, Write, Edit and WebFetch stay
denied. Copi gets a workspace-bounded, credential-filtered content search
and paginated reads whose continuation markers make large-file clipping
explicit. When file/run evidence cannot reach a live source of truth such
as Postgres, a separate diagnostic shell alias pauses for approval of the
exact command; it is never prefix-allow-listed. Run evidence comes through
the host-owned, capability-gated `runs.read` tools, never through guessed
store paths. For the active bot it may return
bounded exact replacements for companion files explicitly declared in that
bot's `authoring.editable_files`; the Studio previews, hash-checks and saves
them under the operator's action policy. Copi itself still has no write
tool. Every turn ends
at a budget-free chat pause — the session stays reachable for days,
and a rolling context_brief carries the conversation across server
restarts, redeploys and cloud pod changes. An explicit "close" ends
the session; so does a spent conversation loop, as a finished session,
while a spent plan hand-off cycle returns to the chat with a notice.
You only read Terra's final answer: plans and judge
critiques are private. Reflected work is bounded, so a blocked execution
cannot silently spin forever.

- **Use when**:
  Use to ask questions about iterion itself, from anywhere: what a
  diagnostic code means, why a run paused or failed, how to write or
  fix a .bot, which bot to reach for, how backends/sandbox/resume
  behave. Also the drafting partner for a new bot — it writes the
  workflow and a deterministic node compiles it before you read the
  answer, so a draft is never presented as working on the agent's
  word alone. It advises about whatever workspace it is pointed at;
  it never edits or commits directly; the Studio-owned authoring bridge is the
  only write path it may request.
- **Triggers**: copi, copilot
- **Tags**: conversational
- **Vars**: `initial_message` (string), `mode` (string), `scope_notes` (string), `workspace_dir` (string)
- **Path**: `bots/copilot/main.bot`

### `evolve` — Deep Blue

Strategic / architectural / visionary partner. On a mature, stable
repository, Deep Blue surveys the codebase, accumulates a long-horizon
architectural VISION in PER-BOT persistent memory across sessions,
interrogates the operator MID-INVESTIGATION (ask_user) to collect the
context the code alone cannot give, and proposes natural evolutions as
dispatch-ready backlog tickets.

Deep Blue sits ABOVE Nexie in the workflow stack: Deep Blue names where the
project should be in a year; Nexie names what to do this week. Each
proposed evolution lands as a kanban ticket pre-filled with bot +
bot_args (so a human can launch it by dragging it to ready, or Nexie
can action it) plus the full plan / technical decisions in the
project-shared findings/ memory scope.

Deep Blue PROPOSES and ARCHITECTS — it does not implement features.
Implementation is handed to feature-dev / bmady via Nexie's
roadmap-and-dispatch pipeline.

Showcase of two iterion features:
  - per-bot persistent memory (visibility: "bot"): VISION.md +
    CONTEXT_BRIEF.md + decisions/ accumulate across sessions WITHOUT
    leaking into Nexie or other bots' memory;
  - mid-turn ask_user MCP escalation from the investigation agent so the
    operator is interrogated only when the LLM cannot resolve an
    ambiguity from the code alone — and every answer is persisted to
    per-bot memory so it is never asked twice.

- **Use when**:
  Use ONLY when the project is mature / stable enough that the question
  worth answering is "where should this go next?" (a quarter and beyond),
  not "what should we ship this week?" (that is Nexie / whats-next).
  Engage when:
    - the operator asks for a long-horizon vision, architectural
      direction, or strategic axes;
    - the codebase has settled (low recent breaking-change cadence,
      present ADRs, stable CI) and warrants a vision pass;
    - Nexie has run repeatedly and the operator wants to step UP one
      altitude — from "what's next" to "where to next".
  
  Do NOT use for tactical "what to ship this week" questions (that is
  Nexie), nor on greenfield / unstable projects (premature vision is
  waste). The repo-maturity-assessment skill captures the gating
  heuristic; Nexie can consult it before deciding to route here.
- **Triggers**: evolve, evolution, vision, architecture, long-term, strategy, roadmap-vision
- **Tags**: conversational, strategy
- **Vars**: `mono_family` (string), `review_mode` (string), `scope_notes` (string), `workspace_dir` (string)
- **Path**: `bots/evolve/main.bot`

### `whats-next` — Nexie

Conversational co-CTO. ONE adaptive agent (claude_code + opus, full
board capabilities, bundled skills) in a standing chat loop: the
operator talks, Nexie analyses the board and the repo, recommends
(recommendation-first, never raw dumps), creates/curates/dispatches
tickets, verifies whether issues are still relevant against the
code and git history — with the board, never a memory file, as the
durable record between sessions.
On roadmap-scale asks she leads the full study cycle end-to-end:
parallel audit fan-out → chantiers with now/next/later tiering +
quick-wins + blind spots → grouped operator arbitrage → framed
tickets (context / done-criteria / verify) with a limited ready
lot → factory observation + evidence-based bilan.
Every turn ends at a budget-free chat pause — the session stays
reachable for days; only an explicit "close" ends it. Direct action
on targeted instructions; dry-run + confirmation before bulk or
destructive board changes.

- **Use when**:
  Use to decide and drive what happens next on a repo: discuss the
  board, get a recommendation (quick wins, priorities), create or
  clean up tickets, and dispatch work to the right bot — all in one
  ongoing conversation. Also the entry point for a full roadmap
  study: ask "quels sont les prochains chantiers ?" (or dispatch a
  study-titled card) and Nexie runs the audit→synthesis→arbitrage→
  board→bilan cycle. The orchestrator / entry point, not a worker
  bot.
- **Tags**: conversational, board
- **Vars**: `initial_message` (string), `scope_notes` (string), `workspace_dir` (string)
- **Path**: `bots/whats-next/main.bot`

### Uncategorized — visible, never hidden

### `heartbeat` — Heartbeat (always-on demo)

Tool-only demo of an always-on agent. Relaunched continuously by an
`overlap: keepalive` schedule with at-most-one-live semantics and
staleness reaping — the pattern for keeping a watcher/poller/your own
long-lived bot running as a stream of fresh, individually-budgeted runs
rather than one immortal run. No LLM, no API keys.

- **Path**: `examples/keepalive/main.bot`

### `nested-subbots-demo` — Nested Subbots Demo

Zero-LLM demo of NESTED subbots (a subbot inside a subbot): main runs
stage.bot as a child, which fans out two ISOLATED step.bot grandchildren
in parallel, each pausing on its own human check. Approving both checks
unparks the whole chain (step → stage → main). Tool / compute / human /
subbot only — no API keys, runs in seconds.

- **Use when**:
  Use to demo or smoke-test the studio's inline subbot display across
  nesting levels (frames within frames, per-frame child tabs) and the
  park-on-child-human-gate chain through two levels. Not a production
  workflow.
- **Path**: `examples/nested-subbots-demo/main.bot`

### `pipeline-board-demo` — Pipeline Board Demo

Zero-LLM demo of the /pipelines board: fans out three ISOLATED sub-bots in
parallel (subbot + fan_out_each), each producing real media (PNG cover,
playable WAV track, mp4 stub) into its own run's artifact area, then
pausing on its own human review. After all three are approved from the
card's sidebar, the PARENT pauses on a final human review; approving it
lands the card in Done with the release notes as output. Tool / compute /
human / subbot only — no API keys, runs in seconds.

- **Use when**:
  Use to demo or smoke-test the pipeline board end to end: parallel sub-bot
  fan-out, child + parent human gates answered from the card sidebar, and
  produced-elements aggregation (image/audio preview) across the whole run
  tree. Not a production workflow.
- **Path**: `examples/pipeline-board-demo/main.bot`

<!-- ITERION:CATALOG:GENERATED:END -->

## Issue-creation mapping (consumed by `emit_action`)

Each `roadmap_item` lands on the native kanban board as one
issue. The data model on the wire is:

| `roadmap_item` field | Native tracker field | CLI flag (today) |
|---|---|---|
| `title`              | `title`              | `--title`        |
| `body`               | `body`               | `--body`         |
| `assignee`           | `assignee`           | `--assignee`     |
| _(bot name, e.g. `feature-dev`)_ | `bot` (string)       | `--bot` (on `create`) |
| `args` (object)      | `bot_args` (`map[string]string`) | `--bot-arg key=value` (on `create`) |

`bot` and `bot_args` are dedicated typed fields on
`native.Issue` (`pkg/dispatcher/native/issue.go`; JSON
keys `bot`, `bot_args`); they are NOT stored under the freeform
`Fields` map. Set them via `iterion issue create --bot <name>
--bot-arg key=value` (repeatable; values are kept verbatim, so
comma-containing glob lists survive intact), the REST API (POST/PATCH
`/api/v1/native/issues` with `{ "bot": "...", "bot_args": { ... } }`),
or direct `store.Create/Update` calls. `bot_args` is usable today: the
dispatcher merges it on top of the rendered `dispatch.vars`
key-by-key, with `bot_args` winning on shared keys (see `pkg/dispatcher/loop.go`, `buildSpec`).

Concrete `bot_args` example — for an issue assigned to
`feature-dev` with `args = {"feature_prompt": "Add CSV export"}`:

```json
{
  "title": "Add CSV export",
  "assignee": "feature-dev",
  "bot": "feature-dev",
  "bot_args": { "feature_prompt": "Add CSV export" },
  "labels": ["horizon:next-action", "source:whats-next"]
}
```

Horizon labels:

```
horizon=next_action  → --label horizon:next-action --label source:whats-next
horizon=short_term   → --label horizon:short-term --label source:whats-next
horizon=long_term    → --label horizon:long-term --label source:whats-next
```

Operators driving routing only through the CLI today should set
`--assignee <bot_name>` and rely on `assignee_workflows:` /
`assignee_dispatch:` in the dispatcher YAML (or the registry
fallback) to map that assignee to a workflow + var template — see
`docs/dispatcher.md` §Routing by issue assignee.

## Verification ritual (emit_action)

Before creating each issue:

1. If `assignee != ""`, look it up in the persona table above. If
   it is not one of the listed bots, AND it does not correspond to
   a `.bot` file the explorer surfaced — strip to `""` and add
   label `needs-manual-triage`. NEVER invent an assignee.
2. Empty assignee is FINE. The issue lands without an assignee
   and the operator triages.

## What you do NOT do

- You do NOT shell out `iterion run …` directly. The bot used
  to do that; it doesn't anymore.
- You do NOT enumerate bots from the user's free-text alone.
  Walk the decision tree against the explore summary.
- You do NOT recommend an `assignee` whose card is not in the
  catalog above (and whose `.bot` file the explorer did not
  surface).
- You do NOT recommend more than one `next_action`.

## Backend selection

When authoring a `.bot` (e.g. via `feature-dev`), each agent/judge
node picks where its LLM call runs:

- `backend: "claude_code"` — the official Claude Code CLI. Use for
  nodes that need real tool/shell access (implementers, fixers) or
  the native Skill tool / Claude Code MCP servers.
- `backend: "claw"` — in-process, multi-provider. Use for read-only
  nodes (judges, reviewers, planners) and for any non-Anthropic model
  (`openai/*` models MUST use `backend: "claw"`).
- Omit `backend:` to let the runtime auto-detect from host credentials
  (see `docs/backends.md`).

### Per-node `provider:` and the fallback chain

`provider:` is a credential-routing hint, resolved per node after
`${VAR}` expansion. A **single value** routes one credential lane; a
**comma-separated, ordered chain** declares fallbacks that the runtime
walks transparently when a provider fails *beyond its retry budget*:

```iter fragment
agent reviewer:
  backend: "claude_code"
  provider: "zai,anthropic"        # try z.ai; on hard failure, fall through to Anthropic
  model: "claude-opus-4-8"
```

- Known hints: `anthropic`, `zai`, `openai`, `auto` (≡ default
  precedence). Unknown tokens are warned at compile time (**C087**)
  and ignored at run time.
- On a hard provider failure beyond retries, the executor re-issues the
  same call against the next hint and logs **one** fall-through note —
  the operator sees a route change, not a failure. The run only fails
  if every provider in the chain is exhausted.
- This **generalises `RESCUE_PROVIDER`**: `provider: "${RESCUE_PROVIDER:-zai},anthropic"`
  starts on z.ai (or whatever `RESCUE_PROVIDER` overrides to) and falls
  back to Anthropic automatically — no env flip + manual resume needed.
- The chain is honoured by **`claude_code`** today (same-API family:
  `anthropic`↔`zai`↔Anthropic-compatible facades, identical model id).
  `claw` derives its provider from the `model:` prefix and `codex`
  ignores the hint, so a multi-element chain on those backends is a
  no-op — the runtime uses only the first provider and the compiler
  warns (**C088**). For cross-provider failover on `claw`, vary the
  `model:` instead.
- Single-value `provider:` (and unset) behaves exactly as before —
  the chain form is purely additive.
- For what `provider:` cannot do — continuing on **another backend**
  when a CLI forfait's window shuts — use **`fallbacks:`** (ADR-087):
  named routes carrying their own backend + model, tried in declaration
  order, filtered by `on:` (default `[usage_window, unavailable]`). A
  fall-through emits a `model_fallback` event and stamps
  `_fallback_used` / `_served_by` on the node output, so a deterministic
  gate can fail closed on a degraded input. See
  [docs/backends.md](../../../docs/backends.md) §Cross-backend fallback routes.
