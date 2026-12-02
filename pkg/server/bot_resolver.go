package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// legacyRunWorkflowSource resolves exactly the tier recorded by the run.
// It never promotes a deleted team source to a platform or baked namesake.
func (s *Server) legacyRunWorkflowSource(ctx context.Context, r *store.Run) (*workflowfile.Snapshot, error) {
	slug, tenant := r.BotID, r.BotSourceTenant
	if slug == "" {
		slug = r.BundleName
	}
	if tenant == "" && r.BotSourceTier == store.BotSourceTierTeam {
		tenant = r.TenantID
	}
	if tenant == "" && r.BotSourceTier == store.BotSourceTierPlatform {
		tenant = botsource.PlatformTenantID
	}
	missing := &runview.WorkflowUnavailable{Code: "bot_source_missing", Source: slug, Message: fmt.Sprintf("bot source %q is unavailable", slug)}
	if s.botSources == nil || slug == "" || tenant == "" {
		return nil, missing
	}
	row, err := s.botSources.GetBySlug(store.WithTenant(ctx, tenant), tenant, slug)
	if errors.Is(err, botsource.ErrNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, fmt.Errorf("read bot source %q: %w", slug, err)
	}
	files := make(map[string]string, len(row.Files))
	for path, text := range row.Files {
		files[path] = text
	}
	main := bundle.MainBotFile
	if r.BundleWorkflow != "" {
		if manifest := row.Manifest(); manifest != nil {
			for _, exp := range manifest.Exports.Workflows {
				if exp.ID == r.BundleWorkflow {
					main = exp.Path
					break
				}
			}
		}
	}
	return &workflowfile.Snapshot{Main: main, Files: files, Bundle: true}, nil
}

// This file is the server's ONE bot-resolution authority. Every site that
// turns a bot id into launchable source, a manifest, or catalog metadata goes
// through it, so the resolution precedence — team botsource → platform
// botsource → baked catalog FS — holds at every surface at once (launch,
// resume, webhooks, schedules, board dispatch, triggers, command discovery,
// hand-offs, listing). A site that read the baked registry directly would
// silently ignore a platform override; the static sweep test
// (bot_resolver_sweep_test.go) forbids new direct botregistry reads in this
// package.
//
// The team tier applies on EVERY launch surface, because every launcher
// knows the team it launches for: the card's, the subscription's, the
// schedule's, the webhook token's. A team that forks a bot gets its fork on
// its board cards and its webhook reviews as much as on the studio button —
// and each launch RECORDS the tier that served it (launchBot.Tier →
// LaunchSpec.BotSourceTier → Run.BotSourceTier), so a fork is never a silent
// substitution. A surface with no team id has none to invent: it resolves
// platform-over-baked and says so by passing an empty team.
//
// A metadata read DESCRIBES a launch, so it resolves the tier that SERVES
// that launch — the same three-tier order, from the same team id. Reading a
// different tier is a disagreement with no diagnostic: a fork that renames
// its `consumes:` var gets an empty seed, a fork that moves its gate context
// greens a status nothing requires, a fork that renames its `/command`
// stamps the operator's text under a var the running bundle never declared.
//
// Which tenant a lane passes depends on what it describes:
//   - a delivery about to launch → the launching team (the webhook config's
//     tenant, the request's active team): effectiveFindByNameForTeam,
//     effectiveEntriesForTeam, botManifestFor, botExistsForTeam;
//   - a run that ALREADY launched → that run's own BotSourceTenant, which
//     records the tier it resolved through: teamBotManifest. The ambient
//     tenant is the wrong question there — a team's own run may still have
//     been served by the platform or baked tier.
//
// The tenant-free forms (effectiveEntriesWithSchema / effectiveFindByName /
// botExists / platformBotManifest / botManifest) remain, as the platform +
// baked floor every team-aware form falls through to, and as the answer for
// the lanes that genuinely hold no tenant: the native board's comment
// dispatcher (a single local store, no tenancy) and the deployment-wide
// producer floor a hand-off scan starts from.
//
// The team tier's rows are read through teamBotRow, so an operator-typed
// spelling (`feature_dev` for `feature-dev`) reaches the launch and the
// metadata alike — one row resolution, never two that can diverge.

// launchBot is a resolved, launch-ready bot. Cloud resolution freezes its
// collection before compile and carries the same snapshot to the runner.
type launchBot struct {
	BotID  string
	Origin string // "team" | "platform" | "catalog"
	Path   string // logical label for stored bots, FS path for catalog
	Source string
	// BundleDir is the server-side materialization used for compilation.
	// Cloud catalog and stored bots both use it; Cleanup owns the collection.
	BundleDir string
	// BundleEntry is the launched entry's base name inside BundleDir when it
	// is not the canonical main.bot: a bundle's promoted sibling entry, or
	// the loose catalogue file the snapshot froze alone (#1896). The compile
	// opens BundleDir WITH it (bundle.OpenDirEntry) — opening for main.bot
	// would refuse the dir a loose entry froze.
	BundleEntry string
	// Ref carries the snapshot and, for stored origins, the row provenance.
	Ref *runview.BotBundleRef
	// sourceRowID is the botsource row id a STORED origin resolved from —
	// the identity half of the #1381 version pin: a delete-and-recreate of
	// the same slug mints a new id, so a pin taken on the old incarnation
	// can never be served by the new one. Empty for non-stored tiers.
	sourceRowID string
	// Manifest describes the exact tier that supplied Source.
	Manifest        *bundle.Manifest
	cleanupSnapshot func()
}

