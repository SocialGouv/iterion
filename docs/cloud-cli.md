# Cloud CLI — `iterion remote`

`iterion remote` turns the local CLI into a full client for a remote
iterion instance (cloud or self-hosted `iterion server`): every
operator and admin capability of the HTTP API is reachable as a typed
subcommand. The raw escape hatch `iterion remote api <METHOD> <path>`
remains for anything not wrapped; `iterion remote routes` /
`iterion remote openapi` enumerate the live surface.

All commands honour the global `--json` flag: the output is then the
server's response body verbatim (lossless, stable for `jq`).

The same surface is also exposable to MCP agents (Claude Code, desktop,
Cursor): `iterion mcp` serves `remote_*` tools over the same stored
credential, plus the `remote_api` escape hatch — see
[mcp-server.md](mcp-server.md).

## Setup

### Interactive (browser)

```sh
iterion remote login https://iterion.example.com
```

Opens the instance's `/cli-auth` page; you approve in the studio and a
personal access token (`iap_…`) is stored in `~/.iterion/cli-auth.json`.

Headless alternatives:

```sh
iterion remote login https://… --token iap_…          # existing PAT
iterion remote login https://… --email e@x --password …  # mints a CLI PAT
iterion remote login https://… --email e@x --password … --team <id|slug>  # pinned to a team
```

A `--token` (or `ITERION_TOKEN`) login is saved only when the instance
answers `GET /api/auth/me` with that token's account — a JSON identity with
a user id. A redirect is followed nowhere (the token is never sent to its
target) — and when the target is another host the refusal names it as the
URL to log in to instead — and a redirect, an HTML page, an unrelated JSON
body or an error status refuses the login with nothing saved; a server
error (5xx) says to retry once the server answers. `--team` pins the token
a `--email` login mints — a team UUID or a team slug, resolved against your
own org tree under the login's session, like `teams switch`, and saved as
the team's UUID; it is refused with `--token` (a token's team is fixed at
its mint) and with the browser flow (the approval pins the studio's active
team).

`iterion remote status` shows the logged-in instance + account, the
version and commit the instance runs (read from its public
`GET /api/server/info`) and this client's own version — so a session sees
whether a roll is due without reading the code. An instance that does not
tell its version (a release older than the route, an error, an answer that
is not the server's info, no answer within 5 s —
`ITERION_REMOTE_SERVER_INFO_TIMEOUT` raises it) leaves it unknown with the
reason, and the status still succeeds. `--json` prints the whole answer,
the one the operator MCP's `remote_status` gives: `server.version`,
`server.commit`, `client_version`, or `server_info_error` in place of
`server`. When the instance runs another major release, the status still
answers both versions, leaves the account unread and says why in
`major_mismatch`. `iterion remote logout` forgets the credential.

Every request names this client's version in an `X-Iterion-Client` header.
Before its first request, and again after a 404 or a 426 answer, the client
reads the instance's version from `GET /api/server/info`; when both sides
name a release and their majors differ, the request is refused before it is
sent, with both versions in the error. `ITERION_REMOTE_ALLOW_MAJOR_MISMATCH=1`
sends it anyway. A `dev` client, an instance that tells no version or a
`0.x` placeholder version (an image built without `VERSION`) and a failed
read pass. A 426 answer whose `error_code` is `client_too_old` is the
server refusing this client's release: upgrade the CLI. The operator MCP's
`remote_*` tools share the client, and the gate with it.

### CI / scripting (environment only)

```sh
export ITERION_REMOTE_URL=https://iterion.example.com
export ITERION_REMOTE_TOKEN=iap_…       # fallback: ITERION_TOKEN
iterion remote runs list --json | jq '.runs[].id'
```

When `ITERION_REMOTE_URL` is set the stored config file is ignored
entirely (a stored token is never sent to a different host).
`ITERION_REMOTE_TEAM` / `ITERION_REMOTE_ORG` set the tenant scope.

## Tenant scope (teams / orgs)

Team-scoped commands (secrets, api-keys, webhooks, forge, audit team,
bindings, and the run reads — `runs list`, `runs stats`, `runs repos`,
`resume --usage-blocked`) resolve their team in this order:

1. `--team <id|slug>` flag (a slug resolves against the org tree, an
   unknown one is refused naming it)
