import { rankCatalog, titleRelevance } from "@/lib/catalogSearch";
import { ClampText } from "@/components/ui/ClampText";
import { useEffect, useMemo, useRef, useState } from "react";
import { attachReferenceById } from "@/lib/chatDock/attachToAssistant";
import { referenceDragProps } from "@/lib/chatDock/dragReference";
import { useQuery } from "@tanstack/react-query";
import { useLocation, useSearch } from "wouter";

import type { BotEntryWithSchema, ImportScriptResult } from "@/api/bots";
import {
  type BotSetupSummary,
  type SetupChip,
  botSetupSummaryKey,
  getBotSetupSummary,
  setupChipFor,
} from "@/api/botSetup";
import { forkBotSource } from "@/api/botSources";
import { useMaybeAuth } from "@/auth/AuthContext";
import { importBotScript } from "@/api/bots";
import {
  listTriggers,
  FeatureUnavailableError,
  type TriggerSubscription,
} from "@/api/triggers";
import {
  importBotFromRepo,
  importBotzFile,
  importSuccessMessage,
} from "@/components/Catalog/importActions";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { HiddenFileInput } from "@/components/shared/HiddenFileInput";
import {
  Badge,
  Button,
  Dialog,
  DropdownMenu,
  DropdownMenuItem,
  EmptyState,
  InlineBanner,
  Input,
  Select,
  Spinner,
} from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import { botVisual } from "@/lib/personas";
import {
  BOT_CATEGORIES,
  groupBotsByCategory,
  presetDisplayName,
  type BotCategory,
} from "@/lib/botTaxonomy";
import { useBotsStore } from "@/store/bots";
import { DiscoveryErrorBanners } from "./DiscoveryErrorBanners";
import { useServerInfoStore } from "@/store/serverInfo";
import { useUIStore } from "@/store/ui";
import UploadBotDialog from "./UploadBotDialog";

/**
 * BotsView — the /bots gallery: every discovered bot as a card
 * (identity, enabled state, invocation kinds, presets + trigger counts),
 * with client-side search, import (.botz / git repo), and the entry to
 * the builder (/bots/new). Card click → the bot's home page.
 */
// The curated scenario shortcuts — the taxonomy's human front door. They
// apply a category/tag VIEW rather than jumping to a named bot, so they
// resolve in any workspace, not just ours.
const WANT_TO: { label: string; emoji: string; category?: string; tag?: string }[] = [
  { label: "Ship a feature", emoji: "🚢", category: "build" },
  { label: "Audit my repo", emoji: "🛡️", tag: "security" },
  { label: "Modernize", emoji: "⬆️", tag: "upgrade" },
  { label: "Ask the crew", emoji: "🧭", category: "steer" },
];