// Tier maps the resolution's origin onto the persisted tier vocabulary
// (store.BotSourceTier*). One conversion site: Origin is the resolver's
// internal word, BotSourceTier the operator-facing one.
func (lb *launchBot) Tier() string {
	switch lb.Origin {
	case "team":
		return store.BotSourceTierTeam
	case "platform":
		return store.BotSourceTierPlatform
	default:
		return store.BotSourceTierBaked
	}
}

// Stamp applies the resolution onto a LaunchSpec.
func (lb *launchBot) Stamp(spec *runview.LaunchSpec) {
	spec.FilePath = lb.Path
	spec.Source = lb.Source
	spec.BotID = lb.BotID
	lb.StampBundle(spec)
}

// StampBundle stamps the compile dir, the runner ref, the tier that served
// the launch and the served manifest's name, for callers that resolved path/source separately (the studio
// derives an absolute path first). Nil-safe.
func (lb *launchBot) StampBundle(spec *runview.LaunchSpec) {
	if lb == nil {
		return
	}
	spec.BundleDir = lb.BundleDir
	spec.BundleEntry = lb.BundleEntry
	spec.BotBundle = lb.Ref
	spec.BotSourceTier = lb.Tier()
	spec.BotManifestName = lb.manifestName()
}

// manifestName is the served manifest's name, the second spelling the
// routing cells' bot dimension reaches this bot by (a team fork keeps its
// catalogue bot's name under its own slug): "" when the manifest names
// none, or names the bot id itself.
func (lb *launchBot) manifestName() string {
	if lb == nil || lb.Manifest == nil {
		return ""
	}
	if name := strings.TrimSpace(lb.Manifest.Name); name != lb.BotID {
		return name
	}
	return ""
}

// botIdentity is the bot a launch of lb folds the routing cells for.
func (lb *launchBot) botIdentity() llmroute.BotIdentity {
	return llmroute.BotIdentity{ID: lb.BotID, Name: lb.manifestName()}
}

// stampResumeBundle is StampBundle for a ResumeSpec: the same bundle facts,
// from the same resolution, so a resume compiles against the entry the
// launch named. Callers nil-check lb before calling.
func (lb *launchBot) stampResumeBundle(spec *runview.ResumeSpec) {
	spec.BundleDir = lb.BundleDir
	spec.BundleEntry = lb.BundleEntry
	spec.BotBundle = lb.Ref
}

// Cleanup removes the materialized bundle dir, if any. Safe on nil.
func (lb *launchBot) Cleanup() {
	if lb != nil && lb.cleanupSnapshot != nil {
		lb.cleanupSnapshot()
		return
	}
	if lb != nil && lb.BundleDir != "" {
		_ = os.RemoveAll(lb.BundleDir)
	}
}

// resolveBotTiered resolves a bot id (or a catalog-shaped file path) through
// the tiers: the caller's team store (when teamID is non-empty), the platform
// store, then the baked catalog FS. Returns (nil, nil) when nothing matches —
// the caller keeps its own "not found" semantics. A stored row that fails to
// materialize is an explicit error, never a silent fall-through to the baked
// tier (that would pair this launch with resources the operator replaced).
func (s *Server) resolveBotTiered(ctx context.Context, teamID, botID, filePath string) (*launchBot, error) {
	hit, found, err := s.resolveBotTier(ctx, teamID, botID, filePath)
	if err != nil || !found {
		return nil, err
	}
	return s.launchBotOfTier(ctx, teamID, hit)
}

// launchBotOfTier is the launch-ready bot of a tier decision: the tier's
// bundle materialized, and in cloud frozen with its collection. A launch
// (resolveBotTiered) and the read of a bot's launch program
// (handleBotLaunchSource) both come through here, so the program one reads is
// the program the other runs.
func (s *Server) launchBotOfTier(ctx context.Context, teamID string, hit botTierHit) (*launchBot, error) {
	lb, err := s.rawLaunchBotOfTier(ctx, hit)
	if err != nil || s.cfg.Mode != "cloud" {
		return lb, err
	}
	return s.snapshotLaunchBot(ctx, teamID, lb)
}

// launchProgramOf is what a launch of lb hands the compile as its entry: the
// label and the inline source, or — a local catalog bot, onDisk — the real
// file alone, so its bundle-relative skills and prompts remain adjacent. The
// ONE rule the launch (handleLaunchRun) and the read of a bot's program
// (handleBotLaunchSource) both apply, so the identity one issues is the
// identity the other compiles.
func (s *Server) launchProgramOf(lb *launchBot) (path, source string, onDisk bool) {
	if s.cfg.Mode == "cloud" || lb.Origin != "catalog" {
		return lb.Path, lb.Source, false
	}
	return lb.Path, "", true
}

// tierReadGuard is asked about every tier whose bundle a resolution is about
// to materialize — the bot itself and, in a freeze, each bundle it builds on
// (a fragment's or a skill's producer, a child bundle) — BEFORE anything of
// it is read. It rides the context of a resolution made to SHOW a program, or
// to hold a launch to a pin only a reader can have been issued
// (withTierReadGuard); a resolution that carries none reads every tier, as a
// launch always has.
type tierReadGuard func(hit botTierHit) error