2. `ITERION_REMOTE_TEAM`
3. the default persisted by a `--team` login (or by `teams switch`)
4. the account's active team (from `/api/auth/me`)

A PAT's *identity* team is pinned at mint time, and a PAT may not mint
another credential (the instance answers `403`). So `teams switch` re-opens
the browser approval (the studio's `/cli-auth` page) with the team pinned:
the approving live session mints the team-pinned token — never the stored
PAT — and the CLI stores it and revokes the previous CLI token (matched by
fingerprint — tokens you minted for other purposes are never touched).
Headless, pin the team at login instead:
`iterion remote login <url> --email <you> --team <id>`. From a session
credential the switch still mints directly, stores, and revokes the same
way. `iterion remote tokens create` is refused the same way
from a stored token: create the token in the studio (Account → Access
tokens) or from a fresh login.

The same rule reaches every command whose route mints a **team token** — a
token that outlives the credential it is minted from. Three of them mint one
on every call, so the CLI states the refusal itself, before anything is sent
— not even the `/api/auth/me` the team and org scope resolution would read:
`webhooks create` and `webhooks rotate`. `teams|orgs invitations create` send: from
a personal access token the instance emails the invitation and answers
`"delivery": "email"` with no token (ADR-174) — an instance with no mailer refuses
it, and the studio's Invite shows the link to hand over instead.
The advice names the **studio**, not a login: a login stores another personal
access token, which mints no more than this one. Reads and the gestures that
mint nothing stay available — `webhooks list`, the invitation list and
`DELETE`, `repo-bots preview|delete`, `orgs approvals reject`. Org-scoped
commands (`--org` / `ITERION_REMOTE_ORG` / `orgs switch`) need no re-minting
(org scope is path-based).

The repo-bot provisioning is the one the CLI does **not** pre-judge, and must
not: whether it mints depends on state only the instance holds. A repo's
FIRST enable reserves its hook identity and mints the `iwh_` token, so it is
refused (403) from a stored token. A **reconcile** of a repo already
provisioned, a settings-only `repo-bots update`, and an `orgs approvals
approve` standing for such an update reuse the integration's sealed secret,
mint nothing, and go through — which is why `forge repo-bots create|update`,
`orgs approvals approve` and the same calls through `remote api` all send,
and the instance decides. The question is asked where the mint is decided, so
a refusal that does come back carries the same studio advice.

## The launch → follow → inspect recipe

```sh
# Launch a local .bot file (its source is uploaded inline) and tail it.
# What travels is the bot written out as ONE file: a bot in several files
# (`import "lib/x.bot"`) is flattened, and every prompt `{{include "x.md"}}`
# is resolved beside the file that carries it, before the upload — a server
# pod has none of the files beside the source. A bot in one file with no
# include uploads byte-identical. The run's identity is that text: a resume
# (`runs resume --file`) re-flattens the same unit into the same text, an
# edited fragment or include into another, which the server refuses without
# --force.
iterion remote runs launch ./review.bot --var repo=org/app --follow

# Or launch a catalog bot by id:
iterion remote runs launch --bot whats-next --follow

# Separately:
id=$(iterion remote runs launch ./wf.bot --json | jq -r .run_id)
iterion remote runs follow "$id"          # exit 1 if the run fails
iterion remote runs log "$id"
iterion remote runs artifacts "$id"
iterion remote runs files "$id" src/main.go --diff
iterion remote runs merge "$id" --strategy squash
```

`runs follow` polls `GET /api/runs/{id}/events` by `seq` cursor
(default every 2s, `--interval` to tune) — no WebSocket dependency, so
it works through any proxy.

What a server relays — a run's error, a title, a body without a table —
is shown as text: a control character, an escape sequence or a bidi
override is printed escaped (`\x1b`, `\u202e`), never sent to the
terminal raw. `--json` passes the server's body as it is, for a machine;
`runs log` and `runs workflow` print the bytes the run holds, as they are
(a log keeps its colors). A long run error is clipped on its failure's
text: the remedy it ends on (`— hint: …`) is kept whole.

Attachments: `--attach name=./file` uploads via `POST /api/runs/uploads`
and wires the returned id into the launch. `runs upload <path>` does
the staging step alone and prints the upload id.

## Command tree

| Group | Commands |
|---|---|
| `runs` | `list · launch · get · events · follow · log · workflow · artifacts · files · commits · cancel · pause · resume · fork · send · merge · conflicts · rename · delete · preview-cost · upload · stats · repos` |
| `bots` | `list · get · put · overlay · install · upload · push · setup` — `push <dir\|file.botz> [--team] [--slug] [--replace] [--allow-fold]` writes a team bot through the same compile as the studio editor (slug: the manifest name, else the directory or file name; an existing bot is replaced only with `--replace`); `setup [name] [--team]` prints what connecting the bot still needs, step by step, or every bot's setup chip without a name ([Bot setup](cloud-rest-api.md#bot-setup)) |
| `marketplace` | `list · get · download · submit · install · uninstall · moderation` |
| `issues` | `list · get · create · update · delete · transition · comment · push · pulls` |
| `labels` / `board` | `list · rename · merge · delete` / `get · set · bind · show · unbind` |
| `dispatcher` | `status · state · start · stop · pause · resume · refresh · reload · config · issue · cancel` |
| `triggers` | `list · get · create · update · delete · emit` |
| `schedules` | `list · create · update · delete` (team-scoped, cloud recurring bots; `update <id> --data` is the PATCH — a field left out is kept; `key_overrides` pins a BYOK key per provider, see [scheduling.md](scheduling.md#notes--limits)) |
| `teams` | `list · create · switch · members · invitations · update · status · delete · add-member` |
| `orgs` | `list · switch · members · invitations · usage · teams · add-member · approvals · credential-audience · oauth · settings` |
| `… members` (both) | `members` alone lists; `add <user-id> <role>` places an account that ALREADY exists (idempotent), `set-role` updates an existing membership, `remove` revokes. A team grant needs the user in the team's org first, so the order for someone new is `orgs members add` then `teams members add`. **`orgs members add` is super-admin only** — an org admin adds by `orgs invitations create <email> [--role <team-role>] [--org-role member|admin|owner] [--team <id>]` (emailed from the CLI's stored token; the org role is capped at their own) and keeps `set-role`/`remove`; `teams members add` stays theirs, its candidates being already in the org. |
| `me` | `password · sessions-revoke-all · sso-links` — `password` prompts for the current and the new password, signs in with the current one and changes it under that session, as the studio does (the stored token cannot change its own account's credentials); every other session is signed out, personal access tokens — the stored one included — keep working |
| `tokens` | `list [--all] · create · revoke · regenerate · disable · enable · purge` — `list` shows live and disabled tokens, `--all` adds the revoked and expired ones; `revoke` and `regenerate` (a new token with the same name, team pin and expiry instant, plaintext shown once, then the old one revoked) name the pending invitations the token had emailed, which end with it (ADR-174); `disable` suspends a token and refuses its invitations until `enable`; `purge` removes a revoked token's row (audit kept). `regenerate` and `enable` put a credential in your hands, which takes a signed-in session: the CLI only ever stores a personal access token (a `remote login` stores one too), so from it they refuse before sending anything — do them in the studio (Account → Access tokens) |
| `secrets` / `api-keys` | `list · set/create · rotate/update · delete` (`--scope team\|me`) |
| `bindings` | per-bot secret bindings (`list · create · delete`) |
| `price-feeds` | `list · set · delete · sync [feed] · declare <name>` (`--platform \| --org \| --team`) · `effective [--team] [--model …]` — the gateway price feed (ADR-163, ADR-166): a gateway model's prices, window, output cap and accepted reasoning efforts in the database. The platform, org and team levels fold with the more specific level answering per id: a price entry answers whole from one feed (window and output cap included, never merged), accepted efforts fold apart, and the runner's `OPENAI_COMPATIBLE_*` env tables are fallbacks. `sync` reports what changed per id. Sources: `modelsdev · scaleway · litellm · exec · declared`. `exec` is super-admin only and runs only where the deployment exports `ITERION_PRICE_FEED_EXEC=1`. `declared` is the table itself, never fetched and never stale: `declare --file F` or `--models-file M [--efforts-file E]` (a pool's env tables as written) prints the per-id diff, then writes the scope's list back under the stamp it read, or writes nothing with `--dry-run`. `--platform` is super-admin. `effective` is the table a team's run seals, each answer with its feed and level. `interval`/`timeout` are in seconds. See [backends.md](backends.md#the-gateway-price-feed-auto-synced-operator-pricing-adr-163). |
| `run-policy` | `get · set --human-pause-warm DURATION · clear`, each on one level: `--platform` (super-admin), `--org ID` (org admin), `--team ID` or `--team ID --bot NAME` (team admin). `set` keeps the level's other fields and writes under the `updated_at` it read (a concurrent write is re-read and re-applied once); `clear` makes the level inherit again; `get` also prints what the level resolves to and where each field comes from. How long a run paused at a human gate stays warm: see [resume § a pause stays warm](resume.md#a-pause-at-a-human-gate-stays-warm-cloud-adr-183). |
| `webhooks` | `list · get · create · update · delete · rotate · deliveries` (`create` and `rotate` mint a team token on every call: studio only from a stored token) |
| `forge` | `connections · refresh · repo-bots · oauth-apps · integrations` |
| `audit` / `usage` / `limits` | `audit team\|org\|admin` · org usage · cost limits |
| `memory` | `docs · doc get\|put\|delete · export · import` (`--name` space) — `usage` carries no space flags, so the server refuses it |
| `admin users` | `users` alone lists (`--q` matches an email PREFIX or an exact id); `get <user-id>` returns one account's file — status, last sign-in, whether a password sign-in is possible at all, its SSO links, and the orgs/teams it was actually granted; `update <user-id> --data`; `reset-password <user-id>` mints a one-shot temporary password and revokes every session — refused (`403`) for your own account when the CLI presents a personal access token, which is what a login stores: change your own password with `me password`, or from the studio (Account → Profile → Change password); `erase <user-id> --yes` erases an account by anonymization (GDPR art. 17) — irreversible, so refused without `--yes`; refused on your own account and for the last owner of a shared organization, safe to repeat; see [cloud-admin-guide.md §1.11](cloud-admin-guide.md#111-erase-an-account-right-to-erasure-gdpr-art-17). See [administering accounts](ticket-context.md#an-account-signs-in-and-sees-nothing). |
| `admin` | `orgs · users · teams · runner-pools · dlq · llm · caps · bots · roles · sandbox · maintenance` (super-admin; `llm api-keys`/`llm oauth` = the platform fallback credentials — rotate without a redeploy, see [cloud-llm-credentials.md](cloud-llm-credentials.md); `caps` = the runtime usage-cap percentages — retune without a restart, see [usage-caps.md](usage-caps.md#changing-the-caps-at-runtime-no-restart); `bots` = platform bot overrides — push any bot without an image rollout, `roles`/`sandbox` = runtime webhook role bindings + `sandbox: auto` image, see [platform-bots.md](platform-bots.md)) |
| `admin runner-pools` / `admin teams` | `runner-pools list` and `set --data` replace the registry; `teams runner-pool TEAM --pool NAME\|--clear [--force]` and `teams llm-fallback TEAM --policy none\|platform\|--clear` use the audited mapping/policy routes. See [pool cutover and host projection](sovereign-pools.md#operations). |
| `admin maintenance` | `status` prints the launch fence (armed or disarmed, since, reason, by); `fence --reason TEXT` arms it and `lift --reason TEXT` lifts it — the reason is required and a blank one is refused before any request; `--json` prints the server's record. While armed every new launch is refused 503 `maintenance_fence` (a super-admin and the resume of an existing run pass), and every signed-in studio user sees a banner with the reason, read from `GET /api/me/maintenance` (`fence_launches`, and while armed `since` and `reason` — never the author). See [admission maintenance](cloud-deployment.md#local-contracts-and-admission-maintenance). |
| `admin dlq` | no action lists (the default) · `show · replay · delete <seq>`, each with optional `--pool NAME`; sequence arguments are positive integers. Omit the flag for the shared DLQ. |
| `sso` | `providers · domains` (org-scoped) |
| `plugins` | `list · enable · disable · install · uninstall · config` |
| `pool` | `status · history · share · pause · resume · withdraw · donors · policy` — lend your own LLM subscription or personal metered key to the shared [credential pool](credential-pool.md), bounded by ceilings you set on `share` (`--max-usd-day/-week`, `--max-runs-day`, `--max-concurrent`, `--from-hour/--to-hour`, `--bots`). `donors` is the operator view of the pool's policy and its lenders; `policy` is the operator write side (`--enabled`, `--name`, audience flags — the audience is replaced whole). |
| `server` | `info · health` |

Structured mutation payloads follow the `--data '<json>'` /
`--data @file.json` / `--data @-` (stdin) convention shared with
`remote api`.

### Bind the team to a GitHub project board

Makes a Projects v2 board and the native board the same tickets: the board's
`Status` column becomes two-way with the native columns, and its
`Area`/`Mode`/`Priority` land as `area:`/`mode:`/`prio:` card labels.

```sh
iterion remote forge connections                 # find the connection id
iterion remote board bind --project SocialGouv/203 --connection conn_123
iterion remote board show                        # the EFFECTIVE map + coverage
```

Field and option ids are discovered by name at bind time, never hardcoded. A
board with different columns binds with `--status-map
"Todo=ready,Doing=in_progress,Shipped=done"`; the map must be injective (two
columns on one state is refused, naming the collision). `--sync-every 2m`
(default; `0`/`off` disables, floor 1m) sets the reconciliation interval, which
the server runs elected per tenant. Full runbook, incl. the permissions the
credential needs and what the sync deliberately refuses to do:
[github-board-sync.md](github-board-sync.md).

### Give a bot account the iterion-bot avatar

A GitLab group/project access token's bot user gets the mascot avatar at
connect time. For a connection created before that, or a dedicated account the
forge does not flag as a bot (Forgejo, a hand-made GitLab user), apply it once:

```sh
iterion remote forge connections avatar <connection-id>            # a flagged bot account
iterion remote forge connections avatar <connection-id> --force    # a dedicated, unflagged account
```

Refused on an OAuth connection (a person's account) and on GitHub, which has no
avatar or App-logo API — the error names where to upload it by hand. Full
policy + the manual GitHub App upload: [brand.md](brand.md).

### Refresh GitHub App grants

After changing a GitHub App installation's permissions on GitHub, refresh the
connection immediately instead of waiting for a periodic worker or restarting
the server:

```sh
iterion remote forge refresh <connection-id>
```

This command applies only to GitHub-App connections. It re-probes the live
installation, replaces the connection's stored grant map, and forces a fresh
installation-token mint. The table deliberately shows **GRANTED** (what the
installation allows) beside **TOKEN** (what the newly minted token actually
carries); `--json` returns both maps plus missing-permission lists. The active
team is resolved by the normal remote-team precedence.

## Secrets hygiene

Secret **values** are never taken as command arguments (argv leaks via
process lists). `secrets set`, `secrets rotate` and `api-keys create`
read the value from `--from-env VAR`, `--from-file path`, or stdin:

```sh
printf '%s' "$GITLAB_TOKEN" | iterion remote secrets set gitlab-token
iterion remote api-keys create --provider anthropic --name prod --from-env ANTHROPIC_API_KEY
# a tenant-owned OpenAI-compatible gateway, restricted to one repository (the
# credential walk seals it, with its URL, for that repository's launches — ADR-131 §5)
iterion remote api-keys create --provider openai_compatible --name pliage --base-url https://gateway.example.test --repos owner/repo --from-env PLIAGE_KEY
# moving a gateway key is a rotation: the secret rides the same write, never a JSON blob
iterion remote api-keys rotate <key-id> --base-url https://gateway-2.example.test --from-env PLIAGE_KEY
```

## Errors

Any non-2xx response surfaces as `HTTP <code> <METHOD> <path>: <what the
server said>` and a non-zero exit. A JSON error body is read field by field:
its message (with `message` / `detail` when the server puts them apart), then
in parentheses its `error_code`, `also needs --force`, `retryable` and
`reset_at` when present, then its `hint` — the remedy a refusal names, such as
the `--accept-scratch-loss` a resume that would lose its scratch needs. Any
other body prints its first line. Admin commands do no client-side role
check — a 403 from the server is the answer.

## Everything else

The typed tree covers the operator surface; for the long tail
(examples, filesystem browse, CDP proxies, anything new):

```sh
iterion remote routes                 # live method+path inventory
iterion remote api GET /api/…        # authenticated raw call
```