export default function BotsView() {
  const [, setLocation] = useLocation();
  const bots = useBotsStore((s) => s.bots);
  const loading = useBotsStore((s) => s.loading);
  const botsError = useBotsStore((s) => s.error);
  const discoveryErrors = useBotsStore((s) => s.discoveryErrors);
  const fetchBots = useBotsStore((s) => s.fetch);
  const refetch = useBotsStore((s) => s.refetch);
  const addToast = useUIStore((s) => s.addToast);
  // Cloud servers refuse bot upload/install/create (403) — the catalog
  // there is git-managed. Swap the local import/builder affordances for
  // the one entry point that works: the marketplace.
  const cloud = useServerInfoStore((s) => s.info?.mode === "cloud");
  const marketplaceEnabled = useServerInfoStore(
    (s) => s.info?.marketplace_enabled === true,
  );
  const triggersEnabled = useServerInfoStore((s) => s.info?.triggers_enabled === true);
  const botEditingEnabled = useServerInfoStore((s) => s.info?.bot_editing_enabled === true);
  const auth = useMaybeAuth();
  const teamID = auth?.activeTeamID ?? "";
  // Cloud with a team: the list splits the team's own bots from the catalog,
  // and each card carries its setup chip from the team's summary.
  const hub = cloud && !!teamID;
  const summaryQuery = useQuery<BotSetupSummary>({
    queryKey: [...botSetupSummaryKey(teamID), auth?.user?.id ?? "anonymous"],
    queryFn: () => getBotSetupSummary(teamID),
    enabled: hub,
  });
  // A summary that failed or has not arrived gives no chip at all — never a
  // wrong one; the bot page carries the authoritative view.
  const summary = summaryQuery.isSuccess ? summaryQuery.data : null;
  const [uploadOpen, setUploadOpen] = useState(false);
  const [duplicateOpen, setDuplicateOpen] = useState(false);

  const [query, setQuery] = useState("");

  // The taxonomy filters live in the URL (?category=verify&tag=security,deps
  // — tags comma-listed), so a "view by tag" is a shareable link, not a
  // local toggle. wouter's useSearch reports the raw query string.
  const search = useSearch();
  const { activeCategory, activeTags } = useMemo(() => {
    const p = new URLSearchParams(search);
    return {
      // Case is owned HERE, once: a shared "?category=Verify" matches the
      // same bots as "verify" — on every consumer below.
      activeCategory: p.get("category")?.trim().toLowerCase() || null,
      activeTags: (p.get("tag") ?? "")
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean),
    };
  }, [search]);
  const applyFilters = (category: string | null, tags: string[]) => {
    const p = new URLSearchParams();
    if (category) p.set("category", category);
    if (tags.length > 0) p.set("tag", tags.join(","));
    const qs = p.toString();
    setLocation(qs ? `/bots?${qs}` : "/bots");
  };
  const toggleTag = (t: string) =>
    applyFilters(
      activeCategory,
      activeTags.includes(t)
        ? activeTags.filter((x) => x !== t)
        : [...activeTags, t],
    );

  // Tag counts over the WHOLE fleet (not the filtered rows): a chip's
  // number answers "how many bots carry this", stable while filtering.
  const tagCounts = useMemo(() => {
    const counts = new Map<string, number>();
    for (const b of bots ?? []) {
      for (const t of b.tags ?? []) counts.set(t, (counts.get(t) ?? 0) + 1);
    }
    return [...counts.entries()].sort(
      (a, b) => b[1] - a[1] || a[0].localeCompare(b[0]),
    );
  }, [bots]);

  const [uploadingBotz, setUploadingBotz] = useState(false);
  const botzFileRef = useRef<HTMLInputElement | null>(null);
  const [repoDialogOpen, setRepoDialogOpen] = useState(false);
  const scriptFileRef = useRef<HTMLInputElement | null>(null);
  // Picked workflow script awaiting preview/save (null = dialog closed).
  const [scriptImport, setScriptImport] = useState<{
    filename: string;
    source: string;
  } | null>(null);

  useEffect(() => {
    if (bots === null) void fetchBots();
    else void refetch();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Trigger counts per bot_id. null = not loaded (or the trigger store
  // isn't wired on this server — the badge is simply hidden). Gated on the
  // server advertising a trigger store, skipping the round-trip (and its
  // console 404) otherwise.
  const triggersQuery = useQuery<TriggerSubscription[]>({
    queryKey: ["triggers"],
    queryFn: () => listTriggers(),
    enabled: triggersEnabled,
  });
  const triggerCounts = useMemo(() => {
    if (!triggersQuery.data) return null;
    const counts: Record<string, number> = {};
    for (const s of triggersQuery.data) counts[s.bot_id] = (counts[s.bot_id] ?? 0) + 1;
    return counts;
  }, [triggersQuery.data]);
  // No trigger store on this server (FeatureUnavailableError) — not an
  // error, just no badge.
  const triggersError =
    triggersQuery.error && !(triggersQuery.error instanceof FeatureUnavailableError)
      ? errorMessage(triggersQuery.error)
      : null;

  const onUploadBotz = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = ""; // allow re-selecting the same file
    if (!file) return;
    setUploadingBotz(true);
    try {
      const res = await importBotzFile(file);
      addToast(importSuccessMessage(res), "success");
      await refetch();
    } catch (err) {
      addToast(err instanceof Error ? err.message : "Import failed", "error");
    } finally {
      setUploadingBotz(false);
    }
  };

  useHeaderSlot({
    left: <span className="text-xs font-medium text-fg-default">Bots</span>,
    right: (
      <div className="flex items-center gap-2">
        {cloud ? (
          <>
            {marketplaceEnabled && (
              <Button
                variant={hub && botEditingEnabled ? "secondary" : "primary"}
                size="sm"
                onClick={() => setLocation("/marketplace")}
              >
                Browse marketplace
              </Button>
            )}
            {hub && botEditingEnabled && (
              <DropdownMenu
                trigger={
                  <Button variant="primary" size="sm">
                    Add a bot ▾
                  </Button>
                }
                align="end"
              >
                <DropdownMenuItem onSelect={() => setUploadOpen(true)}>
                  Upload .botz or folder…
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={() => setLocation("/bots/new")}>
                  Create in editor
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={() => setDuplicateOpen(true)}>
                  Duplicate from catalog…
                </DropdownMenuItem>
              </DropdownMenu>
            )}
          </>
        ) : (
          <>
            <DropdownMenu
              trigger={
                <Button variant="secondary" size="sm" disabled={uploadingBotz} loading={uploadingBotz}>
                  {uploadingBotz ? "Importing…" : "Import"}
                </Button>
              }
              align="end"
            >
              <DropdownMenuItem onSelect={() => botzFileRef.current?.click()}>
                From a .botz file…
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => setRepoDialogOpen(true)}>
                From a git repository…
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => scriptFileRef.current?.click()}>
                From a workflow script (.js)…
              </DropdownMenuItem>
            </DropdownMenu>
            <Button variant="primary" size="sm" onClick={() => setLocation("/bots/new")}>
              New bot
            </Button>
          </>
        )}
      </div>
    ),
  });

  const rows = useMemo(() => {
    const all = bots ?? [];
    const q = query.trim().toLowerCase();
    return rankCatalog(all.filter((b) => {
      if (
        q &&
        titleRelevance(b, q) === 0
      ) {
        return false;
      }
      // Same membership as the CLI: "uncategorized" (or any unknown slug in
      // a shared link) selects exactly the Uncategorized GROUP — the bots
      // the trailing section displays. Case is owned here too: a shared
      // "?category=Verify" still matches.
      if (activeCategory) {
        const declared = (b.category ?? "").trim().toLowerCase();
        if (activeCategory === "uncategorized") {
          if (declared !== "" && BOT_CATEGORIES.some((c) => c.slug === declared)) {
            return false;
          }
        } else if (declared !== activeCategory) {
          return false;
        }
      }
      // Tags narrow (AND): a bot must carry every active tag.
      if (activeTags.some((t) => !(b.tags ?? []).includes(t))) return false;
      return true;
    }), q);
  }, [bots, query, activeCategory, activeTags]);

  const groups = useMemo(() => groupBotsByCategory(rows), [rows]);
  const filtering =
    query.trim() !== "" || activeCategory !== null || activeTags.length > 0;

  // <main> clips (each view owns its scroll): the gallery scrolls itself,
  // or a window shorter than the list hides every bot below the fold.
  return (
    <div className="flex h-full flex-col gap-3 overflow-y-auto p-4">
      {/* Both pickers are driven by the import menu's items, never reached
          directly — HiddenFileInput keeps them out of the a11y tree. */}
      <HiddenFileInput
        inputRef={botzFileRef}
        accept=".botz"
        onChange={(e) => void onUploadBotz(e)}
      />
      <HiddenFileInput
        inputRef={scriptFileRef}
        accept=".js,.mjs"
        onChange={(e) => {
          const file = e.target.files?.[0];
          e.target.value = "";
          if (!file) return;
          void file.text().then((source) => {
            setScriptImport({ filename: file.name, source });
          });
        }}
      />

      <div className="flex items-center gap-2">
        <Input
          type="search"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder="Search bots…"
          aria-label="Search bots"
          size="md"
          className="max-w-xs"
        />
        {bots !== null && (
          <span className="text-caption text-fg-subtle">
            {rows.length}/{bots.length} bot{bots.length === 1 ? "" : "s"}
          </span>
        )}
      </div>

      {tagCounts.length > 0 && (
        <div
          className="flex flex-wrap items-center gap-1"
          role="group"
          aria-label="Filter by tag"
        >
          {tagCounts.map(([tag, count]) => {
            const on = activeTags.includes(tag);
            return (
              <button
                key={tag}
                type="button"
                aria-pressed={on}
                onClick={() => toggleTag(tag)}
                className={`rounded-full border px-2 py-0.5 text-micro leading-none transition-colors focus:outline-none focus-visible:ring-1 focus-visible:ring-accent ${
                  on
                    ? "border-accent/60 bg-accent-soft text-fg-default"
                    : "border-border-default bg-surface-2 text-fg-muted hover:border-border-strong hover:text-fg-default"
                }`}
              >
                {tag} <span className="text-fg-muted">{count}</span>
              </button>
            );
          })}
        </div>
      )}

      {/* "I want to…" — the scenario shortcuts (the taxonomy's human front
          door). Each applies a category/tag view rather than jumping to a
          named bot, so they work in any workspace, not just ours. Shown
          only on the unfiltered view — once filtering, they are noise. */}
      {!filtering && (
        <div
          className="flex flex-wrap items-center gap-2 text-caption text-fg-subtle"
          role="group"
          aria-label="I want to…"
        >
          <span>I want to…</span>
          {WANT_TO.map((s) => (
            <button
              key={s.label}
              type="button"
              onClick={() =>
                applyFilters(s.category ?? null, s.tag ? [s.tag] : [])
              }
              className="rounded-md border border-border-default bg-surface-2 px-2 py-1 text-xs text-fg-default transition-colors hover:border-border-strong hover:bg-surface-3 focus:outline-none focus-visible:ring-1 focus-visible:ring-accent"
            >
              {s.emoji} {s.label}
            </button>
          ))}
        </div>
      )}

      {botsError && (
        <InlineBanner tone="danger" title="Couldn't load bots">
          {botsError}
        </InlineBanner>
      )}
      <DiscoveryErrorBanners errors={discoveryErrors} />
      {triggersError && (
        <InlineBanner tone="warning" title="Couldn't load trigger counts">
          {triggersError}
        </InlineBanner>
      )}

      {loading && bots === null ? (
        <div className="flex items-center gap-2 p-6 text-sm text-fg-muted">
          <Spinner /> Loading bots…
        </div>
      ) : rows.length === 0 && !botsError ? (
        // The category/tag view owns its own zero state: a full fleet
        // behind a filter that matches nothing is a different state than
        // an empty workspace, and it must offer the way out. (Query-only
        // zero-match keeps the search branch below — Clear filters would
        // be a no-op there, since the query is not in the URL.)
        activeCategory !== null || activeTags.length > 0 ? (
          <EmptyState
            title="No bots match these filters"
            message="Clear a tag or the category filter to widen the view."
            action={
              <Button variant="secondary" size="sm" onClick={() => applyFilters(null, [])}>
                Clear filters
              </Button>
            }
          />
        ) : (
          <EmptyState
            title={query ? "No bots match your search" : "No bots discovered in this workspace"}
            message={
              query
                ? "Try a different name or description."
                : cloud
                  ? "This server's catalog is git-managed. Browse the marketplace to find bots to run."
                  : "Create one with the builder, or import a bundle from a .botz file or a git repository."
            }
            action={
              !query ? (
                cloud ? (
                  marketplaceEnabled ? (
                    <Button
                      variant="primary"
                      size="sm"
                      onClick={() => setLocation("/marketplace")}
                    >
                      Browse marketplace
                    </Button>
                  ) : undefined
                ) : (
                  <Button variant="primary" size="sm" onClick={() => setLocation("/bots/new")}>
                    New bot
                  </Button>
                )
              ) : undefined
            }
          />
        )
      ) : (
        query.trim() ? (
          <section aria-label="Search results" className="space-y-3">
            <h2 className="text-sm font-medium">Search results · title matches first</h2>
            <ul className="grid gap-3 [grid-template-columns:repeat(auto-fill,minmax(260px,1fr))]">
              {rows.map((b) => <BotCard key={b.name} bot={b} triggerCount={triggerCounts?.[b.name] ?? 0}
                chip={hub ? setupChipFor(summary, b.name, b.origin === "tenant") : null}
                onOpen={() => setLocation(`/bots/${encodeURIComponent(b.name)}`)} />)}
            </ul>
          </section>
        ) : hub ? (
          <>
            {(
              [
                ["Team bots", rows.filter((b) => b.origin === "tenant")],
                ["Catalog", rows.filter((b) => b.origin !== "tenant")],
              ] as const
            ).map(([title, list]) =>
              list.length === 0 ? null : (
                <section key={title} aria-label={title} className="flex flex-col gap-3">
                  <h2 className="text-caption font-semibold uppercase tracking-wider text-fg-muted">
                    {title}
                  </h2>
                  <CategoryGroups
                    groups={groupBotsByCategory(list)}
                    filtering={filtering}
                    activeCategory={activeCategory}
                    activeTags={activeTags}
                    applyFilters={applyFilters}
                    triggerCounts={triggerCounts}
                    chipFor={(b) => setupChipFor(summary, b.name, b.origin === "tenant")}
                    onOpen={(b) => setLocation(`/bots/${encodeURIComponent(b.name)}`)}
                    nested
                  />
                </section>
              ),
            )}
          </>
        ) : (
          <CategoryGroups
            groups={groups}
            filtering={filtering}
            activeCategory={activeCategory}
            activeTags={activeTags}
            applyFilters={applyFilters}
            triggerCounts={triggerCounts}
            chipFor={() => null}
            onOpen={(b) => setLocation(`/bots/${encodeURIComponent(b.name)}`)}
          />
        )
      )}

      {hub && (
        <UploadBotDialog open={uploadOpen} onOpenChange={setUploadOpen} teamID={teamID} />
      )}
      {hub && duplicateOpen && (
        <DuplicateFromCatalogDialog
          teamID={teamID}
          bots={(bots ?? []).filter((b) => b.origin !== "tenant")}
          onClose={() => setDuplicateOpen(false)}
          onDone={(slug) => {
            setDuplicateOpen(false);
            void refetch();
            setLocation(`/bots/${encodeURIComponent(slug)}`);
          }}
        />
      )}
      <RepoImportDialog
        open={repoDialogOpen}
        onOpenChange={setRepoDialogOpen}
        onImported={() => void refetch()}
      />
      {scriptImport && (
        <ScriptImportDialog
          filename={scriptImport.filename}
          source={scriptImport.source}
          onClose={() => setScriptImport(null)}
          onImported={() => void refetch()}
        />
      )}
    </div>
  );
}

