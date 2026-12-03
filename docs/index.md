---
layout: home

hero:
  name: Iterion
  text: Build, run and orchestrate agentic AI workflows.
  tagline: The control plane for AI agents — apps have Linux, the cloud has Kubernetes. Define agent workflows as readable .bot files and operate every run — locally, in CI, or across a multi-tenant cloud.
  image:
    src: /iterion-logo.png
    alt: Iterion logo
  actions:
    - theme: brand
      text: Quickstart →
      link: /quickstart
    - theme: alt
      text: Install & all modes
      link: /install
    - theme: alt
      text: Cloud in one prompt →
      link: /getting-started
    - theme: alt
      text: Explore the bot fleet
      link: /examples
    - theme: alt
      text: Why Iterion?
      link: /why-iterion

features:
  - icon: 🧩
    title: Declarative .bot workflows
    details: Chain agents, judges, routers, human gates, tools, and compute into one readable graph — versioned, diffable, re-runnable without an interpreter.
    link: /dsl
    linkText: Learn the DSL
  - icon: 🤝
    title: Multi-agent, multi-model
    details: Mix providers and models per node — a plan from one model reviewed by another — on claw, the in-process harness, with credential auto-detection.
    link: /backends
    linkText: Backends & routing
  - icon: 🛡️
    title: Safe autonomy
    details: Per-run Docker/Podman/Kubernetes sandboxes (on by default locally; in cloud a chart setting), an opt-in tool-permission gate, sealed secrets, and shared budget caps on tokens, cost, and time.
    link: /sandbox
    linkText: Sandbox & policy
  - icon: ⏯️
    title: Durable, resumable runs
    details: A run can pause for a human or fail at minute 80 and resume from minute 75 under the same ID — no replay, no lost work, whether the pause lasted seconds or days.
    link: /resume
    linkText: Resume & recovery
  - icon: 📈
    title: Measure quality — the asymptote
    details: Run a workflow ten times, plot the quality, watch it converge. Turn "is this good enough to trust unattended?" into a number instead of a vibe.
    link: /asymptote-bench
    linkText: Asymptote bench
  - icon: 🖥️
    title: Run it your way
    details: One Go core, delivered everywhere — a scriptable CLI, a visual studio, a native desktop app, Docker, CI, an autonomous dispatcher, and a multi-tenant cloud.
    link: /install
    linkText: All operation modes
  - icon: 🤖
    title: A production bot fleet
    details: A co-CTO, a feature builder, source & dependency security auditors, a docs aligner, a dependency upgrader — each a declarative bot you can run, inspect, or fork.
    link: /examples
    linkText: Browse the bots
  - icon: ☁️
    title: A cloud control plane
    details: Orgs and teams, quotas, bound credentials, inbound webhooks, an audit trail, and an always-on run engine — the same workflows, operated at team scale.
    link: /cloud-overview
    linkText: Iterion Cloud
---

## ✨ See it

A `.bot` is a readable graph. Here's a plan → implement → review loop that keeps
fixing until a judge approves, three rounds at most — declarative, versioned,
re-runnable:

```iter
dsl: 2

vars:
  request: string

schema work:
  text: string

schema feedback:
  notes: string

schema verdict:
  approved: bool
  notes: string

prompt plan_system:
  Turn the request into a concrete plan: files, steps, constraints.

prompt plan_user:
  {{vars.request}}

prompt implement_system:
  Implement the plan, then run the tests. Address the review notes, if any.

prompt implement_user:
  Plan: {{outputs.plan.text}}
  Review notes: {{input.notes}}

prompt review_system:
  Approve only if the change is complete and the tests pass.

prompt review_user:
  Request: {{vars.request}}
  Plan: {{outputs.plan.text}}
  Report: {{outputs.implement.text}}

agent plan:
  model: "anthropic/claude-sonnet-4-6"
  output: work
  system: plan_system
  user: plan_user

agent implement:
  backend: "claw"
  model: "anthropic/claude-sonnet-4-6"
  input: feedback
  output: work
  system: implement_system
  user: implement_user
  tools: [read_file, file_edit, write_file, bash, glob, grep]

judge review:
  model: "anthropic/claude-sonnet-4-6"
  output: verdict
  system: review_system
  user: review_user
  tools: [read_file, glob, grep]

workflow ship_it:
  entry: plan
  plan -> implement with {
    notes: "none yet"
  }
  implement -> review
  review -> implement when not approved as fix(3) with {
    notes: "{{outputs.review.notes}}"
  }
  review -> done when approved
  review -> fail
```