// tierUnavailableError is a stored tier that did not answer the tier
// decision — its store failed on anything but an absence. The name may or may
// not resolve there: transient, where an absence or a refusal is the bot as
// stored. The message is the wrapped error's.
type tierUnavailableError struct{ err error }

func (e *tierUnavailableError) Error() string { return e.err.Error() }
func (e *tierUnavailableError) Unwrap() error { return e.err }

type tierReadGuardKey struct{}

func tierReadGuardOf(ctx context.Context) tierReadGuard {
	guard, _ := ctx.Value(tierReadGuardKey{}).(tierReadGuard)
	return guard
}

// Raw resolution is also used while collecting a snapshot's child bundles;
// recursively snapshotting each child would lose the shared collection root.
func (s *Server) resolveBotTieredRaw(ctx context.Context, teamID, botID, filePath string) (*launchBot, error) {
	hit, found, err := s.resolveBotTier(ctx, teamID, botID, filePath)
	if err != nil || !found {
		return nil, err
	}
	return s.rawLaunchBotOfTier(ctx, hit)
}

// rawLaunchBotOfTier materializes the tier a resolution chose, unfrozen. It
// is the one door every bundle of a resolution comes through, which is where
// the context's read guard, when there is one, refuses a tier.
func (s *Server) rawLaunchBotOfTier(ctx context.Context, hit botTierHit) (*launchBot, error) {
	if guard := tierReadGuardOf(ctx); guard != nil {
		if err := guard(hit); err != nil {
			return nil, err
		}
	}
	if hit.origin != "catalog" {
		return s.storedLaunchBot(hit.row, hit.origin)
	}
	path := hit.entry.MainFile()
	b, err := os.ReadFile(path)
	if err != nil {
		// The id RESOLVED but its source cannot be read — a real error, not
		// an absence.
		return nil, fmt.Errorf("read bot %q: %w", hit.slug, err)
	}
	m, err := loadCatalogManifest(hit.slug, path)
	if err != nil {
		return nil, err
	}
	// The discovered name, not the requested spelling: the stored tiers hand
	// back the row's canonical slug, so the catalog tier must answer with the
	// same kind of value or the identical launch carries one id with a team
	// fork and another without. Run documents, bot-scoped memory, board
	// attribution, secret bindings, pledges and the BYOK audience all key on
	// it (docs/byok.md: a credential's write edge and its read edge must
	// agree — fold both, or fold neither).
	return &launchBot{BotID: hit.entry.Name, Origin: "catalog", Path: path, Source: string(b), Manifest: m}, nil
}

// botTierHit is the tier a bot id resolves through, before anything is
// materialized: the stored row of the team or platform tier, or the baked
// catalogue entry.
type botTierHit struct {
	origin string // "team" | "platform" | "catalog", launchBot.Origin's words
	slug   string // the id as asked, for error messages
	row    botsource.BotSource
	entry  botregistry.Entry
}

// resolveBotTier is THE tier decision of the automated launch surfaces —
// team row, then platform row, then the baked catalogue — taken without
// materializing anything. resolveBotTieredRaw launches what it answers, and
// servingBotManifest reads the manifest of what it answers, so a lane that
// mints from a bot's manifest reads the bundle the launch runs rather than a
// second lookup with its own fall-through. found is false only for a genuine
// absence: a store that cannot answer is an error, never the next tier.
func (s *Server) resolveBotTier(ctx context.Context, teamID, botID, filePath string) (botTierHit, bool, error) {
	slug := strings.TrimSpace(botID)
	if slug == "" {
		slug = inferCatalogBotID(filePath)
	}
	if slug == "" {
		return botTierHit{}, false, nil
	}
	// The catalog tier tolerates spelling variants (feature_dev /
	// Feature-Dev / "feature dev" → feature-dev; ResolveBotEntry normalizes
	// internally), and board cards / trigger subscriptions rely on it. The
	// PLATFORM tier (here) and the TEAM tier (teamBotRow) must tolerate the
	// same set, or a stored bot is silently bypassed for every non-canonical
	// spelling. Each resolves into its OWN variable and never rewrites
	// `slug`: rewriting it let a platform entry's canonical name miss the
	// team row and hijack the team tier — team > platform must hold even
	// across spellings.
	platformSlug := slug
	if s.botSources != nil {
		if norm := botregistry.NormalizeName(slug); norm != slug {
			for _, e := range s.platformBotEntries() {
				if botregistry.NormalizeName(e.Name) == norm {
					platformSlug = e.Name
					break
				}
			}
		}
	}
	if s.botSources != nil {
		// Only ErrNotFound falls through to the next tier: any other store
		// error must surface, or a Mongo blip would silently launch the
		// STALE BAKED bot — the exact façade the runner-side version check
		// refuses (erreurs-explicites, both halves of the same contract).
		if teamID != "" {
			bs, found, err := s.teamBotRow(ctx, teamID, slug)
			switch {
			case err != nil:
				return botTierHit{}, false, &tierUnavailableError{fmt.Errorf("resolve bot %q (team tier): %w", slug, err)}
			case found:
				return botTierHit{origin: "team", slug: slug, row: bs}, true, nil
			}
		}
		pctx := store.WithTenant(ctx, botsource.PlatformTenantID)
		bs, err := s.botSources.GetBySlug(pctx, botsource.PlatformTenantID, platformSlug)
		switch {
		case err == nil:
			return botTierHit{origin: "platform", slug: slug, row: bs}, true, nil
		case !errors.Is(err, botsource.ErrNotFound):
			return botTierHit{}, false, &tierUnavailableError{fmt.Errorf("resolve bot %q (platform tier): %w", platformSlug, err)}
		}
	}
	paths, captured := ctx.Value(assistantWatchBotPathsKey{}).([]string)
	if !captured {
		paths = s.effectivePaths()
	}
	entry, err := botregistry.ResolveBotEntry(slug, paths)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return botTierHit{}, false, nil // unknown id = not found here, the caller decides
		}
		// A matching malformed bundle is not absence: preserve the discovery
		// diagnostic so studio/webhook launches explain why it is unavailable.
		return botTierHit{}, false, err
	}
	return botTierHit{origin: "catalog", slug: slug, entry: entry}, true, nil
}

