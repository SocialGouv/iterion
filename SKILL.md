---
name: iterion-dsl
description: >
  Author, review, or debug Iterion .bot workflows and .botz bundles using the
  current indentation-sensitive DSL. Use for requests to create or change an
  Iterion workflow, design an agent graph, choose router/interaction/session
  modes, add tools or subbots, diagnose validation codes, or explain accepted
  .bot syntax.
---

# Author Iterion workflows

Treat the parser and compiler as the source of truth. Read
[`docs/dsl.md`](docs/dsl.md) for the language guide, then open only the detailed
reference needed for the task:

- exact syntax: [`docs/references/dsl-grammar.md`](docs/references/dsl-grammar.md)
- validation codes: [`docs/references/diagnostics.md`](docs/references/diagnostics.md)
- routing/convergence: [`docs/routers.md`](docs/routers.md)
- groups, iteration, resources, and subbots:
  [`docs/groups-iteration-subbots.md`](docs/groups-iteration-subbots.md)
- permissions and isolation: [`docs/permissions.md`](docs/permissions.md) and
  [`docs/sandbox.md`](docs/sandbox.md)

Do not infer syntax from an old bot or ADR when `iterion validate` and the
current references disagree.

## Start from a template

Every new file starts with `dsl: 2` on its first significant line — the
syntax profile (standard `\n`-style escapes in quoted strings, paragraph
breaks kept in prompt bodies); the templates and the studio write it, and
`iterion dsl migrate --to 2 <file>` moves an existing file. Fill a validated
shape rather than writing the graph from the grammar:

```sh
iterion bots templates                       # the gallery, one line per template
iterion bots create <slug> --template <id>   # a compiling bundle under bots/<slug>/
```

Each shape is a complete, commented workflow of a form the catalog bots are
made of; it compiles as rendered, and a test holds it to its form. Pick the
one whose graph matches, then edit the prompts, the vars and the edges:

