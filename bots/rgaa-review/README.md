# Inclusion (`rgaa-review`) — an RGAA review of a pull request

Inclusion reviews the accessibility of what a pull request **changes**,
against RGAA 4.1.2, and posts what it finds as inline review comments. It is
the pull-request counterpart of Acci (`rgaa-audit`): same engine, same
verdict contract, same fold, but scoped to the diff, so a review costs a few
criteria instead of a whole audit.

It is read-only: it never edits, fixes or commits code.

## What a run does

```
diff_precheck ─┬─ no interface file changed / scope unreadable ─────────────┐
               └─ prepare ─► static_audit ─┬─ nothing auditable ────────────┤
                                           └─ worklist ─┬─ nothing kept ────┤
                                                        └─ adjudicate ─► fold ┤
                                                                              ▼
                                                 publish_review ─► publish_health
```

1. **`diff_precheck`** (no model) — the merge-base of `HEAD` and `base_ref`
   (refreshed from `origin` first), the changed files, and the user-interface
   ones among them: `.tsx .jsx .html .htm .xhtml .vue .svelte .astro .css .scss`
   still present in the checkout, under `package_dir` (see
   [Monorepos](#monorepos-package_dir)). An empty diff, or one with no interface
   file, goes straight to the publish step: « rien à relire », a `success`
   status, **no engine and no model call**. A diff that cannot be computed
   fails closed (see below).
2. **`prepare`** — the pinned [ultra11y](https://github.com/SocialGouv/ultra11y)
   engine, resolved and fingerprinted exactly as Acci resolves it
   (`ULTRA11Y_BIN` → global npm install → `ULTRA11Y_HOME` → a per-run
   `npm install ultra11y@<pin>`; version, size and sha256 of the entry file
   checked before anything of it runs, and before every later call).
3. **`static_audit`** — `ultra11y audit --since <base_sha> --graph --exclude ../** --standard rgaa`, run from `package_dir` like every
   engine call.
4. **`worklist`** — `ultra11y verify --manual --since <base_sha> --no-web`:
   the engine keeps only the criteria the change gives something to rule on
   (`scope.keptCriteria`; a criterion with nothing in the diff is dropped, not
   billed) and writes `review.json`, its findings on the changed files. The engine scopes
   criteria by evidence in those files, not by individual changed lines. Nothing kept → no model call: the engine's findings are the review.
5. **`adjudicate`** — ONE read-only agent (`read_file`, `glob`, `grep`) rules
   on the kept criteria, reading the engine's per-criterion briefs and verdict
   contract (`skills/adjudication-protocol.md`, shared with Acci). At most
   `max_criteria` (25) are put to it; the rest stay « à évaluer » and the
   summary names them.
6. **`fold`** — the verdicts, held to the shapes the engine's gate survives
   (citations must be the criterion's own evidence anchors), folded with
   `ultra11y verify --apply <run>/adjudication.json`. What the engine refuses
   stays « à évaluer ».
7. **`publish_review`** — the engine's findings and the non-conformities the
   fold accepted are compared with the added/modified line ranges captured
   by `diff_precheck`. Findings on those lines become inline comments (`RGAA <criterion> · <severity> —
   <message>`, with the engine's remediation), under a French summary — «
   Inclusion — N non-conformités RGAA sur les fichiers modifiés. » — that ends
   with the link to the run. Posted through the iterion server's deterministic
   publish endpoint, like Revi: the run holds no posting credential.
   **`publish_health`** says so when the review, its body, its comments or its
   status did not land.

## The `inclusion/rgaa` status is informational

The publish step also posts a commit status, `inclusion/rgaa` by default
(`gate_context`):

- `success` when no finding reaches `gate_severity` (`bloquant` by default;
  `majeur` or `mineur` to be stricter) and none needs attribution, or when
  no interface file changed;
- `failure` otherwise, including unattributed contextual findings — and
  **`failure` when the diff could not be read**:
  an unresolved scope (no merge-base, no checkout, a failed `git diff`) means
  no code was reviewed, and zero findings out of zero files read is not an
  approval (the same fail-closed rule as Revi's).

**Do not list `inclusion/rgaa` among a repository's required checks.** An
adjudicated RGAA verdict is a judgement the fold can still leave « à
évaluer », and criteria that need a rendered page cannot be decided from a
diff at all. The status tells a reviewer where to look; the merge decision
stays human. `gate_enabled=false` posts no status at all.

## Triggers

| Trigger | What happens |
|---|---|
| pull request opened / reopened | a review of the PR (forge invocation, `direct`) |
| `/inclusion` (alias `/rgaa-review`) in a PR comment | a re-review of the same PR |
| `iterion run bots/rgaa-review --var pr_url=… --var base_ref=main` | a review of the local checkout, published to `pr_url` when the server injects a publish grant; built and not published otherwise |

A push to the pull request re-reviews it when the integration enables
re-review on synchronize (the webhook's ReviewOnSync option), as for Revi.

## Variables

| var | default | |
|---|---|---|
| `base_ref` | `main` | the PR's base branch (stamped by the webhook lanes) |
| `pr_url` | — | the pull request to publish on |
| `package_dir` | `.` | the directory the engine runs in, relative to the workspace (see [Monorepos](#monorepos-package_dir)) |
| `scope_notes` | — | the PR's title and body, handed to the agent as **data** |
| `gate_severity` | `bloquant` | the severity that turns the status red |
| `gate_context` | `inclusion/rgaa` | the status context — keep it distinct from a required check |
| `gate_enabled` | `true` | `false` posts no status |
| `max_criteria` | `25` | criteria put to the agent at most (0 = all) |
| `pr_review_mode` | `inline` | `summary` folds every comment into the review body |
| `force_jsx` | `false` | include changed files of other extensions and pass `--jsx` plus their `--ext` values to the engine |
| `exclude_globs` | Acci's, plus specs, e2e, stories, mocks | `**/node_modules/**,**/*.test.*,**/__tests__/**,**/*.spec.*,**/e2e/**,**/*.stories.*,**/__mocks__/**`, passed to `ultra11y audit` |

The adjudicator's route is a literal (`claude_code`, `claude-opus-5-5`); a
deployment re-targets it with a routing cell on `rgaa-review/adjudicate`.

Budget: `max_cost_usd: 5`, `max_duration: 45m`, one branch at a time.

## The engine pin, shared with Acci

The engine pin has ONE authored copy, `bots/rgaa-audit/ultra11y.pin`. This
bundle carries it as its `engine_version` / `engine_sha256` / `engine_size`
var defaults, and
`internal/sweep/sandboximages/rgaa_audit_engine_pin_test.go` holds both bots'
defaults equal to the pin file. Bump the pin there, then both bots.

**Release coupling.** The scoped worklist — `verify --manual --since`, the
`scope` field of its JSON and `review.json` — is ultra11y >= 9.7.0
([SocialGouv/ultra11y#240](https://github.com/SocialGouv/ultra11y/pull/240)),
which the pin carries. `bots/rgaa_review_engine_contract_test.go` runs the
whole chain on the real pinned engine (`ULTRA11Y_BIN`, as Acci's contract
tests), at a repository root and in a monorepo package. Should a pin ever
answer without the diff scope, `worklist` refuses with `ENGINE_CONTRACT`
(naming the pin to bump) instead of paying an agent for an unscoped worklist.

## Monorepos: `package_dir`

Every engine call — `audit`, `verify --manual`, `verify --apply` — runs in
`<workspace>/<package_dir>`, so a monorepo whose application lives in a
package (`packages/app`) gets that package's `.ultra11yrc.json` (sample,
adjudication limits) and its framework detection (Next.js routes) — at the
workspace root the engine sees neither. With `package_dir=packages/app`:

- `diff_precheck` keeps only the interface files changed under
  `packages/app/` and hands them to the engine relative to it
  (`src/Page.tsx`); a change to another package is not reviewed;
- `--since <base_sha>` works unchanged (git resolves the merge-base from any
  subdirectory, and the engine scopes its worklist to the package);
- the engine names every finding from the package, and `publish_review`
  prefixes it back: the inline comments are anchored on
  `packages/app/src/Page.tsx`, the repository path the forge knows.

`package_dir` must be relative, must not climb with `..`, and must name a
directory inside the workspace (a symlink out of it is refused too);
anything else stops the run with `PACKAGE_DIR_INVALID` before any engine or
model. On the webhook lanes, set it per repository in the integration's
operator settings (`launch_vars: { package_dir: packages/app }`, see
[docs/forge-integrations.md](../../docs/forge-integrations.md)); on the
command line, `--var package_dir=packages/app`.

## Typed refusals

| code | when |
|---|---|
| `PACKAGE_DIR_INVALID` | `package_dir` is absolute, climbs with `..`, or is no directory inside the workspace |
| `ENGINE_UNRESOLVED` | no pinned engine could be resolved |
| `ENGINE_HASH_MISMATCH` | an engine answered the pinned version, not the pinned fingerprint |
| `ENGINE_CONTRACT` | the engine cannot scope its worklist to a diff (a pin older than 9.7.0) |
| `AUDIT_INTEGRITY` | the audit changed outside the engine's own fold |
| `UNEXPECTED_REFUSAL` | a node refused with a code the graph does not route |

Credits: [CREDITS.md](CREDITS.md).

## Scope integrity

Changed interface symlinks resolving outside the workspace fail closed before
the engine reads them. Unicode filenames are preserved with a child-process
`core.quotePath=false` setting. The pinned engine still parses newline-separated
Git output: when its path view differs from the NUL-delimited inventory (for
example a tab or leading space in a filename), Inclusion reports an unresolved
scope rather than a clean audit. Forcing JSX on an extensionless file is also
refused because the pinned engine cannot discover it. No repository Git
configuration is changed.

The engine adjudicates whole changed files. Findings on added or modified
lines become inline comments and enter the fixer handoff. Findings elsewhere
remain in a separate summary section, explicitly **not attributed to this PR**:
a deleted attribute can break an element whose opening line is unchanged.
They require human attribution and leave the informational status in failure;
they never produce a clean review or an automatic fixer handoff. Git binary
attributes cannot hide changed lines: this text-source diff uses `--text`. A partial delivery of
inline comments is degraded unless the endpoint guarantees a full summary fold.
