# review_pr — Revi

Reviews open with one sentence when no issue is retained, or a compact count
when findings remain. Each inline finding states the trigger, impact and fix
in 2–3 sentences where possible, without truncating evidence or replacement
code. The summary shows only ticket gaps and questions that need a maintainer
decision. Unverifiable ticket context, run telemetry, the reviewed scope, topology
and fixer instructions stay in the collapsed details. If an anchor is missing
or stale and the summary note lands, the complete finding and replacement remain
readable in the summary; a missing summary is reported as degraded instead.
Editorial brevity does not change severity thresholds, finding caps or gates.

Read-only **code reviewer** with an optional paired mode. Revi reviews the
changes on the current branch and *publishes* the findings — it never edits,
fixes, or commits code. (Fixing is the improve-loops' job: `branch_improve_loop` =
Billy, `whole_improve_loop` = Willy.)

Revi runs **one reviewer by default** (`review_mode: single`). `paired`
adds a second review pass, followed by one `converge` step that merges and
de-duplicates findings. Two passes may use the same model: their agreement
alone is not evidence of independent cross-model confirmation.

Since 0.13.0, all four roles default to the native `claw` harness with **no
model, provider or vendor fallback pinned in the bot**. The installation's
routing policy chooses them. Actual run telemetry identifies the model used.

```
diff_precheck → topology → reviewer (or reviewer_glance)
                        → reviewer + reviewer_alternate (paired)
reviewer* → merge_reviews → converge → pr_gate → publish_review → publish_health
```

The review remains read-only. Publication, scope checks and the merge gate
remain deterministic; the model drafts findings and the merged report.

## Scope

Reviewers audit `git diff $(git merge-base {{base_ref}} HEAD)` — the
**working-tree** diff against the merge-base, so both committed and
uncommitted branch changes are reviewed. To review **only** the
uncommitted working tree, run with `--var base_ref=HEAD`.

## Inputs

All inputs are workflow `vars` (override with `--var name=value`):