… which compiles to this graph and runs it — in parallel where it can, with
budgets, sandboxing, and checkpoints:

```mermaid
flowchart LR
  P(["📝 plan"]) --> I["🤖 implement"] --> R{"⚖️ review"}
  R -->|"✅ approved"| D(["🏁 done"])
  R -->|"🔁 fix · max 3"| I
  R -->|"❌ still rejected"| F(["⛔ fail"])
```

Design it on the canvas or edit the source — both stay in sync in the
[visual studio](visual-editor.md):

![The Iterion studio — visual workflow editor with live diagnostics and a per-node inspector](images/studio/editor-canvas.png)

## ⚙️ How a run works

Launch from anywhere; the same compiled graph runs the same way — scheduled in
parallel, bounded by budgets, isolated in a sandbox, and checkpointed so it can
resume:

```mermaid
flowchart LR
  L(["🚀 CLI · studio · CI · cloud"]) --> C["🧩 Compile + validate<br/>.bot → graph"]
  C --> E{{"⚙️ Runtime engine<br/>schedule · budget · checkpoint"}}
  E --> N["🤖 agents · judges · routers<br/>humans · tools · sub-bots"]
  N --> S[["🛡️ Per-run sandbox<br/>worktree · secrets · policy"]]
  S --> R(["📦 PRs · artifacts · event log"])
```

## 💡 What teams build with it

Iterion ships a maintained fleet of **30+ production bots** — real, grounded
examples of what an operated agent workflow looks like. A few of the jobs they do:

| | Use case | Bots that run it |
|---|---|---|
| 🚀 | **Ship software from a prompt** — greenfield apps and end-to-end features | Appy · Featurly · Fini · Bmady |
| 🔁 | **Continuously review & improve a codebase** — whole-repo and per-branch campaigns, mono-default PR review with optional cross-family confirmation, test coverage | Willy · Billy · Revi · Testy |
| 🏗️ | **Modernise a legacy codebase** — behaviour-preserving programmes run lot by lot, over a golden-master net that is proved non-blind by mutation, with a doctrine-bound judge for the blocked cases | Morphy · Goldy · Campy · Grey Area |
| 🛡️ | **Automated security & supply chain** — SAST, dependency/SCA, diff-scoped CVE & malware shields on every PR | Seki · Depsy · Code Red · Shieldy |
| ⬆️ | **Upgrade dependencies safely** — multi-stack agentic upgrades with a review gate | Renovacy · Vetty |
| 📚 | **Keep docs & knowledge aligned** — docs alignment, wiki generation, ADR cartography and ADR re-challenge | Doki · Wikky · Adry · White Elephant |
| ♿ | **Accessibility audits** — RGAA / WCAG on the pinned ultra11y engine; the engine finds and gates, agents only adjudicate | Acci |
| 🧪 | **Close the end-to-end coverage gap** — inventory an app's features from the outside, keep a committed feature×coverage matrix, write the missing specs | Endy |
| 📈 | **Make a codebase observable** — error tracking, standardized structured logs, opt-in tracing | Obsy |
| 🌐 | **Stand up a live review environment** — deploy the current commit and hand back a real https URL for e2e tests and human review | Green Room |
| 🗂️ | **Triage & route work** — classify board cards, auto-open PRs, answer PR questions | Right Direction · Revi |
| 📡 | **Watch & react** — feed/veille monitoring and digests | Vigie |
| 🧭 | **A strategic partner** — a conversational co-CTO and roadmap, an architectural visionary | Nexie · Deep Blue |

[Browse the full catalogue →](examples.md)

