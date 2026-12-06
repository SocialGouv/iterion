# Bot wiring — installations, scopes and resource audit

Studio **Integrations → Bot wiring** (`tab=wiring`) reads the existing
forge integrations, schedules, inbound webhooks and trigger subscriptions.
The repository and bot groupings link to the same `/repos/:key` page, with
`installation` and optional `bot` query parameters. Bot Home links to the
bot-filtered inventory. No second wiring store or execution resolver is added.

## Bot workspace and related runs

`/bots/:name/workspace?team=…&target=…&tab=…` keeps an explicit team,
bot and target through Activity, Runs and Configuration. Target is `all`,
`none`, or an exact installation ID; no repository is forced on Vigie.
Repository and Bot Home entry links converge here. Existing settings editors
and the run console are satellites with a typed return context. A team change
refuses mounting the satellite rather than reopening an editor for a different
team. Global navigation remains unscoped; its repository selector is hidden
inside this explicit context so two selectors cannot contradict each other.
Run links carry the listed birth in
both navigation state and the URL, including new-tab visits.

The team-viewer `/api/teams/{id}/bots/{bot_id}/workspace` projection filters
recorded bot identities and source associations **before** its result limit,
through the same runview predicate on filesystem and indexed stores. It joins
typed webhook deliveries to the installation's current webhook epoch, and
typed schedules by the installation snapshot sealed at launch (`source.repo_binding_kind`
+ `source.repo_binding_id`). `none` means **no repository installation attached**;
a technical clone may still hold state or configuration. A storage repository
that is installed can itself acquire a binding through schedule creation's
existing resolver; this is not a new business-target/storage purpose model.

Cloud schedules and trigger schedule plans stamp none/integration/webhook;
missing fields mean unknown legacy provenance. Replayed frozen plans keep their
original snapshot, including legacy unknown. Host-cron remains unknown in this
cloud-focused change. Scalars survive value-copy handoffs and JSON/BSON storage.
Editing/deleting a schedule never moves historical runs. Names, clone URLs and
today's schedule binding cannot reconstruct missing provenance. Legacy schedules,
manual and dispatcher runs remain available in All contexts when their bot
identity is recorded; scoped views link there visibly. No new permission or
binding resolver is introduced; config editors retain their restricted shell
and cannot use this team-viewer endpoint.

Webhook membership is loaded once per request as retained delivery IDs for
the exact team/webhook, with no recent-window limit. Mongo projects only IDs;
the run predicate performs no per-run delivery reads. A failed membership
read refuses the response before scanning runs. The run scan itself remains
a shared Go predicate, not a new persistent installation index.

## Configuration and funding observation

The workspace Configuration view loads `/workspace/configuration` only when
opened. It shares the history view's exact team/bot/installation validation.
Its webhook must be the exact ID retained by that installation, belong to that
team, allow the bot and name the same single literal repository. A stored
reverse installation marker must agree; legacy webhooks without that marker
remain readable, matching inbound admission. Reads never migrate or
re-provision them. Frozen projections are unavailable. No repository-name
fallback or personal funding substitution.

The webhook view compares inherited `LaunchVars` and `OperatorLaunchVars`
through `applyWebhookVarLayers`; an explicit empty override remains distinct
from absence. These are **static configured values**, before delivery inputs
and workflow-default evaluation. Source-derived inherited values additionally
require `canEditBots`; a viewer can inspect existing installation overrides
without gaining access to private bot source. Fork launches withhold both layers.
The current webhook projection is authoritative for this observation; a mismatch
with saved installation overrides is reported, not silently reconciled.

Routing and pool provenance use the launch's existing resolvers. The comparison
without webhook overrides removes that whole layer, not just one field. Funding
reuses the existing preview path with the same authorized webhook, routing
and pool observation, so funding cannot silently re-read another policy or
projection. The inherited comparison is a separate read, not an atomic
cross-store snapshot. Selected credential slots are conditional on materialization/admission;
actual model routing decides which slot is spent. No secret is opened, provider
probed, lease acquired or run launched. Failures are unavailable, never "no keys".