function CategoryGroups({
  groups,
  filtering,
  activeCategory,
  activeTags,
  applyFilters,
  triggerCounts,
  chipFor,
  onOpen,
  nested = false,
}: {
  groups: { category: BotCategory; bots: BotEntryWithSchema[] }[];
  filtering: boolean;
  activeCategory: string | null;
  activeTags: string[];
  applyFilters: (category: string | null, tags: string[]) => void;
  triggerCounts: Record<string, number> | null;
  chipFor: (b: BotEntryWithSchema) => SetupChip | null;
  onOpen: (b: BotEntryWithSchema) => void;
  /** Inside a Team bots / Catalog section: the category is a sub-heading. */
  nested?: boolean;
}) {
  const Heading = nested ? "h3" : "h2";
  return (
    <>
      {groups
        .filter((g) => !filtering || g.bots.length > 0)
        .filter((g) => !nested || g.bots.length > 0)
        .map((g) => (
          <section key={g.category.slug || "uncategorized"} className="flex flex-col gap-2">
            <Heading className="self-start text-sm font-medium text-fg-default">
              <button
                type="button"
                aria-pressed={activeCategory === (g.category.slug || "uncategorized")}
                title={
                  activeCategory === (g.category.slug || "uncategorized")
                    ? "Clear the category filter"
                    : "Show only this category"
                }
                onClick={() => {
                  // The Uncategorized section toggles the pseudo-slug, not
                  // "" — clearing the filter would make the control a lie.
                  const slug = g.category.slug || "uncategorized";
                  applyFilters(activeCategory === slug ? null : slug, activeTags);
                }}
                className="flex items-baseline gap-2 rounded text-left focus:outline-none focus-visible:ring-1 focus-visible:ring-accent"
              >
                {g.category.title}
                <span className="font-normal text-caption text-fg-subtle">
                  — {g.category.tagline} · {g.bots.length}
                </span>
              </button>
            </Heading>
            <ul className="grid gap-3 [grid-template-columns:repeat(auto-fill,minmax(260px,1fr))]">
              {g.bots.map((b) => (
                <BotCard
                  key={b.name}
                  bot={b}
                  triggerCount={triggerCounts?.[b.name] ?? 0}
                  chip={chipFor(b)}
                  onOpen={() => onOpen(b)}
                />
              ))}
            </ul>
          </section>
        ))}
    </>
  );
}