## 🧰 A catalogue you run — or make your own

Run any bot as-is, **fork and adapt** one to your repo, or **author your own**
from scratch — in the [visual studio builder](visual-editor.md), with `iterion
bots create`, or by hand in the readable [`.bot` DSL](dsl.md). Package it as a
`.botz` bundle and share it through the [marketplace](plugins.md). The same
workflow runs unchanged from your laptop to CI to the cloud.

## 🏗️ Built for real engineering

<div class="vp-features-lite">

- 🔗 **Forge-native** — GitHub, GitLab & Forgejo: open and review PRs, answer PR/MR comments, trigger on webhooks, triage issues, and post results back. → [Forge integrations](forge-integrations.md)
- 🔐 **Secrets, done right** — a sealed local & cloud secret store, bring-your-own provider keys, per-run sealed bundles, egress-scoped file secrets — never printed, materialised only at execution sinks. → [Secrets](secrets.md)
- 🧱 **Safe by default** — per-run Docker/K8s sandboxes, a tool-permission gate against prompt injection, shared budget caps, and worktree isolation with an explicit merge policy. → [Sandbox](sandbox.md)
- ⚡ **Event-driven** — an issue-tracker [dispatcher](dispatcher.md), cron [schedules](scheduling.md), and a trigger spine over webhooks, board events, and run-completion chains.
- 👁️ **Operable** — steer live runs, attach [supervisors](supervisors.md) that watch and correct an agent, async human gates, checkpoint/[resume](resume.md), and Prometheus/OTLP/Grafana observability.
- ☁️ **Team scale** — orgs & teams, quotas, audit, SSO, PATs, and a remote CLI — the same engine from laptop to [multi-tenant cloud](cloud-overview.md).

</div>

---

## 📚 The documentation, section by section

Every page is held to the code it describes — starting with the
[diagrams](diagrams/README.md): the whole system, drawn from the source and
kept there by a guard — the Mongo data model, the access-control matrix, and
18 feature flows, one per capability.

<div class="vp-features-lite">

- 📊 **Diagrams** — the [data model](diagrams/data-model-runs.md) (identity, forges & bots, runs, credentials, automation, knowledge), the [access-control matrix](diagrams/access-control.md), and [18 feature flows](diagrams/flow-webhook-to-run.md) — webhooks, credentials, scheduling, dispatch, resume, sandboxes, and more. → [Overview, conventions, glossary](diagrams/README.md)
- 🧩 **Author .bot workflows** — the [DSL guide](dsl.md), [routers](routers.md), [human gates](human-in-the-loop.md), [backends](backends.md), [memory & knowledge](memory-and-knowledge.md), [secrets](secrets.md), [bundles](bundles.md), [authoring pitfalls](workflow_authoring_pitfalls.md).
- ⚙️ **Run and operate locally** — [resume](resume.md), the [sandbox](sandbox.md), [scheduling](scheduling.md), the [dispatcher](dispatcher.md), [merge policy](merge-policy.md), [config share](config-share.md), [observability](observability/README.md).
- 🤖 **Bots & security automation** — the [fleet](examples.md), the [security bots](security-bots.md) and their [distributed](security-bots-distributed.md) and [patcher](security-patcher.md) variants.
- ☁️ **Cloud control plane** — the [overview](cloud-overview.md) and [architecture](cloud-architecture.md), the [REST API](cloud-rest-api.md), [webhooks](webhooks.md), [BYOK](byok.md), the [admin guide](cloud-admin-guide.md), [deployment](cloud-deployment.md).
- 🖥️ **Desktop** — the [app](desktop.md), its [architecture](desktop-architecture.md), [build](desktop-build.md) and [distribution](desktop-distribution.md).
- 🧭 **Reference & history** — the [CLI reference](cli-reference.md), [comparisons](comparisons/), the [ADRs](adr/), [architecture & contribution](architecture.md), the [ratchet](improvement-ratchet.md).

</div>

---

New here? Start with [Why Iterion?](why-iterion.md) for the vision, jump straight
to [Install](install.md), or [explore the bot fleet](examples.md).
