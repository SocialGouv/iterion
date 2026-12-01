# ADR-181 — Exact runs are born behind a compiled capability, and the v8 cut is the drain

- **Status**: Proposed
- **Date**: 2026-12-01
- **Deciders**: jo (the operator decisions listed under *Open questions*), Claude (the design, the measurements)
- **Relates to**: [ADR-153](153-ports-are-a-semantics-the-engine-runs-not-a-declaration.md) (ports are a semantics; its decision (a) files #2939–#2944, of which #3013 is the durable-values dependency) · the v8 pruning plan (#3533, §8.4 and §9)
- **Serves**: [#3013](https://github.com/SocialGouv/iterion/issues/3013) · epic [#3527](https://github.com/SocialGouv/iterion/issues/3527) · couples with [#3573](https://github.com/SocialGouv/iterion/issues/3573) (migration runner, L6-01) and [#3866](https://github.com/SocialGouv/iterion/pull/3866) (engine floor over the live fleet)

## Context

#3013 asks that exact structured values survive every durable and transport
boundary, without approximation. A `json.Number("9007199254740993")` read back
from a run must not become `9007199254740992`.

R54 slices 1–7 landed on main in #3507 (`a47e4e988`, v7.26.0). They brought:
- the exact record codec;
- format and protocol headers;
- origin-bound stores and streams.

Activation was not part of that work, and no branch contains it. The storage
layer is inactive at runtime (`docs/agents/engine/run-value-formats.md`, first
paragraph). Four switches keep it off on main:

| Where | What it refuses |
|---|---|
| `pkg/store/run_invocation.go:120-129` | An Exact birth: "exact invocation birth is not connected". |
| `pkg/store/value_format.go:150-153` | A `SaveRun` that births Exact. This one stays: a birth is an insert, never an upsert. |
| `pkg/store/run_data_storage.go:11-20` | Protocol 1 (`IncarnationRunData`): `ErrRunDataCapability`. |
| `pkg/store/run.go:389` | New runs get `RunFormatVersion = 1`. |

The issue also sets an ordering rule: every old writer must be upgraded **and
drained** before the first format-2 birth (`run-value-formats.md`, "All old
writers must be upgraded and drained").

The operator decided on 2026-11-23 that v8 waits for this activation. On
2026-12-01 the operator named a carrier for it.

Two independent designs were drafted: "birth-first" and "barrier-first". A judge
spot-checked 15 of their citations against the code at `c42ce1306`. This record
keeps birth-first's structure and grafts barrier-first's safety rules onto it.
It drops barrier-first's per-writer checks. Those checks already exist:
- **FS:** the write path reaches `RequireRunDataStorage` through `loadRunRawContext`, at `pkg/store/store_run.go:290`.
- **Mongo:** the write path reaches it through `decodeRunFormatObservation`, at `pkg/store/mongo/run_metadata_format.go:125`.

## Decision

### D1 — A compiled capability, not a runtime switch

Protocol 1 and Exact births are compiled in only under the build tag
`iterion_exact`.
- A v7.x production binary cannot open protocol 1 at all, whatever its configuration says.
- A `ciguard` test refuses the tag in every release build: Dockerfiles, goreleaser, `release*.yml`.
- A qualification lane runs the store, runview and cli suites under the tag. It covers the incarnation suites that every default run skips today: 12 test files across `pkg/store`, `pkg/runview` and `pkg/cli` call `t.Skip` while admission is off. That lane is the proof.
- The tag is deleted at the flip (D7). From then on, v8 binaries always carry the capability.

### D2 — One birth policy, read in one place

`BirthPolicyOf(store)` returns the conjunction of:
1. the compiled bit;
2. the store's policy, which comes from the migration ledger (D6).

The zero value is Legacy.

Exact is born only as **Exact × Incarnation**. The pair format 2 × protocol 0
is never created, so the `-v2` roots never become live by accident.

### D3 — A birth is one complete insert: the launch preimage

The run document is no longer created and then stamped. A birth inserts a
frozen **`RunLaunchPreimage`**: every field a claimer or a reader can observe of
the launch. This covers:
- the `RunCreateSpec`;
- every field `stampRunMetadata` writes;
- every field the cloud publisher builds;
- a capacity park, in the same insert.

The preimage is encoded once with the exact codec, so an unrepresentable value
is refused before any effect.

**What the store mints, never the caller:** `BirthID`, the epoch, the CAS
version, the schema version, the timestamps, `FormatVersion` and `DataProtocol`.

**Mongo.** The insert joins the `LaunchPersistenceGuard` session. Mongo has no
nested transactions, and today's `mongo/run_create.go` opens its own session.

**Engine.** After an owned Exact birth, the engine's post-birth stamp becomes
an equality check: zero saves.

**Completeness.** A reflection test classifies every `store.Run` field as
store-owned, launch or runtime, so the preimage stays complete as `Run` grows.

### D4 — Children inherit the full data binding

A sub-bot, a fork or a queued pipeline child inherits:
- the parent's format;
- the parent's protocol;
- the parent's `BirthID` link.

Today the sub-bot path copies only the format, so the protocol falls back to 0.

### D5 — Every birth goes through one port

All birth sites go through `store.NewRunInvocation`:
- the local launchers;
- the sub-bot paths;
- fork;
- the pipeline queue;
- operatormcp;
- heartbeat;
- `migrate to-cloud`;
- the cloud publisher.

AST guards refuse any `CreateRun`/`CreateChildRun`/`CreateQueuedRun` outside the
port. They also refuse a caller that sets `Format` or `DataProtocol`.

### D6 — The upgrade-and-drain barrier is a migration step

The drain is proven by a step named `exact-births` on the L6-01 ledger
(`schema_migrations` plus its FS twin), under the A9 contract.

**Census.** Taken on a fingerprinted snapshot, it requires all of the following:
- **Fleet capability.** Every live member of the #3866 registry advertises the capability. Draining and fenced members **count**, because a draining pod still writes. An unreadable registry **refuses**. These are the two rules of the engine floor, deliberately reversed.
- **Queue.** The stream is empty after drain, or every message is at schema 36 or above.
- **Runs.** No non-terminal legacy run remains, unless it is listed for L6-14's typed refusal.
- **Documents.** No premature format-2 or protocol-1 document exists.
- **FS.** No live FS run lock.

**Apply** refuses unless the capability is compiled.

**Boot floor.** It runs before presence join and in `store.New`. It refuses a
store whose ledger capability is **not a subset of** the binary's compiled
capability. That fences a revived v7 binary.

**Window order.** In the v8 window (plan §3) the order is: fence, drain, dump,
`migrate epoch --apply`, reseed (L6-04), then roll with `runnerEpoch`+1.
`exact-births` runs after the other steps, so its census sees the final state.
The first format-2 birth can only come from a v8 pod that opened its store
under a verified ledger.

### D7 — The series, dormant until the flip

Every unit below lands in v7.x, dormant, as a single-concern PR. Each carries a
test seen red under a named code mutation. Store work also runs
`task ci:mongo-conformance` and `task test:race`.

| # | Unit | Depends on |
|---|---|---|
| P1 | Compiled capability + `iterion_exact` qualification lane | — |
| P2 | Witness of the existing protocol-1 writer fence (test only, FS and Mongo) | — |
| P3 | `BirthPolicy` + the Exact arm of `NewRunInvocation`; children inherit the binding | P1 |
| P4 | `RunLaunchPreimage` + its creator (FS; Mongo in the guard session; reserved sub-bot births; park in the same insert) | P3 |
| P5 | Runtime preimage; the owned-birth stamp is a checked no-op | P4 |
| P6 | Local launchers through the port | P5 |
| P7 | Sub-bots, fork, pipeline queue, operatormcp, heartbeat, `migrate to-cloud` through the port | P6, L5-16 |
| P8 | Cloud publisher births through `PersistLaunchBirth` (the legacy path stays byte-identical, golden-tested) | P4 |
| P9 | Runtime numeric contract from the bound format (expressions, vars, branches, loops, child outputs, routing) | P6, P7 |
| P10 | The remaining protocol-1 gates, one PR each: rewind, Mongo query and index paths, cleanup, signed URLs, stream selection | P1 |
| P11 | Queue `value_format` + exact message codec, schema 36 | P8, P9 |
| P12 | Exact HTTP/WS ingress and egress | P10, P11 |
| P13 | Studio lossless JSON for format-2 runs | P12 |
| P14 | Barrier reading over the fleet registry (a capability field on presence) | #3866 |
| P15 | The `exact-births` step + the capability-subset boot floor | #3573, #3574, P14 |
| P17 | **The flip** (breaking, in the hold): delete the tag; the policy comes from the ledger; `RunFormatVersion = 2`; the legacy creators refuse | P1–P15, rehearsal R2 |

P16 (Mongo `v=2` on v8 documents) is optional and waits on an operator decision.

## Consequences

- **Production never runs Exact code before the v8 window.** The rehearsals R1 and R2 on the promoted v8 digests (plan A3) are the only end-to-end proof. The qualification lane runs Exact code on every PR, so the code is not untested; it is untested **in production**.
- **One more release-build guard.** A tag in a release build is a red `ciguard`.
- **The window must count draining pods.** A straggler, for example a rolled-back v7 Deployment, blocks the step instead of writing beside Exact runs.
- **Pre-v7.26 local binaries have neither the header fence nor the boot floor.** One pointed at a fresh v8 store dir is a named residual hazard on `docs/migrations/v8.md`.
- **No legacy run is ever created on a migrated cloud store.**

## Open questions (operator, before P1 code)

1. **Dormancy mechanism.** This record recommends the compiled tag (D1). The alternative is a runtime policy with protocol 1 opened in v7 production ("reader-first"). Its cost: a rolled-back v7.x pod could then save v8 runs and drop the fields v8 adds.
2. **Collections.** Plan L6-D9 says collections stay run-ID keyed. Protocol 1 moves events and logs to per-incarnation collections (`pkg/store/mongo/stream_namespace.go`). Which one holds for v8?
3. **The `-v2` blob roots.** Format 2 selects them whatever the protocol. Should L6-13 delete them, or keep them through v8 to isolate a straggler's bytes?
4. **Per-birth fleet gate, or census and boot floor only?** A per-birth gate keeps the drain continuous after the window, but it turns a NATS KV outage into a launch outage.
5. **P16.** Should v8 Mongo documents carry `v=2`, and is that compatible with the L6-16 single-layout and archive plans?
6. **Processes outside presence.** Migration jobs, operatormcp, desktop pointed at cloud, and self-hosting without NATS do not join presence. Options:
   - give them a third fleet role;
   - forbid them from writing run data;
   - a named hatch, attested at the T-2h GO/NO-GO.
7. **Queue schema 36.** Bump it in v7.x runner-first (recommended), or only at the L6-04 reseed?
8. **JavaScript scope beyond Studio** (codemode and scripthost TS tools). For the Studio parser itself: browser source-text access, or a vendored lossless parser?

## What this does not establish

- **Same-format ABA, revocation of external handles, and Mongo+S3 atomicity.** They stay out of scope, as `run-value-formats.md` already says.
- **The absence of bytes written by a pre-fence binary that was never drained.** The window's scale-to-0 proves it, not a witness.
- **Arbitrary decimal arithmetic.** The numeric contract preserves lexemes and integer range; it does not make expressions decimal-exact.