// loadCatalogManifest reads the manifest beside a catalogue bot's main file,
// under either accepted name. Nil (no error) for a bundle that ships none.
func loadCatalogManifest(slug, mainFile string) (*bundle.Manifest, error) {
	m, err := bundle.LoadManifest(filepath.Join(filepath.Dir(mainFile), bundle.ManifestFile))
	if err == nil && m == nil {
		m, err = bundle.LoadManifest(filepath.Join(filepath.Dir(mainFile), bundle.ManifestFileAlt))
	}
	if err != nil {
		return nil, fmt.Errorf("read bot %q manifest: %w", slug, err)
	}
	return m, nil
}

// servingBotManifest is the manifest of the bundle teamID's automated launch
// of botID would run: resolveBotTier's answer, never a separate lookup. A
// stored row without a manifest WINS resolution, so it answers nil — it does
// not fall through to a same-slug platform or catalogue manifest that would
// describe code that is not running. A store that cannot answer is an error.
// Nil, nil when the id resolves nowhere.
func (s *Server) servingBotManifest(ctx context.Context, teamID, botID string) (*bundle.Manifest, error) {
	hit, found, err := s.resolveBotTier(ctx, teamID, botID, "")
	if err != nil || !found {
		return nil, err
	}
	if hit.origin != "catalog" {
		return hit.row.Manifest(), nil
	}
	return loadCatalogManifest(hit.slug, hit.entry.MainFile())
}

// teamBotRow finds teamID's OWN botsource row for a bot id, tolerating the
// spelling variants the catalog and platform tiers tolerate. It reports
// (row, found, err); only a genuine absence is (_, false, nil), so a store
// failure can never be read as "this team authored no such bot" and fall
// through to a bundle nobody chose.
//
// Two passes. The indexed read answers the exact spelling — the common
// case, and the only one a `(tenant, slug)` index can serve. The scan is
// what makes the tolerance SYMMETRIC: `botsource.ValidSlug` admits `_`, so
// BOTH the query and the stored slug may be non-canonical, and matching
// those needs both sides normalized, which no index can answer. It runs
// only after the exact read missed, and reads one tenant's own rows.
func (s *Server) teamBotRow(ctx context.Context, teamID, slug string) (botsource.BotSource, bool, error) {
	tctx := store.WithTenant(ctx, teamID)
	bs, err := s.botSources.GetBySlug(tctx, teamID, slug)
	switch {
	case err == nil:
		return bs, true, nil
	case !errors.Is(err, botsource.ErrNotFound):
		return botsource.BotSource{}, false, err
	}
	norm := botregistry.NormalizeName(slug)
	list, err := s.botSources.ListByTenant(tctx, teamID)
	if err != nil {
		return botsource.BotSource{}, false, err
	}
	for i := range list {
		if botregistry.NormalizeName(list[i].Slug) == norm {
			return list[i], true, nil
		}
	}
	return botsource.BotSource{}, false, nil
}

// storedLaunchBot materializes one stored row into a launch-ready bot.
func (s *Server) storedLaunchBot(bs botsource.BotSource, origin string) (*launchBot, error) {
	main := bs.Files[botsource.MainBotFile]
	if strings.TrimSpace(main) == "" {
		return nil, fmt.Errorf("bot source %s/%s: %s is empty", bs.TenantID, bs.Slug, botsource.MainBotFile)
	}
	dir, err := os.MkdirTemp("", "iterion-launch-bot-*")
	if err != nil {
		return nil, fmt.Errorf("bot source %s: %w", bs.Slug, err)
	}
	if err := botsource.MaterializeStored(dir, bs.Files); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	// The override wins — that is the tier's purpose — but say so when this
	// image bakes a NEWER bundle for the same slug, or a bot pinned by one
	// push keeps serving across releases with nothing naming the shadow.
	if m := bs.Manifest(); m != nil {
		s.warnIfOverrideShadowsNewerBake(bs.TenantID, bs.Slug, origin, m.Version)
	}
	return &launchBot{
		BotID:       bs.Slug,
		Origin:      origin,
		Path:        "bots/" + bs.Slug + "/" + botsource.MainBotFile,
		Source:      main,
		BundleDir:   dir,
		Ref:         &runview.BotBundleRef{TenantID: bs.TenantID, Slug: bs.Slug, Version: bs.Version},
		sourceRowID: bs.ID,
		Manifest:    bs.Manifest(),
	}, nil
}

