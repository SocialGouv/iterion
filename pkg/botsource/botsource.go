// Package botsource persists TEAM-AUTHORED bot bundles: the writable,
// tenant-scoped counterpart to the read-only catalog baked into a runner image.
//
// Why it exists. In cloud mode the bot catalog is baked into the pod image at
// a read-only path, and the studio editor's save path is filesystem-only — so
// cloud studios can view catalog bots but cannot create or edit their own. A
// BotSource moves the authority off the pod's ephemeral filesystem into a
// durable, team-scoped Mongo store (memory-backed in tests/local), exactly like
// pkg/pluginsource does for plugins — but it stores the bundle CONTENT (a
// multi-file map: main.bot + manifest.yaml + skills/*, prompts/, …) rather than
// a git binding, because the content is authored in the UI, not fetched.
//
// Editability is two-tier: baked catalog bots stay read-only; a tenant can fork
// one into the store (Origin = "forked:<catalog-id>") and then edit it, or
// author a new one from scratch.
package botsource

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
)

// MainBotFile is the required workflow entry of every bundle — mirrors
// bundle.MainBotFile so a source cannot persist a bundle the loader would reject.
const MainBotFile = bundle.MainBotFile

// PlatformTenantID is the sentinel tenant under which the DEPLOYMENT's own
// bot overrides are stored — the DB-backed form of the catalog baked into
// the server/runner images, so iterating on a native bot is one API/CLI
// call instead of an image build + rollout. Platform overrides are ordinary
// BotSource rows with TenantID = PlatformTenantID, written and read under
// store.WithTenant(ctx, PlatformTenantID): same collection, same
// validation, zero schema change — the botsource counterpart of
// secrets.PlatformTenantID. The ':' suffix keeps the literal outside the
// identity space of real team ids (mirrors the secrets sentinel family).
//
// Resolution precedence everywhere a bot id resolves: team botsource →
// platform botsource → baked catalog FS. Super-admin only: a platform
// override runs across ALL tenants, the same trust level as the image.
const PlatformTenantID = "platform:"

// Bundle size limits enforced by Validate. A BotSource is one Mongo
// document; unbounded content would silently approach the 16 MB BSON cap
// and start failing writes with an opaque driver error. The limits keep a
// row an order of magnitude below that wall and are far above every
// shipped catalog bundle (largest ≈ 700 KB).
const (
	// MaxBundleBytes caps the sum of all file paths + contents.
	MaxBundleBytes = 6 << 20 // 6 MiB
	// MaxBundleFiles caps the file-map entry count.
	MaxBundleFiles = 512
)

// MaxArchiveSkippedBytes caps what a store-bound tar.gz extraction inflates
// beyond the files it writes (ExtractLimits.MaxSkippedBytes): a skipped tree
// such as node_modules is read through, never written, and every header with
// its long-name records is charged what it inflates.
const MaxArchiveSkippedBytes = 256 << 20 // 256 MiB

// ArchiveLimits bound the extraction of an archive bound for the store
// (bundle.ExtractArchiveAt): MaxBundleBytes written, MaxBundleFiles files,
// four entries per file for the directory entries and drafts an archive
// also carries, and the store's path bounds — so an archive that expands
// past what the store accepts stops before it fills a disk. The entries
// ReadBundleDir would not read back (SkipArchivePath: node_modules, .git,
// .devbox, .iterion, __pycache__, Go tests, drafts, OS litter) are neither
// written nor counted; a tar.gz stops once it inflates more than
// MaxArchiveSkippedBytes beyond the files it writes.
var ArchiveLimits = bundle.ExtractLimits{
	MaxBytes:        MaxBundleBytes,
	MaxFiles:        MaxBundleFiles,
	MaxEntries:      4 * MaxBundleFiles,
	MaxPathSegments: bundle.MaxPathSegments,
	MaxPathBytes:    bundle.MaxPathBytes,
	Skip:            SkipArchivePath,
	MaxSkippedBytes: MaxArchiveSkippedBytes,
}

