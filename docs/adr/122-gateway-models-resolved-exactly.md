# ADR-122 — A gateway's models are resolved exactly: the operator's table, then a qualified catalog key, offline included

- **Status**: Accepted (2026-10-01, #2028 slice 4; amended 2026-10-13 — provider-first gateway ids, see Amendment)
- **Amended by**: [ADR-131](131-tenant-gateway-credential.md)
- **Amends**: [ADR-042](042-dynamic-model-specs-curated-fallback-async-fetch.md) and [ADR-093](093-model-spec-registry-as-a-leaf-package.md) — for gateway ids only
- Date: 2026-09-30
- Deciders: jo (direction), Claude (analysis)
- Note: numbered 122 — 118 is the merge-gate ADR on main, 119/120/121 are claimed (#2062, the agent-tree slice, and #2119's adaptive-routing ADR, merged 2026-10-02)
- Relates to:
  - [042-dynamic-model-specs-curated-fallback-async-fetch.md](042-dynamic-model-specs-curated-fallback-async-fetch.md) —
    amended for gateway ids only, in two places: its third rejected alternative (an embedded table), and the
    consequence "`ITERION_MODEL_SPECS=off` forces pure curated".
  - [093-model-spec-registry-as-a-leaf-package.md](093-model-spec-registry-as-a-leaf-package.md) —
    amended for gateway ids only: §3 (claw's price tier first) and the consequence "`off` also disables the
    cost tier". Its §5 rule is followed as-is: unknown capability flags are omitted, never invented.
  - Tickets: #2028, #2029, #2005, #2038, #2103 (capability flags), #2099 (operations boundaries).

## Context

A deployment, or a dedicated runner pool (#2029), can serve `openai_compatible/<gateway id>` from its
environment. The gateway is any OpenAI chat-completions endpoint, such as LiteLLM in front of a regional
host, or vLLM. The gateway id is whatever the gateway serves.

We measured a regional LiteLLM gateway. It serves **bare** ids (`gpt-oss-120b`, `deepseek-v4-flash-0731`, …),
and its model-info endpoint is forbidden to the key. The same models exist in models.dev under the upstream
host's provider key (`scaleway/<id>`).

Today's lookups may attach unrelated numbers to such an id, or return unknown:
- **claw's price tier** matches the id's last path segment against OpenRouter's prices;
- **`modelspecs.Lookup`** falls back to a consensus-filtered bare index;
- **the static table** prices `gpt-4o` at OpenAI's rate.

A gateway alias is not a vendor's model. The gateway decides what an alias serves.

An unknown context window compacts at claw's unknown-model threshold (10 000 estimated tokens). That severely
degrades long tool loops. An unknown price makes a node look free to budgets.

The deployments that need a gateway most sit behind a boundary that blocks models.dev. Sandboxed nodes price
and compact inside their container, which has neither the cache nor a route to models.dev.

## Decision

1. **Resolution order for `openai_compatible/<id>`.** Sources are tried one whole entry at a time; fields are
   never merged across sources.
   1. **The operator's table.** `OPENAI_COMPATIBLE_MODELS` maps an exact id to `context_window`,
      `max_output_tokens`, `input_usd_per_mtok` and `output_usd_per_mtok`, as JSON. Decoding is strict:
      unknown fields are refused, and prices come as both or neither.
   2. **Otherwise, the catalog.** When `OPENAI_COMPATIBLE_CATALOG_PROVIDER=q` is set, the lookup uses the
      exact key `q/<id>` in the models.dev table. It takes the live or cached table when that table is loaded
      and holds the key, else the embedded snapshot. "Exact" means exact after the parser's lowercasing of
      model keys.
   3. **Otherwise, unknown.** An explicit warning names both knobs. The answer is never a bare, suffix, claw
      or static-table one.
2. **One immutable record per invocation.** The host resolves once per dispatched invocation, fallback
   element or subbot. The record is `{spec, source, key, as_of, window, max_output, prices}`, and an explicit
   unknown is a record too.
   - Every consumer reads that record: compaction, output annotation (`_gateway_spec`), and the sandbox
     forward (`ITERION_OPENAI_COMPATIBLE_RESOLVED`, the host's answer taking precedence container-side so the
     image's older snapshot cannot disagree across the IPC).
   - Shipped in this slice: compaction sizing, `_gateway_spec`, `Result.ContextWindow`, the estimator branch,
     the sandbox forward. Capability FLAGS stay deferred (#2103 — the struct needs an unknown state before a
     gateway id can declare them), as does the cost-preview incompleteness marker.
   - Accepted residual: the live models.dev table refreshes on a background TTL, so a long tool loop CAN
     cross a refresh — the compaction threshold of a later turn reads the newer table while the stamped
     record is the invocation's final reading. The estimator reads the same static-plus-live sources the
     record does, so the stamp and the price can never disagree; only the window can move mid-loop, which is
     the same semantics every vendor model already has.
   - The record travels to a sandboxed node beside the gateway requirements it must support.
   - The pricing tables are never read again in mid-flight, so a table refresh cannot price one node twice.
3. **What the record drives:**
   - **the price.** The gateway branch runs first in cost estimation, ahead of claw's tier. A price is known
     when both rates are positive.
   - **the compaction threshold**, as `window × the effective ratio` (the authored ratio when set, else 0.85).
     An unknown window keeps claw's unknown-model threshold.
   - **the reported max output and the capabilities response.** Flags the catalog does not carry are omitted.
4. **The snapshot.**
   - **Content:** the flattened models.dev table with its four numeric fields, as canonical JSON with one
     entry per line and sorted keys, plus a header (schema version, source digest, as-of date).
   - **Location:** committed at `pkg/backend/modelspecs/snapshot/models-dev.json` and embedded in the binary
     (about 0.9 MB).
   - **Access:** only through the gateway's exact lookup; it is never indexed into the general registry.
   - **Refresh:** `task models:snapshot`. The committed diff is the review.
   - **Scope of `ITERION_MODEL_SPECS=off`:** it does not disable the snapshot, since reading an embedded file
     is not a fetch.
   - **Age:** a snapshot answer older than 180 days logs a warning.
5. **Provenance travels with the answer.** It appears on the node output, in the step events, in the logs,
   and in the capabilities and cost-preview responses. A preview that contains an unknown route is marked
   incomplete; it never reports a partial total as the complete one.
6. **The gateway is env-funded.** Its spend is attributed to the environment, never to a bundle credential,
   and is not reported as a dropped route. A route whose model or provider depends on `${…}` counts as
   unresolved, never as env-funded, because the publisher's environment is not the runner's.

## Alternatives rejected

- **Operator table only.** Every model must be declared by hand, and a correct public catalog entry goes unused.
- **Qualifier with the live table only.** It fails exactly where a gateway is needed: behind a boundary that
  blocks models.dev.
- **The snapshot as a floor for every lookup.** It brings back ADR-042's drift for vendor models.
- **A bare, consensus, claw or static-table lookup.** Each can price an alias as a different publisher's model.
- **The gateway's own model-info endpoint.** It is gateway-specific, and the measured key cannot read it.
- **A gzipped snapshot.** It is smaller in the binary, but it turns every refresh into an opaque blob that a
  reviewer cannot read. Git already stores the readable file as deltas.
- **Per-consumer re-resolution.** Each meter re-reads the tables at its own moment, so one invocation can be
  priced from two sources.

## Consequences

- A declared or catalogued gateway model gets its price and window offline, and an unknown one is loud.
- The binary grows by about 0.9 MB.
- The snapshot drifts between refreshes. Every answer it gives carries its as-of date.
- ADR-042's reasoning still holds for every non-gateway lookup, because the snapshot is not a general fallback.
- A declared price of 0/0 still reads as unpriced. Declaring a model free is a follow-up.

## Amendment 2026-10-13: provider-first gateway ids

The decision above took the gateway to serve BARE ids (`glm-5.2`), the measured shape when it was written. A
LiteLLM gateway can also name its models provider-first — `scaleway/glm-5.2` — and under
`OPENAI_COMPATIBLE_CATALOG_PROVIDER=scaleway` the exact key `scaleway/scaleway/glm-5.2` resolved to nothing:
the deployment had to carry every id in the operator table. Resolution now tries, once `q/<id>` misses, the id
as-is when its first segment IS `q`. Only the configured qualifier is recognised — another provider's prefix
stays part of the id, so the "no cross-provider fallback" consequence holds. Within each table `q/<id>` is
tried first; across tables the live table (both keys) keeps its precedence over the snapshot, as §1.2 says.
The wire id is untouched: what the gateway serves is what it receives.

## Amendment 2026-10-21 — the gateway may be a bundle credential

From #2005 PR-C' on ([ADR-131](131-tenant-gateway-credential.md) §7), §6's "the gateway is env-funded … never to a bundle credential" is superseded for a run whose team holds an `openai_compatible` key: the key and its base URL are sealed into the run bundle and served before the environment, in-process and in the sandbox. The deployment's `OPENAI_COMPATIBLE_*` environment stays the path of a run that holds no such key (a laptop, a sovereign pool). The resolution order of §1 (operator table, catalog provider) is unchanged: the catalog stays operator-wide. Until PR-C' lands, §6 holds for every run, gateway key stored or not.

## Amendment 2026-10-29 — the snapshot carries the capability flags (schema 2)

§4's **Content** took the snapshot to hold the flattened models.dev table with its *four numeric fields*. It
holds the three capability flags beside them — `reasoning`, `tool_call`, `temperature` — each an OPTIONAL
boolean: a flag the aggregator states crosses with its verdict, a flag it does not state is absent from the
line and reads unknown. ADR-093 §5 ("unknown capability flags are omitted, never invented") therefore holds
word for word; what changes is that models.dev's *stated* verdicts now survive the trip offline.

The reason is measured (#2842, from the adversarial round on #2103): models.dev publishes `tool_call:false`
for 1053 of its 8918 entries, and under the numbers-only schema an offline or cold-start replica answered
every flag unknown — so a published refusal arrived as a warning, and the verdict depended on whether the
live table happened to be loaded.

What that stated false is worth is measured too, and it is not uniform. Of the 2583 bare model names in the
table, 176 have providers that DISAGREE on `tool_call`, and 301 of the 1053 `false` rows sit under such a
name: `llmgateway/claude-sonnet-5` states false where 42 other publishers of `claude-sonnet-5` state true,
`chutes/zai-org/glm-5.3` against 88. For those ids the flag is a gap in one publisher's metadata rather than
knowledge that the model lacks tools — and a reader renders `tool_call:false` as a BLOCKING "this model
cannot call tools" (`studio/src/api/models.ts`) where it rendered a warning. The row is nonetheless served
exactly as published: the snapshot is keyed `provider/model` and a gateway id resolves an EXACT key (§1.2),
so a publisher's verdict never answers for another's — averaging them is the bare-id index's business
(`consensusSpec` nils a flag the publishers contest), and the gateway does not read it.

`OPENAI_COMPATIBLE_MODELS` is therefore load-bearing here, not an exception for exotic deployments: its
entry outranks both models.dev tiers, flags included, so a gateway that really does serve tools on a
contested id is declared `"tool_call": true` there and answered. What bounds the cost meanwhile: the live
tier carries the same rows, so an online replica already refused; the reader's level is a red alert and not
a hard engine gate; and iterion's own routes (`scaleway/glm-5.2`, `glm-5.3`, `gpt-oss-120b`) all publish
`tool_call:true`.

The decision above is untouched: exact resolution, whole-entry precedence, provenance that travels, and the
operator table outranking both models.dev tiers (flags included).

Schema 1 is **not** kept loadable. The snapshot is embedded, so the file and its reader ship in the same
binary; a mismatch is reachable only by hand-editing the file, which the loader refuses by name
("regenerate with `task models:snapshot`"). That refusal is the line this clause rests on, so it carries a
witness: `TestLoadFrom_RefusesWhatTheBinaryCannotRead` drives the loader's own seam (`loadFrom`) over a
schema-1 file, an unreadable header and an unreadable line, and asserts that a refused file answers for no
model at all. Deleting the schema verdict in the production code turns it red — before the seam existed, the
same deletion left the suite green and served the schema-1 rows with every flag reading unknown, which is
#2842. The generator's changelog reads through the same parser as
production (`modelspecs.ReadSnapshot`) and compares entries by VALUE, flags included — the Consequences'
"the committed diff is the review" needs the changelog to be able to SEE a flag flip.

Measured cost: the embedded file goes from 1 132 168 to 1 694 930 bytes, so the Consequences' "about 0.9 MB"
becomes about 1.6 MB of embedded JSON. The gzipped-blob alternative stays rejected for the reason given
above — a reviewer reads the committed diff.