Issue overrides remain explicitly stored declarations: spine subscriptions use
a different composition from webhook defaults. Their effective funding is not
implemented here, nor is a schedule adapter for No repository. Both keep useful
navigation without pretending that a personal/webhook preview answers for them.
The source travels through tabs and satellite return links; an unsupported source
is refused rather than silently converted. Team model-provider inventory stays
team-wide, wrapped in the same team boundary and return context. Audit retains
its existing lazy resource-scoped reader. Existing editors own writes, approvals,
concurrent-edit handling and override removal; this view adds no writer.

## Repository-first navigation and search

Ordinary Integrations visits start at Bot wiring. The repository selector in
Bot wiring and Repositories uses the same per-user/team context as the sidebar;
"All repositories" restores the overview. Filtering uses connection + full
repository name, never a basename or provider alone. Linked schedules and
webhooks use installation/webhook IDs; subscriptions with only a repo name
remain in the explicit team overview. Account settings remain team-wide and
collapsed, with per-connection counts instead of a second prominent repo list.
OAuth/App returns and the manual setup anchor keep their accounts destination.
An initial repository-inventory failure hides scoped lists, not team accounts
or connection setup. A failed background refresh keeps the last known scope
with an explicit warning and preserves mounted forms and their drafts.
The interface labels and messages are English.

Bots and Marketplace share `catalogSearch`: exact title/name, prefix, substring,
then description/tags. Search results are flat so category or team/catalog
buckets cannot override relevance. Marketplace fetches the complete permitted
matching list before ranking; explicit Popular, Recent and Name sorts remain
available. Without a search, existing browse groupings remain.

## Identity and scope

Team, connection, repository and installation identify the context. A stale
installation link must not silently open its replacement. RepoDetail refuses
an explicit installation ID that no longer matches; its selector never falls
back to another ID. A bot filter changes the reading, not the scope of shared
settings. Forms remount at installation/team boundaries; per-bot forms also
remount on bot changes. The inventory normalizes null or omitted bot/event
lists to empty lists: connector-ingress webhooks legitimately have no direct
bot list. This does not invent a binding; default-bot and wildcard webhook
rules still participate in the bot filter.

- `launch_vars` and `routing` belong to the integration and affect its bots.
  Variable writes keep the existing drop-pin refusal and explicit replacement
  gesture; they do not resend the bot list. Routing preserves pending org
  approval and warning responses.
- `bot_triggers[bot]` belongs to the **issue lane** of one bot on one
  installation, not its PR-review lane. Its variables override shared ones
  in the legacy lane; spine also reads the active subscription and invocation.
  PATCH sends only that bot entry; other bot entries are kept
  by the server. `labels: null` follows the manifest, `[]` accepts any label.
- The secret satellite reads setup metadata, restricted to the exact
  installation/webhook IDs plus team/bot defaults. It omits personal and
  subscription sources, which belong to other launch contexts. No values,
  suffixes or fingerprints are displayed.
- Schedules, webhooks and subscriptions remain individually addressable,
  including ones without a repository. Their management links filter by the
  resource ID; a same-name repository is not an installation identity.

The surcharge counter counts declared variable keys, top-level routing keys
and per-bot trigger entries. It does **not** count effective differences or
claim to resolve model funding. Pool, label and concurrency declarations are
listed separately. Technical JSON editors reuse existing validated commands;
this lot does not add a generic editor for every backend policy.

## Audit

`GET /api/teams/{id}/audit?target=forge_integration&target_id=…` intersects
target kind and ID with the existing team/admin gate **before pagination**,
in both memory and Mongo. Mongo uses a tenant/resource/recent compound index
so a short or empty resource history does not scan the tenant’s whole log.
The same optional filters work on existing org and
platform routes without weakening their gates. The resource satellite loads
on expansion, paginates, and renders only action, actor and timestamp. It
rejects an unscoped page from an older server instead of displaying it.

The journal is best-effort, with existing retention and writers. It shows
recorded operations, not a transactional ledger, a complete before/after
history, or a run's sealed configuration. A missing store/failing inventory
is unavailable, never evidence of no activity. Subscription routes currently
emit no control-plane audit rows, so the
inventory explicitly marks their audit unavailable instead of offering an
empty history.

## Proof

The reference scenario uses Revi on two fictitious repositories: both axes
lead to exact installation links; A's draft cannot become B's write; shared
and issue-lane scopes remain explicit; read-only users get no save action;
save failures survive collapsing the satellite. Audit tests interleave
tenants, kinds and IDs before paging. No production bot launch is needed.