// resolveBotSource resolves a bot id for the AUTOMATED launch surfaces
// (webhooks, schedules, board dispatch, triggers) through the full tier
// order: teamID's own botsource row, then the platform store, then the baked
// catalog. Errors when the id resolves nowhere.
//
// teamID is the tenant the launch is FOR — the card's, the subscription's,
// the schedule's, the webhook token's. It is the one thing this chokepoint
// cannot derive for itself, so it is a parameter and not a ctx read: nearby
// code re-scopes the ctx for forge and secret lookups, and a tier resolved
// off whichever tenant happened to be on the ctx would be a different
// question from "who is this launch for". Empty is legitimate only for a
// surface that genuinely has no tenant; the resolver sweep test keeps that
// set closed.
func (s *Server) resolveBotSource(ctx context.Context, teamID, botID string) (*launchBot, error) {
	lb, err := s.resolveBotTiered(ctx, teamID, botID, "")
	if err != nil {
		return nil, err
	}
	if lb == nil {
		return nil, fmt.Errorf("bot %q not found", botID)
	}
	return lb, nil
}

// ---- catalog metadata overlay (entries + manifests) ----

// platformBotSet is the cached projection of the platform tenant's rows:
// the schema-augmented entry set AND the decoded manifests, built from the
// same list read so the two can never disagree within a TTL window.
type platformBotSet struct {
	entries   []botregistry.EntryWithSchema
	manifests map[string]*bundle.Manifest
	// slugs is EVERY platform row, versioned or not — a row still WINS
	// resolution when it carries no manifest (storedLaunchBot asks only for a
	// non-empty main.bot), so "does a platform row serve this slug" cannot be
	// answered from manifests. Nor from entries: materializeBotEntries drops a
	// row whose Materialize failed and returns nil on a ListWithSchema error,
	// so absence there is not absence in the store. The list read is the
	// authority, and this is its projection.
	slugs       map[string]struct{}
	diagnostics []botregistry.DiscoveryError
}

// platformBotSetCached returns the resolver-cached set (30s TTL,
// invalidate-on-own-write, serve-last-known on a store outage — one cache
// mechanism, not a sibling with divergent semantics). Nil without a
// bot-source store (local mode).
func (s *Server) platformBotSetCached() *platformBotSet {
	if s.botSources == nil || s.platformBots == nil {
		return nil
	}
	return s.platformBots.Get(context.Background())
}

// platformBotEntries returns the platform overrides as schema-augmented
// entries; nil when the platform tenant holds no rows.
func (s *Server) platformBotEntries() []botregistry.EntryWithSchema {
	set := s.platformBotSetCached()
	if set == nil {
		return nil
	}
	return set.entries
}

// newPlatformBotsResolver builds the entry-set cache. The fetch propagates
// a ListByTenant failure so an outage serves the LAST-KNOWN entry set
// instead of caching an empty one (platform metadata silently vanishing
// from command discovery / hand-offs for a TTL window).
func (s *Server) newPlatformBotsResolver() *platformcfg.Resolver[platformBotSet] {
	return platformcfg.NewResolverFunc(func(ctx context.Context) (*platformBotSet, error) {
		if s.botSources == nil {
			return nil, nil
		}
		list, err := s.botSources.ListByTenant(store.WithTenant(ctx, botsource.PlatformTenantID), botsource.PlatformTenantID)
		if err != nil {
			return nil, err
		}
		entries, diags := s.materializeBotEntriesWithDiagnostics(list)
		set := platformBotSet{
			entries:     entries,
			diagnostics: diags,
			manifests:   make(map[string]*bundle.Manifest, len(list)),
			slugs:       make(map[string]struct{}, len(list)),
		}
		for i := range list {
			set.slugs[list[i].Slug] = struct{}{}
			if m := list[i].Manifest(); m != nil {
				set.manifests[list[i].Slug] = m
			}
		}
		return &set, nil
	}, s.logger.Warn)
}

// invalidatePlatformBots forces the next read to re-list, so the replica
// that served a platform-bot mutation reads its own write immediately.
func (s *Server) invalidatePlatformBots() {
	s.platformBots.Invalidate()
}

// effectiveEntriesWithSchema returns the baked catalog overlaid with the
// platform overrides: a platform entry REPLACES the same-slug baked entry,
// a new-slug platform bot is appended. The platform + baked floor —
// effectiveEntriesForTeam adds the team tier on top for a lane that knows
// which team its launch is for.
//
// These are the catalog reads of the launch lanes that never ask what the
// workspace overlay says of a bot's visibility — the webhook hand-off's
// consumers, the review gate's var default, the forge command map and its
// pause notice, the trigger spine's derivation. Listing PAST an overlay its
// reader refuses is what they need: a refusal would take down the whole
// catalog read (a trigger derivation answering 500, a hand-off seed list
// empty) while the launch itself resolves without the overlay
// (ResolveBotEntry). The Bots gallery and the card launch, which DO judge
// visibility, keep the fail-closed refusal (botListOptions).
func (s *Server) effectiveEntriesWithSchema() ([]botregistry.EntryWithSchema, error) {
	opts := s.botListOptions()
	opts.ListPastAnUnreadOverlay = true
	catalog, err := botregistry.ListWithSchema(opts)
	if err != nil {
		return nil, err
	}
	return overlayEntriesByName(catalog, s.platformBotEntries()), nil
}