// BotSource is a team-authored bot bundle held as a file map.
type BotSource struct {
	ID       string `bson:"_id" json:"id"`
	TenantID string `bson:"tenant_id" json:"tenant_id"`
	// Slug is the bot's technical name — its identity within the team and the
	// directory it materializes into at launch. Unique per team.
	Slug string `bson:"slug" json:"slug"`
	// Files maps a bundle-relative path to its content. It always contains
	// main.bot; it may also carry manifest.yaml, skills/*.md, prompts/, etc.
	Files map[string]string `bson:"files" json:"files"`
	// Origin records provenance: "tenant" for a from-scratch bot, or
	// "forked:<catalog-id>" for a copy of a baked catalog bot.
	Origin string `bson:"origin,omitempty" json:"origin,omitempty"`

	CreatedBy string `bson:"created_by,omitempty" json:"created_by,omitempty"`
	UpdatedBy string `bson:"updated_by,omitempty" json:"updated_by,omitempty"`
	// Version increments on every successful write. It is the optimistic-
	// concurrency token: a PUT may carry an if-match version to reject a write
	// that would clobber a concurrent editor.
	Version int `bson:"version" json:"version"`

	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// Manifest decodes the bundle's manifest from the file map (manifest.yaml
// or manifest.yml), or nil when absent/undecodable — the one place the
// "which manifest file, decoded how" rule lives for stored bundles.
func (s *BotSource) Manifest() *bundle.Manifest {
	for _, f := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
		if body, ok := s.Files[f]; ok {
			if m, err := bundle.DecodeManifest([]byte(body), f); err == nil {
				return m
			}
		}
	}
	return nil
}

// Store persists bot sources. Mongo-backed in cloud, memory in tests/local.
type Store interface {
	Create(ctx context.Context, s BotSource) (BotSource, error)
	Get(ctx context.Context, id string) (BotSource, error)
	GetBySlug(ctx context.Context, tenantID, slug string) (BotSource, error)
	// GetByVersion reads a PAST version of one row by its IDENTITY — the
	// (id, version) pair a two-pass consumer (the assistant mission's
	// rewind preview and apply, #1381) pins when the preview certifies the
	// content. Keying on the row id, not the slug, keeps a
	// delete-and-recreate of the same slug from aliasing incarnations: a
	// recreated row carries a new id and can never serve a pin taken on
	// the old one. Version history is retained on Delete: a pinned version
	// outliving its row is deliberate — the preview certified that
	// content, and the apply is safe acting on exactly it.
	GetByVersion(ctx context.Context, tenantID, id string, version int) (BotSource, error)
	// GetVersionAtOrBefore reads the NEWEST snapshot of one row at or
	// below maxVersion — what a missing pin falls back to (#1517): the pin
	// certifies a lineage point, and the nearest older version keeps that
	// lineage where a newer one is a republication the receipt never saw.
	// ErrNotFound when the row carries no snapshot that old.
	GetVersionAtOrBefore(ctx context.Context, tenantID, id string, maxVersion int) (BotSource, error)
	// PurgeHistory removes every snapshot of one row, the live row
	// untouched — the sensitive-deletion act (#1517): explicit, super-admin
	// gated, audit-trailed at the route. Returns the snapshots removed.
	PurgeHistory(ctx context.Context, tenantID, id string) (int64, error)
	Update(ctx context.Context, s BotSource) (BotSource, error)
	// Delete removes one row under the SAME optimistic-concurrency guard
	// Update takes: a non-zero version is an if-match token — the version
	// the caller's read answered — and a row stored at another version is
	// ErrVersionConflict with the row intact. 0 is "no if-match", the
	// last-write-wins a caller holding no token has to get. This is the
	// only door that removes a row, so a deletion carrying a token can
	// never be served by a weaker one. Version history is retained
	// (GetByVersion above).
	Delete(ctx context.Context, id string, version int) error
	ListByTenant(ctx context.Context, tenantID string) ([]BotSource, error)
}

var (
	ErrNotFound      = errors.New("botsource: not found")
	ErrTenantMissing = errors.New("botsource: store called without tenant context")
	ErrSlugConflict  = errors.New("botsource: a bot with this slug already exists for the team")
	// ErrVersionConflict is returned when an if-match version does not match the
	// stored version — a concurrent editor wrote in between.
	ErrVersionConflict = errors.New("botsource: version conflict — the bot was modified by another write")
)

