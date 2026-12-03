# security-posture (Yellow Card) — run log

## 2026-12-03 — 0.1.0 shipped (the posture half), not yet run live

- Status: **built and tested; not yet run on a repository.** It is enabled in `dry_run`
  after the rollout in [forge-security-alerts.md](../forge-security-alerts.md): the release
  carrying the alert endpoints (v7.46.0) and each GitHub App's "Code scanning alerts" and
  "Dependabot alerts" permissions, accepted by the organization.
- Versions: bot security-posture 0.1.0 (`dsl: 2`) · iterion ≥ 7.46.0 (`requires.iterion`).
- What it does: a weekly schedule.
  - It reads the default branch's alerts through the server (no alert credential in the run)
    and triages only what changed, one LLM pass over a bounded batch.
  - It proposes (`dry_run`) or has the server make (`enforce`) the factual dismissals: never
    a critical or unrated alert.
  - It files a board issue for each decision a person owes.
  - It rewrites one posture issue.
  - Its state lives on `iterion/state/security-posture`, leased with `--force-with-lease`.
- Method: the hermetic witnesses in `e2e/security_posture_test.go`. Each node is the real
  compiled program, run against a bare origin, a fake alert server, a fake issues API and a
  board. Ten guards are each seen red under their own mutation (the PR lists them).
- **0.1.0 serves `dry_run` only.** An enforce row makes proposals, and the posture issue
  says so. The enforce path ships hardened in the next version, after the cross-family review
  (4 rounds) found its last defects there. `experimental_enforce` is the explicit escape hatch
  until then.
- Not yet: remediation pull requests and the Vetty launch (P1b, #3998). A live run, its cost,
  and the channel table on a real repository come with the first enablement.