| Var | Default | Description |
|---|---|---|
| `workspace_dir` | `${PROJECT_DIR}` | Repo to review (the run's workspace). |
| `base_ref` | `main` | Ref to diff against (`merge-base(base_ref, HEAD)` vs working tree). `HEAD` = uncommitted only. |
| `scope_notes` | `""` | Free-text steering passed to the selected reviewer(s). |
| `prior_pushback` | `""` | What a fixer already did with an EARLIER review of this same PR, per finding id: fixed (with the commit), contested (with its argument), or deferred. Stamped at launch by the engine when such a run exists; empty is the normal case. This is what keeps a review↔fix pair converging instead of oscillating — a contested finding returns only against NEW evidence. It is **not** an instruction to drop it: a wrong argument must be answered, and a finding that is still real still counts against the gate. |
| `severity_threshold` | `low` | Drop findings below this (low < medium < high < critical). |
| `max_findings` | `40` | Cap on issues/rows (highest severity first); a capped run says so. |
| `post_to_board` | `true` | File findings on the native board; `false` = report only. |
| `report_path` | `.review-pr/findings.md` | Markdown report destination (gitignorable; not under `.iterion/`). |
| `pr_url` | `""` | When set, ALSO publish the review onto this PR (see below). Empty = board + report only. |
| `pr_review_mode` | `inline` | How the PR review is posted: `inline` (per-line comments) or `summary` (one comment). |
| `review_mode` | `single` | Reviewer topology: `single`, `paired`, or `auto`. `single` is the DECLARED default, read only where no injection runs; every injecting lane resolves an UNSET `review_mode` as `auto`, which is `single` on every host — a `paired` review is a deliberate spend. The retired spellings `mono`/`dual` still read as `single`/`paired`. |
| `gate_enabled` | `true` | Ask the server to post a deterministic commit-status gate with the review. |
| `gate_severity` | `high` | Lowest finding severity that makes the gate fail. |
| `gate_context` | `revi/review` | Commit-status context; use a shared context when another bot gates different PRs in the same repo. |
| `publish_mode` | `""` | Evaluation mode: `off` runs the whole review and publishes nothing — no review, no merge-gate status, no board issue (see Evaluation mode below). Set by an operator or a bot holding `board.create`, never by a webhook payload; hidden from the launch form. |
| `fixer_hint` | *(empty)* | Sentence published with the findings when this repo has a fixer to escalate to. Empty omits the line: the reviewer does not advertise a fixer on its own initiative. `{finding}` is replaced by the first finding's id. |

## Run

```bash
iterion run bots/review-pr/main.bot \
  --var workspace_dir=/path/to/repo \
  --var base_ref=main

# Explicitly pay for both reviewer families:
iterion run bots/review-pr/main.bot \
  --var base_ref=main \
  --var review_mode=dual
```

Findings land on the native board under the label `source:revi`; the
markdown report is written to `report_path`. Surface a run's output with
`iterion report --run-id <id>`.

## Publish onto a forge PR (`--var pr_url=…`)

Give Revi a pull-request URL (merge request on GitLab) and it ALSO posts its findings onto
that PR as a real forge review — one inline comment per finding anchored
to `file:line`, with a one-click ` ```suggestion ` block when the
finding carries a concrete replacement, plus a summary comment. The
board + report still run; the PR review is additive.

The review ends with a collapsed **Détails du run IA · Iterion** block. It
shows the run id, linked to the instance's normal run page (login and run access
rights still apply), and cumulative token total at publication, plus each executed
review/synthesis node's served model, harness, reasoning effort and tokens.
Values come from engine metadata; absent telemetry is marked unavailable. The
effort is the level the node's first model request carried — as claw put it on
the wire, as claude_code handed it to the CLI, as the executor handed it to
the other harnesses — with who decided it: `cellule` (a routing cell),
`lancement` (the launch's own override), `surcharge` (either, when the run
cannot tell), `nœud` (the node's own setting), `arête` (an upstream edge), the gateway's feed when it replaced the level
asked for (`high (feed pliage ; demandé medium)`), `harness` when the harness
sent another level, none (`non envoyé`) or its default; `abaissé à low
(récupération)` marks an answer that came from a later request at a lower
effort. It is what the run sent, not a provider measurement. Token counts
accumulate calls, including repeated context; they are not the session's
context-window size.

```bash
# Check out the PR's branch locally, then:
iterion run bots/review-pr/main.bot \
  --var workspace_dir=/path/to/repo \
  --var base_ref=main \
  --var pr_url=https://github.com/owner/repo/pull/42
```

- **Deterministic + tokenless-in-workspace.** `publish_review` is a tool
  node (no LLM): it POSTs the findings to the iterion server's
  `POST /api/v1/forge/publish-review` endpoint, authenticated by an
  ephemeral per-run token the server injects at launch as the
  `forge_publish_url` / `forge_publish_token` vars. The SERVER posts the
  review through the team forge connection's live client (a GitHub App
  connection mints a fresh installation token per call), so no forge
  credential ever sits in the run's workspace and a token can't expire
  mid-run. Forge-agnostic: the endpoint dispatches by the connection's
  provider (GitHub / GitLab / Forgejo-Gitea); no forge names in the
  workflow.
- **Diff model (v1).** Revi reviews the LOCAL checkout (`base_ref..HEAD`)
  and publishes to `pr_url`; check out the PR branch and pass its base
  as `base_ref`. Auto-resolving base/head from the URL is a planned
  enhancement.
- **Workspace anomaly (#1666).** The workspace must equal the tree under
  review. `diff_precheck` reports any TRACKED uncommitted entry
  (`git status --porcelain -z`, untracked scratch and engine/tooling tree
  noise excluded — neither enters the review's diff scope) as
  `workspace_anomaly`; the reviewers scope those files out WHOLE
  (committed hunks included), and `publish_review` strips any finding
  still anchored on a drifted file from the PR findings and reports it
  under a "workspace anomaly" section naming the file and the difference
  — an edit the PR does not contain is workspace state, never a finding
  against the change under review. A finding is routed on its ANCHOR,
  compared WHOLE with an entry (its rendering normalized first, to a
  fixpoint: `./path`, `/path` and this workspace's own absolute path are the
  same file), and a KEPT finding is published under that same normalization
  — the forge anchors an inline comment on a repo-relative path, and one
  rooted rendering 422s a create-review call into its
  fold-everything-into-the-body fallback, costing the review every inline
  comment. (`finding_id` stays on the raw anchor: the engine re-derives it
  for the fixer's digest from the path as written, and has no workspace path
  to strip.) A diff file header renders the same path as `a/path` / `b/path`
  and the prompt orders the reviewer to read that diff, so those two are
  normalized as well — but against the WORKSPACE, not blindly: the prefix is
  dropped only where the workspace does not hold the prefixed path and does
  hold (or reports uncommitted) the stripped one, so a repo owning a
  top-level `a/` or `b/` keeps its own anchor on the channel that decides a
  merge. An anchor the workspace resolves neither way stays as written and
  422s as it did before: a path the change deletes, a rendering climbing out
  through `..`, an absolute path outside the workspace (an uncommitted
  deletion still resolves — its porcelain entry names it). The name-shaped
  match of the free-text channels below is deliberately not
  accepted on this channel: it cannot tell a drifted file from a namesake,
  and here that ambiguity would decide a merge — so a finding anchored on
  a bare basename stays the pull request's, loud, beside the anomaly
  section naming the drift. Reclassified findings stay visible:
  the workspace-anomaly section and the gate note always carry their
  count (a green gate never reads as approval by omission), and when the
  strip empties the finding list the review headline itself names the
  reclassification instead of claiming a clean review. A failed status
  read publishes the "?" marker: nothing is stripped and the review says
  the workspace state could not be verified.
  The three reviewer-authored free texts are routed the same way (#1674):
  a `questions` line, or a `ticket_conformance` verdict that would be
  charged to the PR as a gap, prints under the anomaly section as
  reclassified instead of under "À confirmer" / "Écarts au ticket" — a
  question about an edit the PR does not contain costs the author a
  written answer for someone else's workspace; a `scanned_areas` entry
  naming one prints under "Périmètre déclaré nommant un fichier non commité
  listé ci-dessus, donc non publié comme revu" instead of inside "Périmètre
  revu", which would claim an audit of a file rule 2d puts out of scope
  whole — the line says what the name match establishes and never that the
  file went unreviewed, which it cannot know (see the basename collisions
  below). A verdict claiming no gap is left alone: `covered` prints
  nowhere and `unverifiable` keeps its own list, so routing either would
  publish a ticket gap the reviewer never wrote. The verdict is read off
  the line's first field — the text up to its first colon, or the whole
  URL when the ref is rendered as one, which is how a PR body writes its
  `Closes` line; a reason mentioning `covered` after a later colon still
  reads as the gap it is.
  None of the three carries a file anchor, so the match is on the NAME:
  the entry's path — bare, or rooted as `./path`, `/path` or this
  workspace's own absolute path, the form the prompt hands the reviewer —
  or any of its segment suffixes that carries an extension or a directory
  (a reviewer names the file as prose does, by its basename; a bare
  extension-less segment like `changes` is never matched as a suffix).
  A rooted rendering has to OPEN its word — line start, or after a space,
  a bracket or a backtick — because `~/catalog.md` and `file:/catalog.md`
  name files outside this workspace (a quoted rendering is that set's
  residual). A whole path that is ONE extension-less segment is both a path
  and an English word (a root-level `build`, `test` or `run` script):
  carrying no uppercase letter it is matched only in a rooted rendering,
  since a bare one would hand every question using that word, and the axis
  token of every `scanned_areas` entry, to the anomaly; carrying a capital
  (`LICENSE`, `Makefile`, `Dockerfile`) it names the file in prose and is
  matched bare too.
  The boundaries are deliberately asymmetric: a longer or prefixed name
  (`catalog.mdx`, `my-catalog.md`, `catalog.md-old`) and a path merely
  ENDING with the entry's path (`vendor/<path>`, reachable 548 times in
  this tree) stay ordinary questions, while a neighbour named by its BARE
  basename is reclassified — 5056 of 13993 tracked files share a basename,
  so the published line claims only what the match establishes (the line
  names an uncommitted entry), never that the question is outside the PR's
  diff. A forge blob URL, whose path sits under an arbitrary ref, is
  indistinguishable from those sibling paths and stays a question. The match
  is case-sensitive and literal, so a name capitalised to open a sentence
  (`Iterion-bot-catalog.md`) and a file described without being named stay
  questions as well: rule 2d is the guard, this routing only its backstop,
  and both prompt sites say so rather than promising the routing is total.
  Scope: the sanitisation covers the FORGE publication (summary, inline
  comments, gate); the board/markdown report written upstream by
  `emit`/`converge` may still carry a drift-drawn finding or question a
  reviewer filed against rule 2d — and so may the prior-review digest a
  later fixer run starts from, which reads that same upstream merged set
  (through `pr_gate`'s artifact, whichever twin merged). Empty in
  `base_ref: HEAD` mode, where uncommitted work IS the review's object.
- **Anti-façade.** The endpoint re-fetches the posted review to count the
  comments the forge actually stored (falling back to a summary-only
  review when inline anchors are rejected — findings are folded into the
  body, never dropped), and a deterministic `publish_health` gate raises
  a loud banner if findings existed but zero inline comments landed. The
  endpoint's `fallback` travels structured to that gate. `summary` says
  every finding is in the review body: the forge refused the anchors and
  they were folded, the server folded them (`pr_review_mode: summary`), or
  `publish_review` wrote them there because none had a diff anchor (no
  file:line, or HEAD moved). `partial` says fewer landed than were sent:
  GitLab folds the missing ones, GitHub and Forgejo do not (a re-fetch
  shortfall), so with zero inline comments it is no fold; the endpoint
  also answers `partial`, never `summary`, in any mode, once it dropped a
  submitted comment as unanchorable (in neither the body nor inline). A published
  review whose body landed with a `summary` fold reads `forge publish OK …
  folded into the review body`, not degraded; a published review with no
  fold (`partial` included) is `INLINE COMMENTS MISSING` (degraded); only a
  review that did not publish keeps `FORGE PUBLISH FAILED` and its auth
  advice. The gate counts what the review carries, not only converge's
  own `total_findings`: `publish_review` reports `findings_in_review` (the
  PR findings it put in the review, after the reviewer recovery, the merge
  floor and the workspace-anomaly strip), `comments_sent` and
  `findings_reclassified`, and a loss is judged against the larger count —
  a converge count of 0 over findings the merge floor restored no longer
  hides their loss. `INLINE COMMENTS MISSING` counts the inline comments
  actually sent and names the findings that went into the body instead,
  or, when none was sent, the merge step's count against what the review
  carries; findings that all sit on uncommitted workspace entries read
  `FINDINGS RECLASSIFIED` (degraded: the body lists them by title only);
  and a `publish_output` with no findings count (another review-pr
  version's, on a resume) reads `FINDINGS COUNT UNKNOWN` (degraded) when
  nothing landed inline and nothing reports a fold — never as zero
  findings. An
  HTTP 200 can also carry `body_missing=true` when inline comments landed
  but the summary note did not: this is `degraded=true`, with an explicit
  "review body did not land" banner and no claim that rejected anchors were
  folded. The board + report still succeed, so fix the forge connection and
  re-run with the same `pr_url`.
- **Stale-review guard.** The inline findings anchor to `file:line`
  positions computed against the tree the reviewers judged — the worktree
  HEAD `diff_precheck` captured as `reviewed_sha`. `publish_review`
  re-reads HEAD before posting and, if it has moved, **posts no inline
  comment** rather than landing comments on lines that have since shifted:
  every finding goes into the review body, unanchored (`fallback`
  `summary`), under a warning telling you to re-run with the same `pr_url`
  for a fresh review. Within a single run Revi is read-only, so HEAD never
  drifts between the two nodes — the guard bites on a **resume** after the
  branch advanced (and any future mid-run mutation). Fail-open: it fires
  only when both SHAs read cleanly and differ, so a normal publish is
  never blocked, and the board + report already ran, so no findings are
  lost.
- **Deterministic merge gate.** With `gate_enabled: true`, the publish node
  counts findings at or above `gate_severity` and asks the server to post
  `gate_context` on the PR head (`success` for zero, `failure` otherwise).
  The LLM never chooses the gate result. The status is advisory until the repo
  requires that context in branch protection; see
  [Merge gate](../../docs/merge-gate.md).

## Evaluation mode (`publish_mode=off`)

For measuring a review's cost and quality on a live pull request without
posting on it (#3283). The run does everything — reviewers, merge, the merge
floor, the workspace-anomaly strip, the request `publish_review` builds and
the gate verdict it would carry — and then:

- `publish_review` sends nothing to the forge-publish endpoint: no review, no
  inline comment, no commit status. It needs no publish grant, and the
  server mints it none. Its output is `published: false`, `evaluation:
  true`, `gate_requested: false` (on every exit of such a run), the counts
  the request carried (`findings_in_review`, `comments_sent`) and a
  `skipped_reason` opening on `evaluation mode (publish_mode=off)` that names
  the gate verdict it would have posted, with the gate's note when it has
  one (a gate that fails closed because no diff could be read says so).
- `tier_expand` resolves `post_to_board` to `false` whatever it says, so the
  merge step files no board issue. The workspace report (`report_path`) is
  still written: it is the run's scratch, not the team's.
- `publish_health` judges the withheld review as the forge would have taken
  it — every inline comment it built landed, its body landed, a review with
  no anchored finding is the summary fold. Nothing else wrong reads
  `evaluation mode`, not degraded and never `forge publish OK`; whatever
  the default mode reads as degraded in what the review carries stays
  degraded, prefixed by evaluation mode — a lost finding set (the merge step
  counted findings the review does not carry), findings all reclassified as
  workspace anomaly, a refused placeholder review.
- The server holds the run to it: no in-flight claim, no synthetic failure
  or relaunch, no pause or DLQ comment, no publish grant, and its review is
  never handed to a fixer as the pull request's prior review
  ([merge gate](../../docs/merge-gate.md#evaluation-mode)).

Operators set the var — a launch's `--var` or `bot_args`, a remote launch,
an integration's pinned launch vars — and so can a bot holding
`board.create`, through a card's `bot_args`. A pull request's author or a
webhook payload never can: the webhook lanes build their vars from fixed
payload keys, and no manifest channel they layer may carry it, in any bot of
the catalogue (`bots/publish_mode_eval_test.go`). The server reads the
literal: a `$` expansion is refused at its launch admission. The read-only
contract of the reviewers and the merge step stays prompt-enforced in this
mode, as it is in the default one.

## Read-only by construction

No node mutates source. `reviewer` runs on `claw` and is given only
read tools (`bash`, `read_file`, `glob`, `grep` — no
`write_file`/`file_edit`), so it can run git and read the workspace but has
no structured path to edit it.
The claude reviewers declare `readonly: true`, which
is a **scheduling** declaration — "this node mutates no workspace file", the
promise that lets dual fan both reviewers onto one worktree — and a tool
boundary, with the lever each backend has: `codex` an OS sandbox, `pi` a
readers-only tool list, `claude_code` the withholding of the file-writing
tools whatever the node's `tools:` list says — on the reviewer roles that
list is `bash`, `read_file`, `glob`, `grep` (since 0.9.17) — plus the
worktree-moving pair; `claw`, `opencode` and `cliagent` do not read
the flag at all, so there the `tools:` list is the only bound. It is not a
sandbox on `claude_code` either — the native shell stays — so their prompt
and their output schema still carry the rest. The declared list does bound
the roster on `claude_code` too: a non-empty list installs
`--disallowedTools`, taking `Task`/`WebFetch`/`Skill` off the node on every
run — and it is required anyway, because on `claw` an empty list is no
tools at all (SocialGouv/iterion#2705: a listless reviewer reviewed
nothing and greened the gate). The one downstream merge
step — `converge` — writes only the report file and creates board issues
over MCP. It declares three file tools (`read_file` for the iterion-board
skill, `write_file` for the report, `glob`); it has carried them since
0.9.16 (it runs on `claw`, where a `tools:` list is the node's WHOLE surface
and an empty one is no tools at all), and a dispatch that merged with
tool_count 0 — no report, no board issue, the capability grant inert — is
exactly the failure the list closes. The board operations ride either list as the
`mcp__iterion_board__` names the prompts call, and the step is the same
step on either route. (`iterion-board.md`, which both prompts name as
pre-reading, is not shipped in this bundle — a workspace may carry it
under `.claude/skills/`; when it is absent the merge still works, because
STEP 3 of the merge prompt spells the whole tool contract inline.)

## Cost posture: no ambient MCP, a byte-stable prefix

The reviewer and merge roles inherit **no** ambient MCP server (`mcp: inherit:
false`, 0.9.25): the platform's plugin servers ride every tooled node by
doctrine, which hung roughly 20k tokens of tool schemas beside the four
declared tools per request — about $0.19-0.44 a run on the sampled runs,
for tools no reviewer step ever called (2026-11-13 sample, #3283). The
declared `tools:` list stays the reviewer's whole surface on claw and its
roster narrowing on claude_code; the merge opts out too (the board
capability's append is engine-side, not ambient).

The system prompts the reviewers and the merge read (`review_system`,
`emit_system`) carry **no template**: every per-run value — the resolved
base sha, the workspace, the changed-file count, the anomaly list, the
tier and the severity floor — rides the user message (a REVIEW SCOPE block
on both reviewer lanes, the pre-existing block on `emit_user`), so two
runs of the same node in two checkouts send the same SYSTEM bytes and tool
schemas and a provider's prefix cache serves the second from the first.
The proof compares the ASSEMBLED request byte for byte across two
workspaces (`TestReviewPrAssembledRequestIsByteStableAcrossWorkspaces`,
`pkg/backend/model`); a guard at the source names any template that
sneaks back in (`TestReviewPrSystemPromptsCarryNoRunSpecificText`, `bots`).

<a id="roles-routes-and-the-merge-step"></a>

## Model routing (0.13.0)

| Role | Selector | Default harness |
|---|---|---|
| Main reviewer | `review-pr/reviewer` | `claw` |
| Glance reviewer | `review-pr/reviewer_glance` | `claw` |
| Additional paired pass | `review-pr/reviewer_alternate` | `claw` |
| Merge | `review-pr/converge` | `claw` |

These roles inherit Iterion's existing routing overrides. Without an override,
the claw executor uses its existing credential-aware model detection, subject
to the allowed providers. This is not a promise that every account has a usable
route: configure an explicit, funded routing policy for a cloud deployment.
A policy may also select a different supported harness; tool and capability
compatibility checks still apply. Model agnosticism does not mean every model
has been qualified for code review.

For Pliage/Scaleway, the intended deployment default is DeepSeek v4.1 Flash;
GLM 5.4 belongs on Z.ai. These are deployment choices, not bot literals.
`revi-converse/converse_agent` follows the same contract since 0.3.0.
The [gateway policy example](../../pkg/server/cloudpublisher/testdata/revi_gateway_routing.json)
covers all roles and supervisors explicitly.

The supervisor ids remain `supervisor:pacer` (alternate pass) and
`supervisor:pacer_gpt` (primary/glance pass) for existing routing compatibility.
They no longer pin a model either. **Node wildcards do not configure
supervisors**: use their explicit supervisor selectors. In particular, a
supervisor watching a gateway route requires an explicit model pin; the
existing evaluator parks that supervision rather than silently using another
provider. Configure and check these routes before a production rollout.

Migration from 0.12.x: ordinary role selectors stay valid. The authored
`reviewer_alternate#glm` fallback no longer exists; remove obsolete fallback
cells and choose the desired route explicitly. No stored installation policy
is rewritten by this bundle change. Review the resolved routes before rollout,
including installations that previously relied on the bot's vendor defaults.

## Merge integrity

The merge step is an LLM call, and `publish_review` does not take its word
for what it dropped. When the merged `findings` is unreadable, publish falls
back to the reviewers' own arrays (the degraded recovery). When it is readable
but **short**, the **merge floor** restores it: the merge's contract is
dedupe, threshold and cap, and none of the three removes a finding at or above
`severity_threshold` while `max_findings` has room. So every reviewer finding
at or above the threshold that no merged finding covers is put back, most
severe first, up to the cap. "Covers" means a merged finding at least as
severe as the dropped one, since a dedupe keeps the higher severity. It must
also share the finding id (file and title), or sit on the same file, compared
the way the inline comment anchors it, with line ranges at most 3 lines
apart: that is where a deduplicated pair keeps its one anchor. The cover only
ever compares against converge's own output and the other reviewer's
restorations — two findings the same reviewer wrote separately are not twins,
and both are restored. Items that are not findings count nowhere: not under
the cap, not in the header, not in the gate total; neither does a finding the
anomaly strip reclassifies, so a drifted file cannot eat the restoration
budget. This was observed on
`deepseek-v4.1-flash` (SocialGouv/iterion#3091): three medium findings went
in, `[]` came out, and the PR was told nothing was found. The summary
(« Fusion incomplète ») and the gate note both name the restoration, counted
after the workspace-anomaly strip so a reclassified finding is not claimed.
The threshold and cap reach the tool node on the `pr_gate -> publish_review`
edge, taken from `tier_expand`'s resolved values. If they cannot be read, the
floor restores at every severity and without a cap: a posted finding can be
dismissed, but a dropped one is never seen.

## Historical migration to role ids (0.10.0)

A routing cell names a node by id. The role rename (ADR-169) retired
`reviewer_gpt`, `reviewer_claude`, `reviewer_gpt_glance`,
`reviewer_claude_glance` and `converge_gpt`, so a block still carrying them
decides **nothing**: the launch falls back on this bot's literals and the
cell's effort goes with it — silently. `scripts/ops/revi-effort-cells.py
migrate-ids` rewrites a stored block in place (backup first, read-back
after), and `--dry-run` says what it would do.

The catalogue serves **one** version of this bot to every integration, so
the roll that ships 0.10.0 moves them all at once, and a block spelled for
either side is inert on the other: migrating before the roll strands the
runs still on 0.9.x, migrating after it strands the runs in between. The
migration therefore runs in two phases around the roll:

```
iterion remote login                      # the operator's own session
# before the roll: the role cells are written BESIDE the retired ones
scripts/ops/revi-effort-cells.py migrate-ids --stage --dir backups/revi --all --dry-run
scripts/ops/revi-effort-cells.py migrate-ids --stage --dir backups/revi --all --yes
# roll; once every replica serves 0.10.0, the block becomes the roles alone
scripts/ops/revi-effort-cells.py migrate-ids --prune --dir backups/revi --all --dry-run
scripts/ops/revi-effort-cells.py migrate-ids --prune --dir backups/revi --all --yes
```

While staged, each bundle finds its own selectors and warns about the
others (a cell naming no node pins nothing). Both phases start from the block
saved before the first write, so `--prune` must be given the `--dir` of the
`--stage`; a block changed between the two, or staged from another dir, is
refused rather than overwritten.

A **launch var** still carrying `mono_family` is admitted and ignored (the
var stays declared for exactly that); a stored `review_mode=mono|dual` is
resolved to `single|paired` at launch. One case is not covered: a run that
was **frozen before the rename and is resumed** replays its own inputs, and
nothing rewrites them — the bot's guards read `paired` and see `dual`, so
such a run resumes as a `single` review. Resuming it under the new vocabulary
means launching a fresh run.

An integration with **no** `mono_family` launch var is ambiguous — the old
engine resolved its family from the credentials at launch — so where the two
readings migrate its block differently the command prints `AMBIGUOUS`,
writes nothing, and waits for `--assume-family claude|gpt`. Otherwise the
mapping is per bot **and per the topology the integration ran**, read from
its own `launch_vars`: the node it ran as its reviewer becomes
`reviewer`, the other becomes `reviewer_alternate`. The old default was
mono-claude (`mono_family` unset), so on most integrations `reviewer_claude`
→ `reviewer`, `reviewer_claude_glance` → `reviewer_glance` and `reviewer_gpt`
→ `reviewer_alternate`; a `mono_family=gpt` integration maps the other way,
and a paired one (`review_mode=dual`, or the audit tier) follows this bot's
literal (`reviewer_gpt` → `reviewer`). The merge keeps the cell of the step
that ran: `converge_gpt` → `converge` on mono-gpt only, dropped everywhere
else (it never ran). `converge` is the one name both versions give a
different node, so on a staged mono-gpt block a 0.9.x audit-tier merge reads
the gpt twin's cell until the roll. The supervisors keep their names, and a
name says which route its pacer watches (`pacer` the claude route,
`pacer_gpt` the gpt one): where the reviewer changes route (mono-claude), the
two pacer cells swap with it. Cells no node takes any more are dropped
(`reviewer_<other>_glance`, the `#glm` routes of nodes on claw). `evolve`'s
`review_claude`/`review_gpt` follow the same rule. A **glob** cell is reported,
never rewritten (`review-pr/reviewer_*` no longer covers `reviewer`): the
command prints a `GLOB` line and exits non-zero until the operator rewrites
it. The block it overwrites is saved as `<id>.pre-migrate-ids.json`, never
over the effort procedure's backup. And the engine stays compatible the
other way: an integration still pinned to review-pr ≤ 0.9.25 is handed
`mono`/`dual` — the spelling its own enum accepts — and, on a single run
with no pin, the `mono_family` the old resolver would have picked from the
credentials (claude when backed, else gpt), so a GPT-only tenant's old
bundle does not fall onto nodes nothing serves.

## Layout — a bot in several files

`main.bot` holds the header, the vars, the secrets, the supervisor and the workflow; the
rest lives beside it under `lib/` and is reached through the `import` lines at the head of
the main — `lib/schemas.bot` (the schemas), `lib/prompts.bot` (the prompts), `lib/nodes.bot`
(the nodes). The four files are ONE program: `iterion validate`, `run`, the studio and a
remote launch read the unit; the manifest's `requires.iterion` names the release that reads
`import`. See docs/dsl.md, "import — a bot in several files".