// Validate checks a source's STRUCTURE before it is persisted. It is
// deliberately pure (no filesystem, no compile) — compilability is checked at
// the route layer where the full bundle context (prompt merge) is available and
// an HTTP 400 is the right response. Errors are explicit: a malformed source
// must fail at write time, not silently break at launch.
func (s *BotSource) Validate() error {
	if s.TenantID == "" {
		return ErrTenantMissing
	}
	if err := ValidSlug(s.Slug); err != nil {
		return err
	}
	if len(s.Files) == 0 {
		return fmt.Errorf("botsource: files is empty (main.bot is required)")
	}
	if len(s.Files) > MaxBundleFiles {
		return fmt.Errorf("botsource: bundle has %d files, over the %d-file limit", len(s.Files), MaxBundleFiles)
	}
	if strings.TrimSpace(s.Files[MainBotFile]) == "" {
		return fmt.Errorf("botsource: %s is required and must not be empty", MainBotFile)
	}
	total := 0
	for key, content := range s.Files {
		if err := storePathBounds(key); err != nil {
			return err
		}
		if err := safeBundlePath(key); err != nil {
			return err
		}
		// An author document is a draft of a .bot, never one: the store
		// holds what launches, so a `.bot.yaml` pushed by name — whole
		// bundle or one file — is refused HERE, the chokepoint every write
		// path crosses, with the typed refusal every launcher shares.
		if workflowfile.IsAuthorDocument(key) {
			return bundle.AuthorDocumentError(key)
		}
		// The store carries JSON/BSON text: a non-UTF-8 file would be
		// corrupted on the encoding round trip. Enforced HERE (the one
		// chokepoint every write path crosses), not only in the friendlier
		// walkers that feed push/fork.
		if !utf8.ValidString(content) {
			return fmt.Errorf("botsource: file %q is not UTF-8 text — binary files cannot be stored in a bot source", key)
		}
		total += len(key) + len(content)
	}
	if total > MaxBundleBytes {
		return fmt.Errorf("botsource: bundle is %d bytes, over the %d-byte limit", total, MaxBundleBytes)
	}
	if body, ok := s.Files[bundle.ManifestFile]; ok {
		if _, err := bundle.DecodeManifest([]byte(body), bundle.ManifestFile); err != nil {
			return fmt.Errorf("botsource: %s: %w", bundle.ManifestFile, err)
		}
	}
	if body, ok := s.Files[bundle.ManifestFileAlt]; ok {
		if _, err := bundle.DecodeManifest([]byte(body), bundle.ManifestFileAlt); err != nil {
			return fmt.Errorf("botsource: %s: %w", bundle.ManifestFileAlt, err)
		}
	}
	return nil
}

// ValidSlug mirrors the catalog naming rule: lowercase alphanumerics plus '-'
// and '_', no path separators (the slug becomes a directory at launch).
func ValidSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("botsource: slug is required")
	}
	if len(slug) > 64 {
		return fmt.Errorf("botsource: slug %q exceeds 64 characters", slug)
	}
	for _, c := range slug {
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("botsource: slug %q must be lowercase alphanumeric, '-' or '_'", slug)
		}
	}
	return nil
}

// storePathBounds refuses a key past the store's path bounds
// (bundle.CheckPathBounds). They bind stored rows only: Validate on every
// write, MaterializeStored when a stored row is materialized. A local bundle
// or a run's source snapshot keeps safeBundlePath's rules alone.
func storePathBounds(key string) error {
	if err := bundle.CheckPathBounds(key); err != nil {
		return fmt.Errorf("botsource: file %w", err)
	}
	return nil
}

// safeBundlePath rejects any file key that could escape the bundle directory
// when materialized to disk — the anti-traversal boundary — or that names a
// file no bundle may hold. Content is untrusted operator input that becomes
// files in a run workspace, so a "../" or absolute key must never persist;
// Validate and Materialize both ask it, so a row stored before a rule is
// refused at launch too.
func safeBundlePath(key string) error {
	if key == "" {
		return fmt.Errorf("botsource: empty file path")
	}
	if strings.HasPrefix(key, "/") {
		return fmt.Errorf("botsource: file path %q must be relative", key)
	}
	if strings.ContainsAny(key, "\\") {
		return fmt.Errorf("botsource: file path %q must use '/' separators", key)
	}
	cleaned := path.Clean(key)
	if cleaned != key {
		return fmt.Errorf("botsource: file path %q is not normalized (want %q)", key, cleaned)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("botsource: file path %q escapes the bundle", key)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		// A .git tree in a materialized bundle would shadow the run
		// worktree's git state, or plant hooks and config in a nested
		// repository; case-insensitive filesystems read .GIT as .git.
		if strings.EqualFold(seg, ".git") {
			return fmt.Errorf("botsource: file path %q is not allowed (a .git segment)", key)
		}
	}
	for _, r := range key {
		// Control characters and bidi overrides make a listed name read
		// as another one.
		if r < 0x20 || r == 0x7f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return fmt.Errorf("botsource: file path %q holds a control or bidi-override character (U+%04X)", key, r)
		}
	}
	return nil
}