| Template | Shape |
|---|---|
| `campaign-loop` | an entry gate (unset `verify_command` = typed refusal) → one agent in passes → a `tool` running the repo's own checks (needs `jq`, pinned in the bundle's `devbox.json` for any image that ships devbox; every iterion image ships both) → a `compute` gate → a bounded loop, with a typed `fail` at exhaustion |
| `review-fanout` | a `tool` scope gate (empty scope = typed refusal; the gate excludes the engine's tree noise via `$ITERION_TREE_NOISE`) → `router fan_out_all` → two read-only reviewers under `permission: deny` with a read-only allow list → a `compute` with `await: wait_all` → a typed blocked verdict |
| `plan-gate-implement` | read-only plan → `human` gate (bounded re-plan) → implement in a worktree |
| `scheduled-digest` | collect (`tool`, needs `jq`, pinned in the bundle's `devbox.json`) → digest (agent) → verify the artifact (`tool`), the cron in the manifest |
| `per-ticket-subbots` | list (`tool`) → `fan_out_each` → an isolated `subbot` per item → `compute` fan-in |
| `verified-action` | entry gates (unset or TAKEN `tag` = typed refusal) → an agent prepares → a `tool` with `goal` + `postcondition` + `policy: recover` + `recovery` |
| `async-questions` | an `interaction: async` agent → an `await_answers` gate → a finalizer |
| `multi-file` | the graph in `main.bot`, the prompts in `prompts/*.md`, the knowledge in `skills/` |
| `goal-loop` | `group goal(condition, cap)`: check (`tool`, needs `jq`, pinned in the bundle's `devbox.json`) → done when it exits 0, else advance (agent) and check again, at most `goal_cap` times, then `GOAL_NOT_REACHED` — the verdict is a command, never the model on its own work |
| `library` | the graph in `main.bot` (and its vars, when the spec has any), the schemas in `lib/schemas.bot`, the prompts and nodes in `lib/nodes.bot` — `import "lib/…"` at the head of the main, one program in three files |
| `contract` | an entry gate (unset `goal` = typed refusal) → one agent with a typed, published output → a `contract` bound to the workflow: an input mirroring a var, outputs naming their producer (`from: work.summary`; a file port `from: work`), criteria on ports, effects |

`blank`, `daily-digest`, `code-reviewer`, `docs-writer` and `issue-triager`
render the single-agent workflow (one adaptive agent carrying the mission).
More complete workflows to copy from: `docs/references/patterns.md`.

## Build the workflow

1. Inspect neighboring maintained bots and the target repository's toolchain.
2. Declare inputs, prompts, schemas, and capabilities before designing prompts
   around implicit data.
3. Choose the smallest graph that exposes deterministic decisions as edges.
4. Add bounded loops, budgets, convergence, and workspace-safety assertions.
5. Validate after each structural change; fix diagnostics at their source.
6. Run or package only after validation succeeds.

Top-level declarations may appear in any order:

```text
vars, presets, attachments, secrets, mcp_server,
prompt, schema, cursor, supervisor,
agent, judge, router, human, tool, compute, emit, wait, await_answers, subbot,
group, use, workflow
```

Keep exactly one compiled workflow per file. `#` starts a comment (`##` is the
same comment). Strings may be quoted, backtick-delimited raw strings, or block
scalars where accepted.

## Select node kinds deliberately

| Kind | Use |
|---|---|
| `agent` | LLM work, optionally with tools and persistent conversation. |
| `judge` | The same syntax as `agent`, with evaluative intent. |
| `router` | Fan-out, per-item map, conditional, alternating, or LLM routing. |
| `human` | Durable form/review interaction and optional merge gate. |
| `tool` | Deterministic shell command or `js`/`py`/`sh`/`bash` script. |
| `compute` | Bounded, side-effect-free expressions. |
| `emit` / `wait` | Run-scoped event coordination; every `wait` needs a timeout. |
| `await_answers` | Deterministic sync point for async operator questions; requires a timeout. |
| `subbot` | A real nested run from another `.bot`. |
| `done` / `fail` | Reserved success and intentional-failure terminals. |

Agents and judges can set model/backend/provider, input/output schemas, prompt
references, tools/capabilities/skills, permissions, MCP, memory, compaction,
sandboxing, limits, resources, publication, and convergence. Consult the
grammar instead of guessing a property name.

Use one of the six session modes:

```text
fresh | inherit | inherit_if_available | fork | artifacts_only | persist
```

`persist` resumes this node's own last conversation on re-entry (ADR-089):
on `claw` a compacted message envelope in the run's store, on a CLI bridge
its packed session. It is not inherit-from-parent. Trunk-only (C243).
Supported backends: `claw`, `claude_code`, `codex`, `pi`.

Use one of the six interaction values:

```text
none | human | llm | llm_or_human | review | async
```

`none` rejects mid-step interaction on agents/judges. An explicit `none` on a
human node currently follows the normal human-pause path; prefer `human` there.
`async` lets an agent/judge post non-blocking `ask_user_async` questions and
sync on demand via `await_answers`.

## Route and converge

Iterion has five router modes:

```iter fragment
router dispatch:
  mode: fan_out_each
  over: "{{outputs.plan.items}}"
  as: item
  key: id
  depends_on: deps
```

- `fan_out_all`: activate every outgoing edge.
- `fan_out_each`: replay one unconditional template edge per array item;
  optional `key`/`depends_on` impose a DAG.
- `condition`: make guarded edge selection explicit.
- `round_robin`: select one edge per traversal in declaration order.
- `llm`: ask a model to select one or several unconditional candidates.

Converge parallel branches on an `agent`, `judge`, `human`, `tool`, or
`compute` with `await: wait_all` or `await: best_effort`. Routers never accept
`await`.

Keep concurrent writes fail-closed. Mark an agent `readonly: true` only when it
cannot mutate the checkout. Mark a subbot `isolated: true` only when it writes
to its own store/worktree. Mark a tool `parallel_safe: true` only for
`fan_out_each` replays with disjoint item-keyed outputs. Otherwise serialize or
provide separate workspaces.

## Declare data flow and iteration

Use edge clauses in any order, at most once each:

```iter fragment:edges
src -> dst
src -> dst when approved
src -> dst when not approved
src -> dst when "approved && length(outputs.scan.findings) == 0"
src -> fallback else
src -> dst as retry(5)
src -> dst as retry("{{outputs.plan.max_passes}}")
src -> dst as retry(unbounded 200)
src -> dst as foreach scan(item in "{{outputs.plan.items}}")
src -> dst with {
  context: "{{outputs.src}}"
}
```

Declare every graph cycle with a bounded/runtime loop or explicit
`unbounded` fuel. Give guarded routes an exhaustive complement or `else`.
Use edge `foreach` for ordered stateful iteration and `fan_out_each` for an
independent parallel map.

Runtime templates include `vars`, `input`, `outputs`, `artifacts`,
`attachments`, `secrets`, `loop`, `each`, and `run`. Group expansion consumes
`{{params.name}}` at compile time. In tool commands, ordinary
`{{input.field}}` is shell-escaped; `{{!input.field}}` is deliberately raw and
must receive only trusted executable syntax.

## Rules the grammar does not show

Every one of these is enforced by the compiler or the runtime, and none of
them can be read off the syntax tables — authors reverse-engineer them from
shipped bots, so they are written here:

- **A tool node's stdout is its output.** With `output:` declared, a
  `command:` / `script:` prints ONE JSON object matching the schema and
  nothing else: any other non-empty stdout — a `git commit` summary, a
  progress line, plain text — fails the node (`TOOL_FAILED_PERMANENT`), so
  everything that is not the answer goes to stderr (`git commit -q -m "$m"
  >&2`). The engine's own `[iterion] attachment=` / `preview_url=` /
  `preview_screenshot=` lines are not part of the answer. A later tool body
  that reads a declared field the producer did not print is refused before
  it runs. A
  non-zero exit fails the node — wrap a command whose failure is a *result*
  (a failing test suite) so it exits 0 and reports `passed: false`.
- **A loop needs an exhaustion exit.** `src -> body as name(N)` next to a bare
  `src -> exit` is the one legal pair of unconditional edges (the back-edge is
  exempt from C010, and wins over the exit and any `else` as long as the
  engine still takes it, whatever order they are written in); without the
  bare edge a spent loop leaves the node with
  no edge to take and the run fails `LOOP_EXHAUSTED` (the log names the
  exhausted loop; `validate` warns C145 beforehand). A back-edge carrying its
  own `when` is read in declaration order among the node's conditional edges
  instead: the exit sharing that condition is legal DECLARED AFTER it, and has
  to leave the loop (C011 refuses the reverse order, and an exit that re-enters
  the body). `as name(N)` allows N back-edge CROSSINGS — N+1 executions
  of the body — so a var that counts passes feeds the cap as `passes - 1`
  (the `campaign-loop` template derives it in its gate, re-evaluated on every pass).
- **`outputs.*` needs no threading.** `{{outputs.<node>.<field>}}` is
  readable from any node that runs after the producer; `{{input.<field>}}`
  only carries the node's declared input and what an edge `with` mapped.
- **Never quote a `{{ref}}` in a `command:`.** The runtime shell-escapes it as
  one word; your own quotes close its quoting (C137).
- **`expr:` values and quoted `when` are expressions, not templates**: write
  `input.x`, never `{{input.x}}` (C040).
- **A loop's counter lives under `loop.`, not `outputs.`**: `{{loop.<name>.iteration}}`
  is the crossing count, `{{loop.<name>.previous_output.<field>}}` the output, at the
  previous crossing, of the node the loop edge leaves (empty on the first); a loop is
  not a node, so `outputs.loop` names nothing (C029).
- **`#` is a comment everywhere EXCEPT inside a string, a prompt body or a
  block scalar, where it is text** — `# Approve the plan?` in a prompt reaches
  the model as a heading. A literal `{{…}}` example belongs in prose, not in a
  prompt (every reference in a prompt is validated).
- **A blank line inside a prompt body is dropped under profile 1, kept
  under `dsl: 2`.** Without the header the lexer skips blank and space-only
  lines under a prompt header, so a paragraph break reaches the model as a
  single newline; with it the break is kept. In both, put a multi-line
  `{{…}}` value under a heading or inside a ``` fence, or it runs into the
  line that follows it. A prompt may also sit where it is used —
  `system: "Review the diff"`, `user: |` with the text below — as an inline
  prompt named after its body.
- **Under `dsl: 2` a `"…"` string reads standard escapes** (`\n` is a
  newline, `\"` a quote, `\\` a backslash); without the header every
  backslash is kept verbatim. Lists may be `[a, b]` or one `- item` per
  line; `a -> b -> c` is two edges with the clauses on the last one; a plain
  bare word is a string value (`backend: claw`); `with { n: 3 }` reads `3`
  as text. Every one of these holds in both profiles.
- **A bot in several files is one program.** `import "lib/x.bot"` lines sit
  at the head of the main (after `dsl:`, before any declaration); every
  fragment lives under `lib/` beside the main, may import a sibling by bare
  name, and holds no `workflow`. The unit compiles as one text: a name
  declared in two files is refused by name (E010); `validate`, `run`, the
  studio and the cloud editor read the whole unit, a remote launch uploads
  it written out as one file, and a fragment validated alone says where it
  is validated. The run's identity covers every file, so a fragment edited
  under a parked run is a source change (`--force`). A bundle that imports
  declares `requires: { iterion: ">= 3.145.0" }` (C252 asks, a push refuses
  without). `iterion bots create <slug> --template library` is the shape.
- **A typed refusal is `fail <name>:`** with an UPPER_SNAKE `code:` — the bare
  `-> fail` target carries no code. The engine's own codes are reserved
  (C248 names them: `BUDGET_EXCEEDED`, `TIMEOUT`, … — the list is
  `pkg/store/lifecycle.go`'s `ReservedFailureCodes`); pick a name of the
  bot's own. `resumable: true` is honoured only when the fail node has ONE
  predecessor (the guard that routed in — a resume re-evaluates it); with
  several it degrades to terminal with a warning.
- **The `run.*` namespace, in a `compute` expr or a quoted `when`:**
  `run.elapsed_seconds`, `run.max_duration_seconds`, `run.cost_usd`,
  `run.max_cost_usd`, `run.tokens`, `run.max_tokens`, `run.iterations`,
  `run.max_iterations`, `run.id`, `run.tree_noise` — the run's own
  consumption and its EFFECTIVE caps (after `--max-*`, the recipe, the
  platform ceiling). A cap
  of 0 means UNBOUNDED, so guard a ratio with `run.max_duration_seconds > 0`
  first, and a workflow with no `budget:` block has no caps to read at all.
- **A prompt reference to a node that has not run yet renders as its literal
  placeholder** (`{{outputs.verify.detail}}` on the first pass of a loop
  prints exactly that); only `loop.*`, `vars.*` and a human node's
  instructions render empty. Thread a previous pass's output through the
  back-edge's `with` mapping onto an `input:` schema, with a deterministic
  entry `compute` giving the first pass the same shape — the
  `campaign-loop` template shows it.
- **The loop is declared on the back-edge** (`gate -> campaign … as
  passes(N)`), and the exhaustion exit leaves the SAME node. C244 judges
  the loop edge's two ENDPOINTS, not the cycle's contents: a back-edge
  between two trunk nodes may span a `fan_out_all` router and its branches.
  The workflow's `entry` may be a loop target.
- **`when x` and `when not x` on the same source are the exhaustive pair
  (C012)**; `else` needs a `when` sibling (C015), and a bare edge beside an
  `else` is refused (C124) — the only bare edge beside guards is a loop's
  exhaustion exit.
- **A Verified Action's `recovery:` block only acts under `policy: recover`**
  — under any other policy it is dead config (C106); the postcondition's
  JSON stdout is the node's output on every rung, the skip included.
- **Parallel branches may hold ONE mutating node**; reviewers that fan out
  together are all `readonly: true` — a declaration the engine trusts, not
  one it checks — or the run is refused at the fan-out (`WORKSPACE_SAFETY`),
  not at validate. Read-only in FACT too: never `git add -N .` in a
  parallel branch — it takes `.git/index.lock` and is FATAL when the
  sibling holds it (`git diff`'s own stat refresh just skips), and the
  loser's empty findings read as an approve. Read untracked files with
  `git ls-files --others --exclude-standard $ITERION_TREE_NOISE -z |
  xargs -0 -I{} git diff --no-index -- /dev/null {}` (exit 1 per file, 123
  for the batch: a diff, not a failure; the env carries the engine's
  tree-noise exclusion — the .claude/ mirror is not pending work). A `router` and a `fail` node take no `output:`.
- **A `worktree: auto` run starts from the anchor COMMIT, and only what it
  COMMITS reaches your checkout**: staged, unstaged and untracked work is
  not in the worktree (that is the isolation), and at the end a dirty tree
  is wip-banked as a commit on the storage branch `iterion/run/<name>` and
  never merged — a deliverable written at a workspace path is on that
  branch, not where the bot promised it, after a check inside the worktree
  read green. `worktree:` unset means `auto`, so a shape whose deliverable
  is a file, or a reviewer of "pending changes", writes `worktree: none`
  (or commits, or diffs a `base` ref) and gates an EMPTY scope as a typed
  refusal (the `review-fanout` template's `scope` tool).
- **`jq` ships in every sandbox image; `python3` only from `-full` up.** The
  DEFAULT image is `iterion-sandbox-slim` (`sandbox/slim/Dockerfile`: jq, no
  python3); `-full` and the `-sec` layered on it add python3. So a tool that
  must turn text into the JSON its `output:` schema wants uses `jq -Rs`
  unless the workflow PINS an image that has more; a missing interpreter
  leaves the node without its JSON object, which fails it.
- **A `fan_out_each` fan-in sees ONE output per node id.** At the collector
  (`await: wait_all` / `best_effort`) the branches' outputs are merged in
  the LEXICOGRAPHIC order of their branch ids, the last one winning on
  every run — not the last item: with twelve items `…_9` sorts after
  `…_11` — so `{{outputs.<node>.<field>}}` after the fan-in is one
  item's result, never to be relied on, not a list, and a downstream `compute` cannot aggregate
  the items from `outputs.*`. Give each item its own record instead (a
  board card, a subbot child run's own artifacts) — the
  `per-ticket-subbots` template shows it.

## Declare the public contract

A `contract` is the bot's public face — inputs, outputs, delivered files, deterministic criteria, visible effects — declared once at top level, named by the workflow's `contract:`, and checked against the program: an input is a declared var (C300), an output names the node and field that produce it — `from: build.pr_url`, or `from: build` for a file (C301) — and a criterion names a port in the singular (`input.goal`, `output.pr_url`) and a registered `kind` (C302; an unregistered kind is declared, not evaluated, C303). `default:` and `params:` take **one JSON value on one line** — `"text"`, `12`, `true`, `null`, `[...]` or `{key: value}` — with no bare word (unlike every string property), no signed number and no exponent, which the `.bot` text cannot write.

```iter fragment
contract feature:
  responsibility: "Implements a feature and opens a pull request"
  inputs:
    goal: string
      description: "What to build"
  outputs:
    pr_url: string
      from: build.pr_url
  criteria:
    goal_is_not_empty:
      kind: min_length
      port: input.goal
      params: {min: 1}
  effects:
    opens_pr:
      description: "Opens a pull request on the repository"
```

`iterion bots create <slug> --template contract` scaffolds a bot that keeps
one (the `contract` row of the template table above).

## Property reference

What each kind accepts, from the parser's own registry — the one list an
unknown property is checked against, so a name that is not here draws E012
with the closest accepted name in its `fix:` line.

<!-- dsl-spec:begin skill -->
Generated from the parser's property registry (`iterion dsl spec --write`). Forms: `str` quoted string or one bare word · `id` bare name · `id.id` bare name, dotted for a group instance's node or a node's field · `str|id` either · `str|num` a string or a bare number (`30s`, `3`) · `prompt` a prompt's name, or its text as a string · `int` `num` `bool` literals · `a|b` one of, bare or quoted · `a|b|"${VAR}"` one of, or a quoted env string · `"a|b"` one of, quoted · `[id]` `[str]` `[tool]` `[skill]` lists, inline `[a, b]` or one `- item` per indented line · `map` `{K: "v"}` or an indented block · `with{}` a `with { k: "v" }` map · `{kind}` an indented block described under that kind.

- `prompt` — body: free text
- `schema` — entries `<field>: string | bool | int | float | json | string[] | file [enum: "a", "b"]`
- `cursor` — description str · values {cursor.values} · bands {cursor.bands}
- `cursor.values` (`values:` in cursor) — entries `<name>: "prompt fragment"`
- `cursor.bands` (`bands:` in cursor) — entries `"<lo..hi>": "prompt fragment"`
- `supervisor` — watches [id] · model str · system prompt · cooldown str · max_evals int · monitors [str]
- `mcp_server` — transport stdio|http|sse · command str · args [str] · url str · auth {auth}
- `auth` (`auth:` in mcp_server) — type str · auth_url str · token_url str · revoke_url str · client_id str · scopes [str]
- `group` — `group <name>(<param>, …):` — body: agent/judge/router/human/tool/compute declarations and edges
- `use` — `use <group> as <prefix> [with { <param>: "value", … }]`
- `vars` (`vars:` in the file, workflow) — entries `<name>: string | bool | int | float | json | string[] [enum: "a", "b"] [matching: "<re>"] [= <default>]`
- `presets` (`presets:` in the file) — entries `<name>: (indented) <var>: <literal>`
- `attachments` (`attachments:` in the file, workflow) — entries `<name>: file | image`
- `attachment` (`attachments:` in attachments) — description str · accept_mime [str] · required bool
- `secrets` (`secrets:` in the file) — entries `<name>: ["value"]`
- `secret` (`secrets:` in secrets) — value str · as value|file · mount_path str · env str|id · optional bool · hosts [str] · sinks [str] · description str
- `agent` / `judge` — description str · model str · backend str · provider str · command str · input id · output id · publish id · artifact_labels [tool] · deliverables [str] · system prompt · user prompt · session fresh|inherit|inherit_if_available|fork|artifacts_only|persist · session_slot id · tools [tool] · tool_policy [tool] · capabilities [tool] · skills [skill] · tool_max_steps int · max_tokens int · reasoning_effort none|low|medium|high|xhigh|max|ultracode|"${VAR}" · timeout str · readonly bool · full_access bool · images [str] · interaction none|human|llm|llm_or_human|review|async|human_or_host · interaction_prompt id · interaction_model str · await wait_all|best_effort · compress on|ultra|off · auto_memory on|off · ambient_context none|workspace|operator|all · codemode on|off|{codemode} · permission off|ask|deny · allow [str] · ask [str] · deny [str] · needs id|[id] · fallbacks {fallbacks} · mcp {mcp} · compaction {compaction} · memory {memory} · sandbox none|auto|{sandbox} · cursors {cursors}
- `router` — description str · mode fan_out_all|fan_out_each|condition|round_robin|llm · model str · backend str · provider str · system prompt · user prompt · multi bool · reasoning_effort none|low|medium|high|xhigh|max|ultracode|"${VAR}" · over str · as id · key id · depends_on id · needs id|[id]
- `human` — description str · input id · output id · publish id · artifact_labels [tool] · instructions prompt · system prompt · model str · interaction none|human|llm|llm_or_human|review|async|human_or_host · interaction_prompt id · interaction_model str · min_answers int · await wait_all|best_effort · review_url str · posture human_required|agent_verdict_ok · merge_strategy squash|merge · merge_into str|id · max_turns int
- `tool` — description str · command str · script str · language js|node|py|python|python3|sh|bash · env_expansion braced|none · input id · output id · publish id · artifact_labels [tool] · deliverables [str] · await wait_all|best_effort · sandbox none|auto|{sandbox} · compress on|ultra|off · permission id · needs id|[id] · parallel_safe bool · capabilities [tool] · goal str · postcondition str · policy required|recover|best_effort · recovery {recovery} · action str|id · connection str|id · params {params} · retry str|num · timeout str|num
- `params` (`params:` in tool) — entries `<key>: "value"`
- `recovery` (`recovery:` in tool) — max_repair_attempts int · max_agent_attempts int · model str · agent_tools [tool]
- `compute` — description str · input id · output id · publish id · artifact_labels [tool] · await wait_all|best_effort · expr {expr}
- `expr` (`expr:` in compute) — entries `<field>: "expression"`
- `subbot` — description str · source str · with with{} · output id · needs id|[id] · isolated bool · auto_merge bool · merge_strategy str|id · merge_into str|id
- `emit` — description str · event str · with with{}
- `wait` — description str · event str · timeout str · output id
- `await_answers` — description str · from str|id · timeout str
- `fail` — description str · code str|id · message str · resumable bool
- `workflow` — entry id.id · contract id · vars {vars} · attachments {attachments} · business_stores {business_stores} · budget {budget} · resources {resources} · mcp {mcp} · compaction {compaction} · sandbox none|auto|{sandbox} · worktree auto|none · default_backend str · compress on|ultra|off · auto_memory on|off · ambient_context none|workspace|operator|all · codemode on|off|{codemode} · loop_budget_guard on|off · repo_devbox on|off · workspace_checkpoint on|off · permission off|ask|deny · allow [str] · ask [str] · deny [str] · tool_policy [tool] · capabilities [tool] · skills [skill] · interaction none|human|llm|llm_or_human|review|async|human_or_host
- `business_stores` (`business_stores:` in workflow) — entries `<id>:`
- `business_store` (`business_stores:` in business_stores) — kind str|id · namespace str|id · required bool
- `budget` (`budget:` in workflow) — max_parallel_branches int · max_duration str · max_cost_usd num · max_tokens int · warn_tokens int · max_iterations int · on_exceeded fail|pause
- `resources` (`resources:` in workflow) — entries `<name>: <int> | ["member-a", "member-b"]`
- `compaction` (`compaction:` in workflow, agent, judge) — threshold num · preserve_recent int
- `memory` (`memory:` in agent, judge) — enabled bool · scope str · autoload [str] · read bool · write bool · pre_compact_inject bool · project_root bool (profile ≤1) · visibility "bot|project|cross_project|user|org|global"
- `mcp` (`mcp:` in workflow, agent, judge) — autoload_project bool · inherit bool · servers [id] · disable [id]
- `codemode` (`codemode:` in workflow, agent, judge) — mode on|off · defer on|off · tool_calls int · concurrent_tool_calls int · wall str · cpu str · memory int · script_bytes int · result_bytes int · tool_result_bytes int · store_entries int · store_bytes int · subagents_tokens int · subagents_tokens_per_agent int · subagents_concurrent int · subagents_steps_per_agent int
- `sandbox` (`sandbox:` in workflow, agent, judge, tool) — mode none|auto|inline · image str · build {sandbox.build} · user str · workspace_folder str · host_state auto|none · post_create str · env map · mounts [str|id] · network {sandbox.network}
- `sandbox.build` (`build:` in sandbox) — dockerfile str · context str · args map
- `sandbox.network` (`network:` in sandbox) — mode open|allowlist|denylist · preset str|id · inherit replace|append · rules [str|id]
- `cursors` (`cursors:` in agent, judge) — enabled bool — entries `<cursor_name>: ident | number | "string"`
- `fallbacks` (`fallbacks:` in agent, judge) — entries `<route>:`
- `fallback` (`fallbacks:` in fallbacks) — backend str · model str · provider str · on [id] · metered bool · action skip · when str
- `contract` — display_name str · responsibility str · version int · inputs {contract.ports} · outputs {contract.ports} · criteria {contract.criteria} · effects {contract.effects}
- `contract.ports` (`inputs / outputs:` in contract) — entries `<name>: <type>`
- `contract.port` (`inputs / outputs:` in contract.ports) — description str · required bool · nullable bool · default json · min_items int · max_items int · from id.id · file {contract.file}
- `contract.file` (`file:` in contract.port) — media_type str · min_bytes int · schema id
- `contract.criteria` (`criteria:` in contract) — entries `<name>:`
- `contract.criterion` (`criteria:` in contract.criteria) — kind id.id · port id.id · params json
- `contract.effects` (`effects:` in contract) — entries `<name>:`
- `contract.effect` (`effects:` in contract.effects) — description str · paid bool
- Public criteria (deterministic; parameters are JSON data; an unregistered kind is declared, not evaluated): `min_length` `min:int` · `pattern` `pattern:string`.
<!-- dsl-spec:end -->

## Validate in a loop, against the right build

Write, then `iterion validate --json <file>`: every finding carries its
source position and a `fix:` line, so correct the file at the position
given, never by guessing. Loop until `valid` is true, then `iterion validate
--exec <file>`: the compiled program runs twice under a dry run — no model,
no shell, no workspace — and `exec` names every `{{…}}` a prompt or a
command would have sent unresolved, every command `bash -n` refuses, the
nodes and edges no pass reached, and the nodes whose output was only a shape;
fix those too (`--fixtures` answers nodes with recorded outputs; `exec.failing`
true means a pass died or a finding stands; `exec.clean` false with `failing`
false means an expression rested on a shaped `json` value and could not be
decided — give the value with `--var` or a fixture). Then
`iterion diagram` to check the shape, and only then run; `iterion fmt <file>`
(`--check` in CI) rewrites the file in its canonical form and refuses one it
cannot rewrite without changing the program; `iterion fix <file>` applies the
mechanical remedies (C137) the diagnostics carry as `edit`. From Claude Code the MCP
`local_validate` tool returns the same JSON. Validate with the build the bot
will run on (the `requires.iterion` floor in its manifest): a builtin or a
property a newer engine added compiles on that engine and dies on an older
one at validation or at its first evaluation — an unknown builtin name is
C040, an argument count the older evaluator cannot satisfy is C138.

## Writing the twin in YAML

A `.bot` can be written as an author document, `x.bot.yaml`: the same
declarations under the same names, `dsl:` required, in YAML's own values
(`nodes:` items are `- <kind>: <name>` with that kind's properties). It is
a draft of `x.bot`, never a program: every launcher refuses it by name.
Loop: write it, `iterion validate x.bot.yaml` (findings at the document's
lines, `--exec` too), then `iterion fmt --to bot x.bot.yaml` writes `x.bot`,
which is what you commit and run. Three rules the `.bot` does not have:
quote a value that holds `: ` or ` #`, or starts with `{`, `[`, `!` or
another character YAML reserves (a `{{…}}` template unquoted is a YAML
mapping) — in single quotes, as double quotes read backslash escapes
(`"\t"` is a tab); write each edge as one `.bot` edge line — quoted whole in single
quotes when it holds `: `, the `.bot`'s double quotes inside, a `'` written
twice; write numbers as digits without a leading 0 (YAML reads `010` as
the octal 8, `0x10` and `1e2` otherwise: refused). Keys and value forms:
`iterion dsl spec --region author`; the reasons: `docs/dsl.md`, section
"Writing the twin in YAML".

## Prefer deterministic controls

- Put machine-checkable transformations in `compute`, not prompts.
- Put repository checks in `tool` nodes and make their results gate progress.
- Give every workflow finite budgets (`max_duration`, cost/tokens/iterations,
  and parallelism) proportional to its work.
- Use `resources`/`needs` for scarce tools or workspace slots.
- Use Verified Action `goal`, `postcondition`, `policy`, and `recovery` when a
  side effect needs a deterministic outcome check.
- Declare required sandbox tools in the repository or bot's `devbox.json`;
  do not rely on an interactive shell profile.

## Minimal example

```iter
prompt review_user:
  Review {{input.change}} and report only material defects.

schema review_input:
  change: string

schema review_output:
  approved: bool
  summary: string

judge review:
  model: "anthropic/claude-sonnet-4-6"
  input: review_input
  output: review_output
  user: review_user
  readonly: true

workflow review_change:
  entry: review
  review -> done when approved
  review -> fail when not approved
```

## Validate and inspect

```bash
iterion validate workflow.bot
iterion validate bundle.botz --json
iterion diagram workflow.bot --view full
iterion run workflow.bot --var key=value
```

Validation emits sparse DSL codes in C001–C199 plus the async-interaction band
C240–C242, C243 (`session: persist` in a fan-out body), and C244 (loop in a
parallel-branch body); bundle codes in C200–C234. Do not assume the numeric ranges are
contiguous. For bundles, also check
[`docs/bundles.md`](docs/bundles.md). For current CLI flags, use
`iterion <command> --help` and [`docs/cli-reference.md`](docs/cli-reference.md).