// effectiveEntriesForTeam is effectiveEntriesWithSchema with teamID's own
// rows overlaid last — the whole-set counterpart of
// effectiveFindByNameForTeam, for the lanes that read the SET rather than
// one name (command discovery, the label route's invocation).
//
// A team row REPLACES the same-slug platform/baked entry and a slug only the
// team authored is appended, matching launch resolution exactly: reading a
// narrower set means routing a command to a bundle that does not declare it,
// or refusing one that does.
//
// It materialises the team's bundles (storedBotEntries), so it belongs on a
// per-delivery path, not a per-run one; a lane that needs a single bot asks
// effectiveFindByNameForTeam, which materialises one row.
func (s *Server) effectiveEntriesForTeam(ctx context.Context, teamID string) ([]botregistry.EntryWithSchema, error) {
	base, err := s.effectiveEntriesWithSchema()
	if err != nil {
		return nil, err
	}
	if teamID == "" || s.botSources == nil {
		return base, nil
	}
	return overlayEntriesByName(base, s.storedBotEntries(ctx, teamID)), nil
}

// overlayEntriesByName lays overrides over base by entry name: a same-name
// override replaces in place (keeping the base's position, so a listing does
// not reshuffle when an override appears), a new name is appended. The ONE
// definition of the tier overlay, so the platform pass and the team pass
// cannot acquire different precedence.
func overlayEntriesByName(base, overrides []botregistry.EntryWithSchema) []botregistry.EntryWithSchema {
	if len(overrides) == 0 {
		return base
	}
	byName := make(map[string]int, len(base))
	for i, e := range base {
		byName[e.Name] = i
	}
	out := base
	for _, e := range overrides {
		if i, ok := byName[e.Name]; ok {
			out[i] = e
			continue
		}
		byName[e.Name] = len(out)
		out = append(out, e)
	}
	return out
}

// effectiveEntries is effectiveEntriesWithSchema flattened to plain entries.
func (s *Server) effectiveEntries() ([]botregistry.Entry, error) {
	return flattenEntries(s.effectiveEntriesWithSchema())
}

// effectiveEntriesFor is effectiveEntriesForTeam flattened to plain entries.
func (s *Server) effectiveEntriesFor(ctx context.Context, teamID string) ([]botregistry.Entry, error) {
	return flattenEntries(s.effectiveEntriesForTeam(ctx, teamID))
}

func flattenEntries(withSchema []botregistry.EntryWithSchema, err error) ([]botregistry.Entry, error) {
	if err != nil {
		return nil, err
	}
	out := make([]botregistry.Entry, 0, len(withSchema))
	for _, e := range withSchema {
		out = append(out, e.Entry)
	}
	return out, nil
}

// platformBotManifest returns the manifest of a platform override, or nil
// when there is none (or it carries no manifest). The manifest tier behind
// botManifest, so retry-policy/config-share reads honor an override. Served
// from the resolver cache — botManifest sits on every launch's retry-policy
// resolution, which must not pay an unbounded per-call store read.
func (s *Server) platformBotManifest(slug string) *bundle.Manifest {
	if slug == "" {
		return nil
	}
	set := s.platformBotSetCached()
	if set == nil {
		return nil
	}
	return set.manifests[slug]
}

// entryOrigin reports how a bot name currently resolves for display:
// "platform" when a deployment override shadows it, else "catalog". Keeps
// the detail/PUT responses consistent with the list's origin so the studio
// badge doesn't flicker between surfaces.
//
// It answers for the platform + baked tiers only; a caller that must also
// know whether the ACTIVE TEAM shadows the name (the two FS-catalog write
// paths, which would otherwise edit the bundle every tenant shares) asks
// entryOriginFor.
//
// The match is exact then NormalizeName-folded, the same two passes
// effectiveFindByName makes: an origin stricter than the lookup it labels
// would call a platform override "catalog" for every non-canonical spelling
// the launcher accepts.
func (s *Server) entryOrigin(name string) string {
	entries := s.platformBotEntries()
	for _, e := range entries {
		if e.Name == name {
			return "platform"
		}
	}
	if nn := botregistry.NormalizeName(name); nn != "" {
		for _, e := range entries {
			if botregistry.NormalizeName(e.Name) == nn {
				return "platform"
			}
		}
	}
	return "catalog"
}

// entryOriginFor is entryOrigin with the team tier consulted first —
// "tenant" when teamID authored a row of that name. The tier vocabulary the
// /bots views already render (botEntryView.Origin), resolved from one place.
func (s *Server) entryOriginFor(ctx context.Context, teamID, name string) string {
	if teamID != "" && s.botSources != nil && strings.TrimSpace(name) != "" {
		if _, found, err := s.teamBotRow(ctx, teamID, name); err == nil && found {
			return "tenant"
		} else if err != nil {
			s.logWarn("bot source %s/%s: %v — the origin was read from the platform tier", teamID, name, err)
		}
	}
	return s.entryOrigin(name)
}

// botExists reports whether a bot id resolves on the platform + baked tiers
// WITHOUT materializing anything — the cheap probe for callers that only
// route. botExistsForTeam adds the team tier for a lane that knows the team
// its launch is for.
func (s *Server) botExists(botID string) bool {
	for _, e := range s.platformBotEntries() {
		if e.Name == botID {
			return true
		}
	}
	_, err := botregistry.ResolveBotPath(botID, s.effectivePaths())
	return err == nil
}