function SetupChipBadge({ chip }: { chip: SetupChip }) {
  switch (chip.kind) {
    case "ready":
      // The summary checks source, repositories, triggers and first run; it
      // does not evaluate secrets or funding (partial), so it never says
      // the bot is ready.
      return (
        <Badge
          variant="success"
          title="Source, repositories, triggers and the last run check out. Secrets and funding are checked on the bot page."
        >
          ✓ Wired
        </Badge>
      );
    case "attention":
      return <Badge variant="warning">● Needs attention ({chip.count})</Badge>;
    case "not-set-up":
      return <Badge variant="neutral">○ Not set up</Badge>;
  }
}

/** Duplicate a read-only catalog bot into the team's store, as an editable
 *  team bot. */
function DuplicateFromCatalogDialog({
  teamID,
  bots,
  onClose,
  onDone,
}: {
  teamID: string;
  bots: BotEntryWithSchema[];
  onClose: () => void;
  onDone: (slug: string) => void;
}) {
  const [from, setFrom] = useState("");
  const [slug, setSlug] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const valid = /^[a-z0-9_-]+$/.test(slug);
  const submit = async () => {
    setBusy(true);
    setErr(null);
    try {
      const forked = await forkBotSource(teamID, slug, from);
      onDone(forked.slug);
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title="Duplicate from catalog"
      description="Copies a catalog bot into an editable team bot."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={busy || !from || !valid}
            loading={busy}
            onClick={() => void submit()}
          >
            Duplicate
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        {err && (
          <InlineBanner tone="danger" layout="inline">
            {err}
          </InlineBanner>
        )}
        <label className="block text-xs text-fg-muted">
          Catalog bot
          <Select
            value={from}
            onChange={(e) => {
              setFrom(e.target.value);
              if (!slug) setSlug(`${e.target.value}-copy`);
            }}
          >
            <option value="">Pick a bot…</option>
            {bots.map((b) => (
              <option key={b.name} value={b.name}>
                {b.display_name?.trim() || b.name}
              </option>
            ))}
          </Select>
        </label>
        <label className="block text-xs text-fg-muted">
          New bot id
          <Input value={slug} onChange={(e) => setSlug(e.target.value)} className="font-mono" />
        </label>
        {slug && !valid && (
          <p className="text-caption text-danger">Use lowercase letters, digits, - or _.</p>
        )}
      </div>
    </Dialog>
  );
}

function BotCard({
  bot,
  triggerCount,
  chip,
  onOpen,
}: {
  bot: BotEntryWithSchema;
  triggerCount: number;
  chip: SetupChip | null;
  onOpen: () => void;
}) {
  const identity = botVisual(bot);
  const label = bot.display_name?.trim() || bot.name;
  const enabled = bot.enabled !== false;
  const kinds = [...new Set((bot.invocations ?? []).map((i) => i.kind))];
  const presetEntries = bot.presets?.entries ?? [];
  const presetCount = presetEntries.length;
  return (
    <li
      className="relative flex h-full flex-col rounded-[var(--radius-lg)] border border-border-default bg-surface-1 shadow-[var(--shadow-sm)] transition-[box-shadow,border-color,transform] duration-[var(--motion-fast)] ease-[var(--motion-ease)] hover:-translate-y-0.5 hover:border-border-strong hover:shadow-[var(--shadow-md)] focus-within:border-border-strong"
    >
      {/* The grip is the attach control (#2770, option A): a real button, so
          the tab order reaches it and Enter/Space attach — the keyboard and
          single-pointer path SC 2.1.1 / 2.5.7 owed. It sits OUTSIDE the
          card's open button (a button inside a button is invalid HTML, axe
          nested-interactive) and overlays the glyph slot the card's first
          row keeps for it, so the card's layout is unchanged. The drag still
          rides the same element, and the click mints the same reference the
          drop of this grip would. */}
      <button
        type="button"
        className="absolute left-4 top-4 z-10 shrink-0 cursor-grab select-none text-fg-muted focus:outline-none focus-visible:ring-1 focus-visible:ring-accent"
        aria-label={`Attach ${label} to the assistant`}
        title="Attach to the assistant, or drag onto it, to ask about this bot"
        {...referenceDragProps("bot", bot.rel_path || bot.name, label)}
        onClick={() => attachReferenceById("bot", bot.rel_path || bot.name, label)}
      >
        ⋮⋮
      </button>
      <button
        type="button"
        onClick={onOpen}
        className="flex h-full flex-col items-start gap-2 rounded-[var(--radius-lg)] p-4 text-left focus:outline-none focus-visible:ring-1 focus-visible:ring-accent"
        title={`Open ${label}'s bot page`}
      >
        <span className="flex w-full items-start gap-2">
          {/* The grip glyph's layout slot — the control itself sits above
              the card, outside this button. The reference uses the
              workspace-relative path because that is what an assistant can
              actually read. */}
          <span aria-hidden="true" className="shrink-0 select-none invisible">
            ⋮⋮
          </span>
          <span className="shrink-0 text-lg leading-none" aria-hidden="true">
            {identity.emoji}
          </span>
          {/* The card button is the one tab stop: the clamped blocks below
              are visual only, and its accessible name carries their text
              (#2803). The description is a span, not a p — a button takes
              phrasing content only (RGAA 8.2). The name has the row to
              itself: at the grid's narrowest column, badges beside it left
              it a few letters. */}
          <span className="flex min-w-0 flex-1 flex-col">
            <ClampText
              className={`text-sm font-semibold ${identity.color}`}
              lines={2}
              text={label}
              focusable={false}
            />
            {bot.display_name?.trim() && (
              <ClampText
                className="font-mono text-caption text-fg-subtle"
                text={bot.name}
                focusable={false}
              />
            )}
          </span>
        </span>
        <span className="flex flex-wrap items-center gap-1">
          {chip && <SetupChipBadge chip={chip} />}
          <Badge variant={enabled ? "success" : "neutral"}>
            {enabled ? "Enabled" : "Disabled"}
          </Badge>
        </span>
        {bot.description ? (
          <ClampText
            className="text-xs text-fg-muted"
            lines={2}
            text={bot.description}
            focusable={false}
          />
        ) : (
          <span className="block text-xs italic text-fg-subtle">No description.</span>
        )}
        <span className="mt-auto flex flex-wrap items-center gap-1">
          {(bot.tags ?? []).map((t) => (
            <Badge key={t}>{t}</Badge>
          ))}
          {kinds.map((k) => (
            <Badge key={k} variant="info">
              {k}
            </Badge>
          ))}
          {/* Presets are the tree's third level: name them (up to three)
              instead of only counting — a specialization you can see is
              one you can launch. Keys are the TECHNICAL names: display
              names can collide. */}
          {presetEntries.slice(0, presetCount > 3 ? 1 : 3).map((p) => (
            <Badge key={p.name} variant="accent">
              ◦ {presetDisplayName(p)}
            </Badge>
          ))}
          {presetCount > 3 && (
            <Badge>
              {presetCount} preset{presetCount === 1 ? "" : "s"}
            </Badge>
          )}
          {triggerCount > 0 && (
            <Badge variant="accent">
              {triggerCount} trigger{triggerCount === 1 ? "" : "s"}
            </Badge>
          )}
          {bot.origin === "platform" && (
            <Badge variant="warning">platform override</Badge>
          )}
          {!bot.is_bundle && <Badge>single file</Badge>}
        </span>
      </button>
    </li>
  );
}

/** RepoImportDialog is the gallery's "Import from a git repository" form —
 *  the same fields as the Catalog dialog's inline variant, backed by the
 *  shared importActions. */
function RepoImportDialog({
  open,
  onOpenChange,
  onImported,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onImported: () => void;
}) {
  const addToast = useUIStore((s) => s.addToast);
  const [url, setUrl] = useState("");
  const [ref, setRef] = useState("");
  const [path, setPath] = useState("");
  const [importing, setImporting] = useState(false);

  const onImport = async () => {
    if (!url.trim()) return;
    setImporting(true);
    try {
      const res = await importBotFromRepo({ url, ref, path });
      addToast(importSuccessMessage(res), "success");
      setUrl("");
      setRef("");
      setPath("");
      onOpenChange(false);
      onImported();
    } catch (e) {
      addToast(e instanceof Error ? e.message : "Import failed", "error");
    } finally {
      setImporting(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="Import a bot from a repository"
      description="Installs into .botz/ (git-ignored). Bots are never run automatically — inspect, then launch."
      widthClass="max-w-lg"
    >
      <div className="space-y-2">
        <Input
          type="text"
          value={url}
          onChange={(e) => setUrl(e.target.value)}
          placeholder="git URL (https://… or git@…) or local path"
          aria-label="Bot repository URL or local path"
          size="md"
        />
        <div className="flex gap-2">
          <Input
            type="text"
            value={ref}
            onChange={(e) => setRef(e.target.value)}
            placeholder="ref (branch/tag, optional)"
            aria-label="Git ref (branch or tag)"
            size="md"
            className="min-w-0 flex-1"
          />
          <Input
            type="text"
            value={path}
            onChange={(e) => setPath(e.target.value)}
            placeholder="subpath or bot name (optional)"
            aria-label="Subpath or bot name within repository"
            size="md"
            className="min-w-0 flex-1"
          />
        </div>
        <div className="flex justify-end gap-2 pt-1">
          <Button variant="secondary" size="sm" onClick={() => onOpenChange(false)} disabled={importing}>
            Cancel
          </Button>
          <Button
            variant="success"
            size="sm"
            onClick={() => void onImport()}
            disabled={importing || !url.trim()}
            loading={importing}
          >
            {importing ? "Importing…" : "Install"}
          </Button>
        </div>
      </div>
    </Dialog>
  );
}

// Cheap, non-cryptographic FNV-1a digest of the picked script for the
// react-query cache key — keying on the raw source would stringify-compare
// the whole file on every lookup.
function digest(s: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h = ((h ^ s.charCodeAt(i)) * 0x01000193) >>> 0;
  }
  return h;
}

/** ScriptImportDialog previews a lossy .js → draft .bot conversion
 *  (POST /api/v1/bots/import, dry-run first) and saves it into bots/ on
 *  confirm. The IMPORT REPORT is surfaced up-front: this is a porting
 *  accelerator, not a faithful translation, and the draft must be
 *  reviewed before it is run. */
function ScriptImportDialog({
  filename,
  source,
  onClose,
  onImported,
}: {
  filename: string;
  source: string;
  onClose: () => void;
  onImported: () => void;
}) {
  const addToast = useUIStore((s) => s.addToast);
  const [saving, setSaving] = useState(false);

  // Dry-run conversion preview. The dialog is mounted only while a script
  // is picked, so the query fetches exactly then; retry is off because a
  // parse failure IS the result, not a transient hiccup to smooth over.
  const previewQuery = useQuery<ImportScriptResult>({
    queryKey: ["bot-script-import-preview", filename, digest(source)],
    queryFn: () => importBotScript({ source, filename, dry_run: true }),
    retry: false,
  });
  const preview = previewQuery.data ?? null;
  const error = previewQuery.error
    ? previewQuery.error instanceof Error
      ? previewQuery.error.message
      : "Import failed"
    : null;

  const onSave = async () => {
    setSaving(true);
    try {
      const res = await importBotScript({ source, filename });
      addToast(`Imported ${res.workflow_name} → ${res.path}`, "success");
      onClose();
      onImported();
    } catch (e) {
      addToast(e instanceof Error ? e.message : "Import failed", "error");
    } finally {
      setSaving(false);
    }
  };

  const reportBlock = (label: string, entries?: string[]) =>
    entries && entries.length > 0 ? (
      <div>
        <div className="text-caption font-medium text-fg-muted">
          {label} ({entries.length})
        </div>
        <ul className="ml-3 list-disc text-caption text-fg-subtle">
          {entries.map((e, i) => (
            <li key={i} className="font-mono">
              {e}
            </li>
          ))}
        </ul>
      </div>
    ) : null;

  return (
    <Dialog
      open
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title={`Import ${filename} as a draft bot`}
      description="Lossy conversion — the script's JS is never run. Review every IMPORT marker before launching the draft."
      widthClass="max-w-3xl"
    >
      <div className="space-y-3">
        {error && (
          <InlineBanner tone="danger" layout="inline">
            {error}
          </InlineBanner>
        )}
        {!error && !preview && (
          <div className="flex items-center gap-2 text-xs text-fg-muted">
            <Spinner /> Converting…
          </div>
        )}
        {preview && (
          <>
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <span className="text-fg-muted">workflow</span>
              <span className="font-mono font-medium text-fg-default">
                {preview.workflow_name}
              </span>
              {preview.needs_attention ? (
                <Badge variant="warning">needs review</Badge>
              ) : (
                <Badge variant="success">clean import</Badge>
              )}
            </div>
            <div className="grid gap-2 sm:grid-cols-2">
              {reportBlock("Mapped", preview.report.mapped)}
              {reportBlock("Holes (vars to fill)", preview.report.holes)}
              {reportBlock("Placeholders", preview.report.placeholders)}
              {reportBlock("Dropped", preview.report.dropped)}
            </div>
            <div>
              <div className="text-caption font-medium text-fg-muted">Draft preview</div>
              <pre className="max-h-72 overflow-auto rounded border border-border-subtle bg-surface-0 p-2 text-caption leading-snug">
                <code>{preview.bot_source}</code>
              </pre>
            </div>
          </>
        )}
        <div className="flex justify-end gap-2 pt-1">
          <Button variant="secondary" size="sm" onClick={onClose} disabled={saving}>
            Cancel
          </Button>
          <Button
            variant="success"
            size="sm"
            onClick={() => void onSave()}
            disabled={saving || !preview}
            loading={saving}
          >
            {saving ? "Saving…" : "Save draft to bots/"}
          </Button>
        </div>
      </div>
    </Dialog>
  );
}
