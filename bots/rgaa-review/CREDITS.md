# Credits

Inclusion (`rgaa-review`) is an orchestration. Every accessibility judgement
a run makes — the static rules, the diff-scoped worklist of criteria a static
pass cannot decide, the verdict contract its fold enforces, the findings
anchored on the changed lines (`review.json`) and their remediation text —
belongs to the engine below. The bundle carries no normative text: the
engine writes one brief per criterion at run time, and the agent reads
those.

- **ultra11y** — [SocialGouv/ultra11y](https://github.com/SocialGouv/ultra11y),
  MIT licence, by Maxime Garcia (@maxgfr) and Victor Zeinstra (@Viczei).
  The diff-scoped adjudication this bot is built on (`verify --manual
  --since`, `review.json`) is SocialGouv/ultra11y#240. The pin, shared with
  `rgaa-audit`, is `bots/rgaa-audit/ultra11y.pin`; the dependency closure is
  in `scripts/ultra11y-engine/package-lock.json` at the repository root.
- **RGAA 4.1.2** — Référentiel général d'amélioration de l'accessibilité,
  DINUM, published under the Licence Ouverte 2.0; carried by the engine's
  `rgaa` pack and rendered into the per-criterion briefs.
- **WCAG 2.2** — Web Content Accessibility Guidelines, W3C, under the W3C
  Document License; carried by the engine's core audit.

`skills/adjudication-protocol.md` is a mirror of `rgaa-audit`'s
(`internal/skillshare/families.go`). Everything else in this bundle is MIT,
like the rest of iterion.
