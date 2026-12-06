# security-posture (Yellow Card) — run log

## 2026-12-03 — 0.2.0: enforce served, not yet run live

- What changed: the enforce path, hardened after the cross-family review of 0.1.0 and Revi's
  last threads ([security-bots.md](../security-bots.md#yellow-card--the-repositorys-security-posture)).
  - A dismissal rests on the files its triage cited, read again on the default branch first.
  - A node run again after a crash sends nothing twice (dismiss), keeps its own push (lease,
    save_state), and a worker marker left by a dead preflight is taken over.
  - Every dismiss push renews the lease; the posture issue is written only with 15 minutes left.
  - The run's decisions are pushed before the board work; `unconfirmed` is settled by the forge.
  - `experimental_enforce` is gone: an enforce row dismisses.
- Cost on upgrade: classifier 2 records the cited files, so every classification of 0.1.0 is
  triaged once more, `max_triage_per_run` at a time, most severe first.
- Method: the hermetic witnesses in `e2e/security_posture_test.go`, each guard seen red under
  its own mutation (the PR lists them).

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
  says so. The enforce path ships hardened in 0.2.0, after the cross-family review
  (4 rounds) found its last defects there.
- Not yet: remediation pull requests and the Vetty launch (P1b, #3998). A live run, its cost,
  and the channel table on a real repository come with the first enablement.