// botExistsForTeam reports whether a bot id resolves for teamID — its own
// row first, then platform over baked. Same three tiers as the launch, so a
// routing gate cannot refuse a bot the launch would have served: a team's
// own bot exists nowhere in the catalog, and answering "no" for it silently
// disables the whole command surface that bot was authored for.
//
// Still cheap enough for a hot path: the team pass is one indexed row read
// (teamBotRow), and nothing is materialized on either tier.
func (s *Server) botExistsForTeam(ctx context.Context, teamID, botID string) bool {
	if teamID != "" && s.botSources != nil && strings.TrimSpace(botID) != "" {
		switch _, found, err := s.teamBotRow(ctx, teamID, botID); {
		case err != nil:
			// A store blip is not "this team authored no such bot": say so,
			// then fall through to the tiers that can still answer.
			s.logWarn("bot source %s/%s: %v — the existence probe fell through to the platform tier", teamID, botID, err)
		case found:
			return true
		}
	}
	return s.botExists(botID)
}

// teamBotManifest reads the manifest of a TEAM-authored bot row. It is for
// callers holding the tier a bot actually resolved through — a run's
// BotSourceTenant — so that a run's own manifest is read where the run came
// from. Nil when the tenant names no team row (empty, the platform sentinel,
// or no such slug), leaving the caller on the platform + baked tiers.
//
// Distinct from effectiveFindByNameForTeam by the QUESTION, not the tier: a
// run's provenance is a fact already recorded, so this takes it verbatim and
// never re-derives it from an ambient tenant — a team's own run may still
// have been served by the platform or baked tier, and the run says which.
//
// It resolves the row through teamBotRow, so one row resolution serves the
// launch, the entry metadata and the manifest: a card's spelling cannot
// reach one and miss another.
func (s *Server) teamBotManifest(ctx context.Context, tenantID, slug string) *bundle.Manifest {
	slug = strings.TrimSpace(slug)
	tenantID = strings.TrimSpace(tenantID)
	if s.botSources == nil || slug == "" || tenantID == "" || tenantID == botsource.PlatformTenantID {
		return nil
	}
	bs, found, err := s.teamBotRow(ctx, tenantID, slug)
	if err != nil {
		// A store blip is not "this team authored no such bot": say so,
		// then fall through to the tiers that can still answer.
		s.logger.Warn("bot source %s/%s: %v — reading the manifest fell through to the platform tier", tenantID, slug, err)
		return nil
	}
	if !found {
		return nil
	}
	return bs.Manifest()
}

// effectiveFindByNameForTeam is effectiveFindByName with the launching
// team's own row consulted first — the metadata counterpart of the launch
// resolution, for the lanes where the two describe the SAME delivery.
//
// It exists because a lane that launches a team's fork and then reads the
// origin's manifest disagrees with itself in silence: a fork that renames a
// `consumes:` var gets an empty seed, not an error. It resolves the row
// through teamBotRow, so the spelling a card carries reaches the same row on
// both reads.
//
// It reads ONE name, materialising one row; a lane that needs the whole set
// asks effectiveEntriesForTeam. effectiveFindByName remains as the platform
// + baked floor this falls through to, and as the answer for the lanes that
// hold no tenant at all (see the contract at the top of this file).
func (s *Server) effectiveFindByNameForTeam(ctx context.Context, teamID, name string) (botregistry.EntryWithSchema, bool, error) {
	if teamID != "" && s.botSources != nil && strings.TrimSpace(name) != "" {
		entry, found, err := s.storedBotEntry(ctx, teamID, name)
		switch {
		case err != nil:
			// A store blip — or a bundle whose own metadata will not parse —
			// is not "this team authored no such bot": say so, then fall
			// through to the tiers that can still answer.
			s.logger.Warn("%v — reading the metadata fell through to the platform tier", err)
		case found:
			return entry, true, nil
		}
	}
	return s.effectiveFindByName(name)
}

// storedBotEntry is the metadata of ONE stored row — the tenant and slug a
// launch resolution actually chose — read STRICTLY: a store failure or a
// bundle whose metadata will not materialize is an error, never another
// tier's entry for the same name.
//
// The strictness is the point, and it is why this is the single
// implementation rather than effectiveFindByNameForTeam's inner half. A
// caller that pairs this metadata with THAT row's bundle (resolvePipelineBot)
// cannot accept a fall-through: it would launch a fork while reading the
// origin's `enabled` and name — the divergence the chokepoint exists to
// close, only quieter for arriving through a helper. A caller that merely
// wants the best available answer (effectiveFindByNameForTeam) keeps its
// fall-through, warning above.
func (s *Server) storedBotEntry(ctx context.Context, tenantID, slug string) (botregistry.EntryWithSchema, bool, error) {
	bs, found, err := s.teamBotRow(ctx, tenantID, slug)
	if err != nil {
		return botregistry.EntryWithSchema{}, false, fmt.Errorf("bot source %s/%s: %w", tenantID, slug, err)
	}
	if !found {
		return botregistry.EntryWithSchema{}, false, nil
	}
	if entries, _ := s.materializeBotEntriesWithDiagnostics([]botsource.BotSource{bs}); len(entries) == 1 {
		return entries[0], true, nil
	}
	return botregistry.EntryWithSchema{}, false, fmt.Errorf(
		"bot source %s/%s: metadata could not be materialized — discovery describes the row with nothing (no manifest.yaml alongside more than one workflow, or a manifest this build cannot parse)", tenantID, bs.Slug)
}

// forgeBotEntry is the one catalog read both provisioning lookups share, on
// the tier the provisioned webhook's launches will resolve. The team tier is
// read STRICTLY (storedBotEntry — the same one-row read the launch resolver's
// team arm and pipelineAdmission's chokepoint admit): a store failure or a
// bundle whose metadata will not materialize is an error naming the row, so
// the caller keeps it bare and transient — a provision replay stays pending
// for a healed retry — never the tier's absence, which would send the
// approve arm the catalog-miss sentinel and consume a recoverable record.
// A genuine team-tier absence falls to the platform+baked floor
// (effectiveFindByName). The floor's platform half is a cache that serves
// its LAST-KNOWN set on a failed refresh, so a floor miss cannot tell an
// outage (or a cross-replica write not yet listed) from absence: it probes
// the platform tier live and strictly, the same way the team tier was read,
// before the miss may count as absence. Only a miss both tiers answered
// live is the catalog-miss sentinel.
func (s *Server) forgeBotEntry(ctx context.Context, teamID, botID string) (botregistry.EntryWithSchema, bool, error) {
	if teamID != "" && s.botSources != nil && strings.TrimSpace(botID) != "" {
		entry, found, err := s.storedBotEntry(ctx, teamID, botID)
		switch {
		case err != nil:
			return botregistry.EntryWithSchema{}, false, err
		case found:
			return entry, true, nil
		}
	}
	entry, found, err := s.effectiveFindByName(botID)
	if err != nil || found {
		return entry, found, err
	}
	if s.botSources != nil && strings.TrimSpace(botID) != "" {
		return s.storedBotEntry(ctx, botsource.PlatformTenantID, botID)
	}
	return botregistry.EntryWithSchema{}, false, nil
}

// effectiveFindByName returns the effective (platform-overlaid) entry for a
// bot name: an exact match first, then the NormalizeName-folded spelling
// (review_pr → review-pr), because the launcher accepts both and a run's
// persisted BotID may carry either. The hand-off lookup
// (handoffConsumersFor), the pause-notice role and the bots route all read
// through here.
func (s *Server) effectiveFindByName(name string) (botregistry.EntryWithSchema, bool, error) {
	entries, err := s.effectiveEntriesWithSchema()
	if err != nil {
		return botregistry.EntryWithSchema{}, false, err
	}
	entry, found := findEntryByName(entries, name)
	return entry, found, nil
}

// bakedFindByName is effectiveFindByName WITHOUT the platform overlay: the
// baked catalog answering for itself, workspace overlay composed as always.
//
// It is for the caller that already knows which tier served — a launch that
// resolved the baked bundle — and must not read the entry of an override
// that did not. The overlay is a 30s cache invalidated only on the replica
// that wrote, so for that window after an override is DELETED it still
// describes a bundle the live store no longer has, and effectiveFindByName
// would hand back its `enabled` and name for the baked twin now running.
// Every OTHER reader wants the effective answer and keeps it.
func (s *Server) bakedFindByName(name string) (botregistry.EntryWithSchema, bool, error) {
	entries, err := botregistry.ListWithSchema(s.botListOptions())
	if err != nil {
		return botregistry.EntryWithSchema{}, false, err
	}
	entry, found := findEntryByName(entries, name)
	return entry, found, nil
}

// botVisibleForLaunch answers whether botID is enabled to a door that
// judges visibility — the label door joins the card launch door (#2676).
// The tier that answers is the tier the launch would serve from, in launch
// precedence: a team row, then a platform row, each through its OWN live
// row's manifest (no workspace overlay there), then the baked catalog read
// FAIL-CLOSED through the overlay — a refused overlay starts nothing, the
// card door's rule. A bot no tier describes is not launchable through a
// visibility-judging door.
func (s *Server) botVisibleForLaunch(ctx context.Context, teamID, botID string) (bool, error) {
	if s.botSources != nil {
		if teamID != "" {
			entry, found, err := s.storedBotEntry(ctx, teamID, botID)
			if err != nil {
				return false, err
			}
			if found {
				return entry.Enabled, nil
			}
		}
		entry, found, err := s.storedBotEntry(ctx, botsource.PlatformTenantID, botID)
		if err != nil {
			return false, err
		}
		if found {
			return entry.Enabled, nil
		}
	}
	entry, found, err := s.bakedFindByName(botID)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return entry.Enabled, nil
}

// findEntryByName is the launcher's name match, one implementation for every
// entry set: an exact match first, then the NormalizeName-folded spelling
// (review_pr → review-pr), because the launcher accepts both and a run's
// persisted BotID may carry either.
func findEntryByName(entries []botregistry.EntryWithSchema, name string) (botregistry.EntryWithSchema, bool) {
	for _, e := range entries {
		if e.Name == name {
			return e, true
		}
	}
	// Tolerant match: normalised comparison after the exact pass.
	nn := botregistry.NormalizeName(name)
	if nn == "" {
		return botregistry.EntryWithSchema{}, false
	}
	for _, e := range entries {
		if botregistry.NormalizeName(e.Name) == nn {
			return e, true
		}
	}
	return botregistry.EntryWithSchema{}, false
}
