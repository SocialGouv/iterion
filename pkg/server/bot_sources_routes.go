package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/canon"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Bot sources are TEAM-AUTHORED bot bundles — the writable, tenant-scoped
// counterpart to the read-only catalog baked into the runner image. They are
// what makes cloud bot editing possible: the studio editor's filesystem save
// path has no cloud target, so an edited/created bot persists here instead.
//
// Edit rights = the orthogonal config_editor capability (ADR-078) or team
// management: a bot runs in every team member's context, so authoring one is
// team automation policy, not a personal preference.
func (s *Server) registerBotSourceRoutes() {
	s.mux.Handle("GET /api/teams/{id}/bot-sources", s.requireAuth(http.HandlerFunc(s.handleListBotSources)))
	s.mux.Handle("GET /api/teams/{id}/bot-sources/{slug}", s.requireAuth(http.HandlerFunc(s.handleGetBotSource)))
	s.mux.Handle("PUT /api/teams/{id}/bot-sources/{slug}", s.requireAuth(http.HandlerFunc(s.handlePutBotSource)))
	s.mux.Handle("PUT /api/teams/{id}/bot-sources/{slug}/files/{path...}", s.requireAuth(http.HandlerFunc(s.handlePutBotSourceFile)))
	s.mux.Handle("DELETE /api/teams/{id}/bot-sources/{slug}/files/{path...}", s.requireAuth(http.HandlerFunc(s.handleDeleteBotSourceFile)))
	s.mux.Handle("DELETE /api/teams/{id}/bot-sources/{slug}", s.requireAuth(http.HandlerFunc(s.handleDeleteBotSource)))
	s.mux.Handle("POST /api/teams/{id}/bot-sources/{slug}/fork", s.requireAuth(http.HandlerFunc(s.handleForkBotSource)))
	s.mux.Handle("POST /api/teams/{id}/bot-sources/{slug}/import", s.requireAuth(http.HandlerFunc(s.handleImportBotSource)))
}

// botSourceView is what list/get returns. The metadata list omits Files so a
// team with many bots stays cheap to enumerate; get includes them.
type botSourceView struct {
	botsource.BotSource
	// Warnings are non-fatal push-time notices (e.g. provisioned-projection
	// drift for a platform override). Empty on reads.
	Warnings []string `json:"warnings,omitempty"`
	// FileSHA256 is the sha256 of each file's content as answered: what a
	// raw edit of one presents back (botSourceFilePutReq.StoredSHA256) to
	// replace exactly that text.
	FileSHA256 map[string]string `json:"file_sha256,omitempty"`
}

// viewOf is the answer for a bot source, each file's digest beside it.
func viewOf(bs botsource.BotSource, warnings ...string) botSourceView {
	v := botSourceView{BotSource: bs, Warnings: warnings}
	if len(bs.Files) > 0 {
		v.FileSHA256 = make(map[string]string, len(bs.Files))
		for path, content := range bs.Files {
			v.FileSHA256[path] = contentSHA256(content)
		}
	}
	return v
}

// botSourceCtx authorises the request and returns a tenant-scoped context.
func (s *Server) botSourceCtx(w http.ResponseWriter, r *http.Request) (teamID string, id auth.Identity, ok bool) {
	if s.botSources == nil {
		s.httpErrorFor(w, r, http.StatusNotImplemented, "bot editing is not enabled on this server")
		return "", auth.Identity{}, false
	}
	teamID = r.PathValue("id")
	id, _ = auth.FromContext(r.Context())
	if !s.canEditBots(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "bot editor, team admin, or owner required")
		return "", auth.Identity{}, false
	}
	return teamID, id, true
}

// maxBotSourceBody caps a bot-source write request body. Comfortably above
// botsource.MaxBundleBytes (JSON escaping inflates content) while keeping an
// unbounded upload from reaching the JSON decoder.
const maxBotSourceBody = 16 << 20

func (s *Server) handleListBotSources(w http.ResponseWriter, r *http.Request) {
	teamID, _, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.listBotSourcesFor(w, r, teamID)
}

func (s *Server) listBotSourcesFor(w http.ResponseWriter, r *http.Request, tenantID string) {
	list, err := s.botSources.ListByTenant(store.WithTenant(r.Context(), tenantID), tenantID)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	// Strip Files from the list payload — it is metadata only. Digest gives
	// "what exactly is deployed" a comparable answer without the content.
	// One catalog read for the whole listing: resolving what sits below each
	// row would re-discover every configured bot root for each one.
	below, shadowCheckOK := s.versionsBelow(tenantID)
	views := make([]botSourceMetaView, 0, len(list))
	for _, b := range list {
		digest := botsource.Digest(b.Files)
		bundleVersion := ""
		if m := b.Manifest(); m != nil {
			bundleVersion = strings.TrimSpace(m.Version)
		}
		shadowedVersion, shadowed := shadowsNewerVersion(below, b.Slug, bundleVersion)
		b.Files = nil
		views = append(views, botSourceMetaView{
			BotSource:           b,
			Digest:              digest,
			BundleVersion:       bundleVersion,
			ShadowedVersion:     shadowedVersion,
			ShadowsNewerVersion: shadowed,
		})
	}
	s.writeJSONFor(w, r, botSourceListView{
		BotSources:             views,
		ShadowCheckUnavailable: !shadowCheckOK,
	})
}

// botSourceListView is the listing payload. A named type, shared by the
// handler and the OpenAPI declaration, so the shape the spec promises and the
// shape the server writes cannot drift apart.
type botSourceListView struct {
	BotSources []botSourceMetaView `json:"bot_sources"`
	// ShadowCheckUnavailable reports that the catalog could not be read, so
	// every row's shadow fields are absent. An inventory that looks clean
	// because the check could not run is worse than one that admits it did
	// not run.
	ShadowCheckUnavailable bool `json:"shadow_check_unavailable,omitempty"`
}

// botSourceMetaView is one list row: the metadata plus the content digest.
//
// It also answers the question this inventory exists to answer — "what is
// actually serving?" — because an override outranks the tier below it
// forever, so a row that looks current can be holding back a newer bundle the
// deployment already has.
type botSourceMetaView struct {
	botsource.BotSource
	Digest string `json:"digest,omitempty"`
	// BundleVersion is the stored manifest's version ("" when it carries none).
	BundleVersion string `json:"bundle_version,omitempty"`
	// ShadowedVersion is what would serve for this slug WITHOUT this row —
	// the baked catalog for a platform row, the platform override (else the
	// bake) for a team one, since resolution is team → platform → baked. ""
	// when nothing else offers the slug, which shadows nothing.
	ShadowedVersion string `json:"shadowed_version,omitempty"`
	// ShadowsNewerVersion reports a stored bundle strictly older than what it
	// shadows. Omitted unless true, so a healthy inventory stays quiet. Never
	// an error: pinning an older bundle is a legitimate choice.
	ShadowsNewerVersion bool `json:"shadows_newer_version,omitempty"`
}

func (s *Server) handleGetBotSource(w http.ResponseWriter, r *http.Request) {
	teamID, _, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.getBotSourceFor(w, r, teamID, r.PathValue("slug"))
}

func (s *Server) getBotSourceFor(w http.ResponseWriter, r *http.Request, tenantID, slug string) {
	bs, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), tenantID), tenantID, slug)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	s.writeJSONFor(w, r, viewOf(bs))
}

type botSourcePutReq struct {
	Files map[string]string `json:"files"`
	// Version, when non-zero, is an if-match token: the write is rejected with
	// 409 if the stored version advanced (a concurrent editor wrote in between).
	Version int `json:"version,omitempty"`
	// ID is the bot's identity as the read that seeded this write answered
	// it (botSourceView.ID): the digest rule's cloud half. The version CAS
	// alone is a number, not a bot — a bot deleted and re-created (also at
	// version 1) would take an old client's write for its own. Required on
	// an update; a creation (no version) decides on the bot's absence and
	// carries none.
	ID string `json:"id,omitempty"`
	// StoredSHA256 is, per path, the digest of the file AS STORED AT THE
	// PINNED VERSION (botSourceView.FileSHA256): the digest rule — every
	// file this write REPLACES or OMITS (an omission deletes) must carry
	// the digest a whole read of that version issued, and a digest of other
	// bytes, or none, is a 409 naming what changed. A file kept byte for
	// byte asks nothing.
	StoredSHA256 map[string]string `json:"stored_sha256,omitempty"`
	// AllowFold is the escape hatch on the fold refusal (#1612, #1679), off
	// by default: this route takes the author's OWN bytes, so an author who
	// deliberately collapses every multi-line value of a file may say so —
	// the write then lands and the response's warnings say what folded. A
	// fold the reader cannot TELL (a stored file past the read budget) stays
	// refused either way: no hatch asks a write to proceed on a question
	// nobody could answer.
	AllowFold bool `json:"allow_fold,omitempty"`
}

// handlePutBotSource creates or replaces a bot's whole bundle. The bundle is
// compiled before it persists — a bot that does not compile is rejected at
// write time (400 with the diagnostics), never left to fail silently at launch.
func (s *Server) handlePutBotSource(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, id, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.putBotSourceFor(w, r, teamID, id.UserID, r.PathValue("slug"))
}

func (s *Server) putBotSourceFor(w http.ResponseWriter, r *http.Request, tenantID, userID, slug string) {
	slug = strings.TrimSpace(slug)
	var req botSourcePutReq
	r.Body = http.MaxBytesReader(w, r.Body, maxBotSourceBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.httpErrorFor(w, r, http.StatusRequestEntityTooLarge, "bundle body exceeds %d bytes", tooBig.Limit)
			return
		}
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	s.putBotSourceBundle(w, r, tenantID, userID, slug, req)
}

// putBotSourceBundle writes a whole bundle to the team bot store: Validate
// (UTF-8, paths, size), the aggregate DSL read admission, the fold check, the
// compile, the engine floor and the version pin. It is the one write path of
// a whole bundle, shared by the JSON PUT and the archive import. notices are
// the caller's own warnings, answered with the write's.
func (s *Server) putBotSourceBundle(w http.ResponseWriter, r *http.Request, tenantID, userID, slug string, req botSourcePutReq, notices ...string) {
	bs := botsource.BotSource{TenantID: tenantID, Slug: slug, Files: req.Files, Version: req.Version, ID: req.ID}
	if req.Version != 0 && req.ID == "" {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source %q carries no identity: an update presents the id its read answered (the bundle response's), and none came — reload the bot and redo the edit", slug)
		return
	}
	if err := bs.Validate(); err != nil {
		s.botSourceError(w, r, err)
		return
	}
	// The write compiles the bundle before it persists: a reading like the
	// editor's, taking its share of the aggregate bound (#2693).
	release, admitted := s.admitDSLRead(w, r, mapBytes(req.Files))
	if !admitted {
		return
	}
	defer release()
	// The bundle as stored, read once: every check below is asked of it,
	// and the write is pinned to its version (storeBotSource), so a write
	// that landed meanwhile makes this one a conflict rather than a write
	// over bytes nothing here read. A slug that does not exist yet is a
	// creation, decided on its absence.
	stored, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), tenantID), tenantID, slug)
	var storedBundle *botsource.BotSource
	switch {
	case err == nil:
		storedBundle = &stored
		if bs.Version == 0 {
			bs.Version = stored.Version
		}
	case errors.Is(err, botsource.ErrNotFound):
	default:
		s.botSourceError(w, r, err)
		return
	}
	// The same fold refusal as the per-file route (#1612), asked of the
	// whole bundle: this is where the studio's CLOUD save of a bot in
	// several files lands, and where a push that folds a stored value
	// would otherwise replace it with a text its author never wrote. A
	// creation has no before and no claim. The bytes are the author's own,
	// so the refusal keeps an explicit hatch (allow_fold, #1679): the write
	// then lands and each fold is a warning of the response.
	foldsNothing, foldWarnings := s.bundleFoldsNothing(w, r, storedBundle, bs.Files, req.AllowFold)
	if !foldsNothing {
		return
	}
	diags, err := s.validateBundleCompileFor(r.Context(), s.authoringFragmentsForWrite(tenantID), bs.Files, nil)
	if err != nil {
		s.botSourceFragmentError(w, r, err)
		return
	}
	if len(diags) > 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "bot does not compile: %s", strings.Join(diags, "; "))
		return
	}
	// Compiling here says nothing about the ENGINE that will evaluate it: a
	// call to a builtin the runners' evaluator lacks parses generically. The
	// manifest's `requires.iterion` is what closes that, held against the
	// deployment's actual floor (engine_floor.go) — judged on the resulting
	// state, so a push that omits the manifest does not slip past the guard
	// with the requirement it sheds.
	engineWarnings, ok := s.guardBundleEngineRequirement(w, r, bs, storedBundle)
	if !ok {
		return
	}
	warnings := append(s.platformPushWarnings(tenantID, bs), append(foldWarnings, engineWarnings...)...)
	warnings = append(warnings, notices...)
	presented := make(map[string]string, len(req.StoredSHA256))
	for path, digest := range req.StoredSHA256 {
		presented[path] = digest
	}
	s.writeBotSource(w, r, tenantID, userID, bs, presented, "", warnings...)
}

// platformPushWarnings surfaces the known gaps a platform push does NOT
// close, so the operator learns them at push time rather than from a
// silently unrouted webhook. Today: the provisioning-time CommandMap/
// BotRules projections stored on forge integrations are built from the
// manifest at PROVISION time and are not rebuilt on an override push — an
// override that changes `invocations:` routes correctly through live
// discovery but keeps the provisioned map stale until re-provisioning.
func (s *Server) platformPushWarnings(tenantID string, bs botsource.BotSource) []string {
	if !botsource.IsPlatform(tenantID) {
		return nil
	}
	m := bs.Manifest()
	if m == nil {
		return nil
	}
	// The baked manifest's invocations, which no workspace overlay decides:
	// read past one its reader refused.
	opts := s.botListOptions()
	opts.ListPastAnUnreadOverlay = true
	baked, ok, err := botregistry.FindByName(opts, bs.Slug)
	if err != nil || !ok {
		return nil // a new-slug platform bot has nothing provisioned to drift from
	}
	if reflect.DeepEqual(baked.Invocations, m.Invocations) {
		return nil
	}
	return []string{fmt.Sprintf(
		"invocations differ from the baked %q manifest: provisioned webhook CommandMap/BotRules are built at provision time and will NOT pick this up until the repo integration is re-provisioned (live command discovery does)",
		bs.Slug)}
}

// botSourceFilePutReq is the per-file write's body. A named type so the
// OpenAPI generator can declare it: the if-match token a client must present
// is part of the route's contract, and a spec that hides it hands a generated
// client last-write-wins without saying so.
type botSourceFilePutReq struct {
	Content string `json:"content"`
	// Version, when non-zero, is an if-match token: the write is rejected
	// with 409 if the stored version advanced (a concurrent editor wrote in
	// between). Omitted, the write is checked against the bundle as this
	// request reads it, and only a write landing between that read and this
	// one is a conflict.
	Version int `json:"version,omitempty"`
	// ID is the bot's identity as the read that seeded this write answered
	// it (botSourceView.ID), required with a version (the digest rule's
	// cloud half).
	ID string `json:"id,omitempty"`
	// StoredSHA256 is the sha256 of the stored text this write replaces
	// (botSourceView.FileSHA256) — the digest rule: REQUIRED for a file the
	// bundle holds, whatever the edit. The read that issued it is the
	// bundle fetch that seeded the editor (or the drawer), a whole read of
	// the file's bytes at the pinned version; an editor whose document a
	// refusal left empty was issued no digest, and its save carries none.
	// A digest of other bytes than the stored ones is a 409.
	StoredSHA256 string `json:"stored_sha256,omitempty"`
	// AllowFold is the escape hatch on the fold refusal (#1612, #1679), off
	// by default — see botSourcePutReq.AllowFold, the same hatch on the
	// whole-bundle write.
	AllowFold bool `json:"allow_fold,omitempty"`
}

// handlePutBotSourceFile writes one file into an existing bundle — the editor's
// per-file save. The whole bundle is re-validated so a bad edit to any file is
// caught, not just main.bot.
func (s *Server) handlePutBotSourceFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, id, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.putBotSourceFileFor(w, r, teamID, id.UserID, r.PathValue("slug"))
}

func (s *Server) putBotSourceFileFor(w http.ResponseWriter, r *http.Request, tenantID, userID, slug string) {
	ctx := store.WithTenant(r.Context(), tenantID)
	bs, err := s.botSources.GetBySlug(ctx, tenantID, slug)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	var body botSourceFilePutReq
	r.Body = http.MaxBytesReader(w, r.Body, maxBotSourceBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	path := strings.TrimSpace(r.PathValue("path"))
	// Clone before mutating: the store may hand out its live map (memory
	// store), and a write that Validate then REJECTS must not have already
	// poisoned the stored row — one rejected traversal key otherwise bricks
	// the bot (unwritable and unlaunchable) and races concurrent launches.
	// The bundle as read is kept beside it: the engine-floor guard judges the
	// resulting state against what the write was decided on.
	storedBundle := &botsource.BotSource{Slug: bs.Slug, Files: bs.Files}
	files := make(map[string]string, len(bs.Files)+1)
	for k, v := range bs.Files {
		files[k] = v
	}
	stored := bs.Files[path]
	files[path] = body.Content
	bs.Files = files
	// Pinned to the version read above when the client presents none:
	// every check below is asked of that version (storeBotSource).
	if body.Version != 0 {
		bs.Version = body.Version
		bs.ID = body.ID
	}
	if body.Version != 0 && body.ID == "" {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source %q carries no identity: an update presents the id its read answered (the bundle response's), and none came — reload the bot and redo the edit", slug)
		return
	}
	if err := bs.Validate(); err != nil {
		s.botSourceError(w, r, err)
		return
	}
	// This route takes file CONTENT, not a document, so it cannot ask the
	// writer whether it could have produced it. It can ask the only
	// question the two texts it holds answer: would this write put on ONE
	// line a value the stored file writes over several? That is the same
	// refusal canon.Text makes of a document (#1612), and it belongs here
	// because this is the one write a CLIENT performs — the studio's cloud
	// single-file save and the files drawer, neither of which goes through
	// a save path of ours. The bytes are the author's own, so the refusal
	// has an explicit hatch (allow_fold, #1679): an author who collapses a
	// value on purpose says so, and the write lands carrying the fold in
	// its warnings rather than being refused.
	var foldWarnings []string
	if workflowfile.IsWorkflowFile(path) {
		line, size, folds, err := canon.Folds(path, stored, body.Content)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%s cannot be written: %v", path, err)
			return
		}
		if folds {
			if !body.AllowFold {
				s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%s cannot be written: the value at line %d is written over several lines and this write would fold it onto one, as a single line of %d characters (#1612). Push the file with that value over its lines, as its author wrote it — or repeat the write with allow_fold set when the collapse is deliberate", path, line, size)
				return
			}
			foldWarnings = append(foldWarnings, foldAllowedWarning(path, line, size))
		}
	}
	// The file put is what is checked: a companion workflow through its
	// own unit, a fragment through every workflow that may import it. That
	// compile reads the WHOLE bundle, so the aggregate bound (#2693) weighs
	// the bundle, not the file.
	release, admitted := s.admitDSLRead(w, r, mapBytes(bs.Files))
	if !admitted {
		return
	}
	defer release()
	diags, err := s.validateBundleCompileFor(r.Context(), s.authoringFragmentsForWrite(tenantID), bs.Files, []string{path})
	if err != nil {
		s.botSourceFragmentError(w, r, err)
		return
	}
	if len(diags) > 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "bot does not compile: %s", strings.Join(diags, "; "))
		return
	}
	// Same guard as the whole-bundle push: an edit to manifest.yaml alone can
	// introduce (or raise) the requirement, and this path persists it too —
	// judged on the resulting state, the bundle as this write read it beside.
	engineWarnings, ok := s.guardBundleEngineRequirement(w, r, bs, storedBundle)
	if !ok {
		return
	}
	var presented map[string]string
	if body.StoredSHA256 != "" {
		presented = map[string]string{path: body.StoredSHA256}
	}
	s.writeBotSource(w, r, tenantID, userID, bs, presented, "", append(engineWarnings, foldWarnings...)...)
}

func (s *Server) handleDeleteBotSourceFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, id, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.deleteBotSourceFileFor(w, r, teamID, id.UserID, r.PathValue("slug"))
}

func (s *Server) deleteBotSourceFileFor(w http.ResponseWriter, r *http.Request, tenantID, userID, slug string) {
	ctx := store.WithTenant(r.Context(), tenantID)
	bs, err := s.botSources.GetBySlug(ctx, tenantID, slug)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	path := strings.TrimSpace(r.PathValue("path"))
	if path == botsource.MainBotFile {
		s.httpErrorFor(w, r, http.StatusBadRequest, "cannot delete %s (the bundle entry)", botsource.MainBotFile)
		return
	}
	// The if-match token, the same one the file put takes in its body. It
	// rides the query here because a DELETE carries no body of its own and
	// one is not reliably forwarded. Absent = last-write-wins, which is what
	// a caller holding no token gets; malformed is refused rather than read
	// as absent, or a typo would silently buy the weaker guarantee.
	version, ok := s.parseIfMatchVersion(w, r)
	if !ok {
		return
	}
	// The bot's identity, the same echo the PUTs present in their bodies: a
	// delete pinned to a version names the bot that read answered, and a bot
	// deleted and re-created (a new id, the version free again) takes no old
	// client's delete (#2678's second sequence). Required when a version is
	// presented; presented WITHOUT one, the id is still honored — the
	// identity guard judges it, and the freshest version is deleted; absent
	// entirely, the delete stays last-write-wins. It rides the
	// query as the version does; the store write carries it, so the
	// identity guard judges the PRESENTED id against its own fresh read —
	// a re-creation between this route's read and the store write is a 409.
	botID, ok := s.parseIfMatchBotID(w, r)
	if !ok {
		return
	}
	if version != 0 && botID == "" {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source %q carries no identity: a delete pinned to a version presents the id its read answered (the bundle response's), and none came — reload the bot and redo the edit", slug)
		return
	}
	if botID != "" {
		bs.ID = botID
	}
	// Clone before mutating — same aliasing hazard as the file put above. The
	// bundle as read is kept beside it: the engine-floor guard judges the
	// resulting state against what the write was decided on.
	storedBundle := &botsource.BotSource{Slug: bs.Slug, Files: bs.Files}
	files := make(map[string]string, len(bs.Files))
	for k, v := range bs.Files {
		if k != path {
			files[k] = v
		}
	}
	// A delete mutates the bundle as a put does, and is held to the same
	// two guards, scoped to what it changes: a diagnostic the bundle drew
	// WITH the file is not this delete's (a bundle that never compiled can
	// still shed a file), one it draws only without the file is — a
	// fragment an import reaches is load-bearing at parse time. And its
	// manifest still declares the floor its sources need.
	// A resolution FAILURE is scoped the same way, and that matters for one
	// delete above all: the way out of a bundle whose declared dependency
	// shadows a file it ships is to delete that file. A gate that refused on
	// the BEFORE reading would wedge the author inside the state the delete
	// repairs.
	fragments := s.authoringFragmentsForWrite(tenantID)
	before, beforeErr := s.validateBundleCompileFor(r.Context(), fragments, bs.Files, []string{path})
	bs.Files = files
	// Pinned to the version read above when the client presents none.
	if version != 0 {
		bs.Version = version
	}
	if err := bs.Validate(); err != nil {
		s.botSourceError(w, r, err)
		return
	}
	after, afterErr := s.validateBundleCompileFor(r.Context(), fragments, bs.Files, []string{path})
	if fragmentFailureIntroduced(beforeErr, afterErr) {
		// The delete itself made the declarations unresolvable — removing
		// the bundle's record of what an install materialized, say, which
		// turns its own fragment into the shadow the launch refuses.
		s.botSourceFragmentError(w, r, afterErr)
		return
	}
	if fresh := newDiagnostics(before, after); len(fresh) > 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "bot no longer compiles without %s: %s", path, strings.Join(fresh, "; "))
		return
	}
	engineWarnings, ok := s.guardBundleEngineRequirement(w, r, bs, storedBundle)
	if !ok {
		return
	}
	// The file is removed by name: a knowing removal, which no reading of
	// it decided (storeBotSource). The presented id rides bs.ID: the store
	// write's identity guard judges it against its own re-read.
	s.writeBotSource(w, r, tenantID, userID, bs, nil, path, engineWarnings...)
}

// writeBotSource persists a create-or-update: an existing slug updates in place
// (preserving the id), a new slug creates. warnings ride the response so a
// push learns its known gaps immediately (see platformPushWarnings).
// presented and removedByName are storeBotSource's.
func (s *Server) writeBotSource(w http.ResponseWriter, r *http.Request, tenantID, userID string, bs botsource.BotSource, presented map[string]string, removedByName string, warnings ...string) {
	out, created, err := s.storeBotSource(r.Context(), tenantID, userID, bs, presented, removedByName)
	if err != nil {
		var deleted botSourceDeletedError
		switch {
		case s.writeStoredFileRefusal(w, r, err):
		case errors.As(err, &deleted):
			// 404 and not the version conflict: the bot was DELETED, not
			// written by someone else, and a client told "another editor
			// wrote to it, reload to see" would offer a reload that cannot
			// succeed.
			s.httpErrorFor(w, r, http.StatusNotFound, "%v", err)
		default:
			s.botSourceError(w, r, err)
		}
		return
	}
	if created {
		s.auditBotSource(r, tenantID, "created", out)
	} else {
		s.auditBotSource(r, tenantID, "updated", out)
	}
	s.writeJSONFor(w, r, viewOf(out, warnings...))
}

// botSourceDeletedError is a write pinned to a version of a bot source that
// no longer exists.
type botSourceDeletedError struct {
	slug    string
	version int
}

func (e botSourceDeletedError) Error() string {
	return fmt.Sprintf("bot source %q no longer exists: it was deleted since you read version %d", e.slug, e.version)
}

// storeBotSource is the one write of a bot source's files to the store, and
// with checkStoredFile the cloud twin of the authoring lock's: the write is
// pinned to the version it was decided on (bs.Version — every update
// presents one; 0 is a creation, decided on the bot's absence), and each
// workflow file it REPLACES or REMOVES is held, as stored at that version,
// to what the reader reads of it (checkStoredBotFiles): one the server's
// reader refuses as stored — alone, or as a file the stored load of a unit
// reaching it did not read, the read budget its files share run out in it
// or before it — is written over only by a raw edit presenting its digest
// (presented, by path), and dropped only by name:
// removedByName, the file a per-file DELETE names ("" for none), is a
// removal no reading decided. A version that moved is the
// store's conflict (ErrVersionConflict, 409), checked here before the files
// are, so no file is judged at a version the write would not land on; a bot
// created since its absence was read is a 409 too. created reports a
// creation.
func (s *Server) storeBotSource(ctx context.Context, tenantID, userID string, bs botsource.BotSource, presented map[string]string, removedByName string) (out botsource.BotSource, created bool, err error) {
	ctx = store.WithTenant(ctx, tenantID)
	existing, err := s.botSources.GetBySlug(ctx, tenantID, bs.Slug)
	switch {
	case err == nil:
		if bs.Version == 0 {
			return botsource.BotSource{}, false, &storedFileRefusal{http.StatusConflict, fmt.Sprintf("bot source %q already exists: it was created since this write was decided on its absence — reload it and redo the edit", bs.Slug)}
		}
		if bs.ID == "" {
			return botsource.BotSource{}, false, &storedFileRefusal{http.StatusConflict, fmt.Sprintf("bot source %q carries no identity: an update presents the id its read answered, and none came — reload the bot and redo the edit", bs.Slug)}
		}
		if bs.ID != existing.ID {
			return botsource.BotSource{}, false, &storedFileRefusal{http.StatusConflict, fmt.Sprintf("bot source %q is not the bot this write read: the bot was deleted and re-created (a new id), and a write pinned to the old one replaces a bot nobody read — reload it and redo the edit", bs.Slug)}
		}
		if bs.Version != existing.Version {
			return botsource.BotSource{}, false, botsource.ErrVersionConflict
		}
		// Stored at the version the write is pinned to, which is the
		// version every check of this write was asked of.
		if err := checkStoredBotFiles(existing.Files, bs.Files, presented, removedByName); err != nil {
			return botsource.BotSource{}, false, err
		}
		bs.ID = existing.ID
		bs.UpdatedBy = userID
		out, err = s.botSources.Update(ctx, bs)
		return out, false, err
	case errors.Is(err, botsource.ErrNotFound):
		// An if-match token names a row the caller READ. Falling through to
		// a create here would drop it and resurrect the bundle from that
		// caller's snapshot — the bot was deleted between that read and this
		// one, and the token is exactly what says so.
		if bs.Version != 0 {
			return botsource.BotSource{}, false, botSourceDeletedError{bs.Slug, bs.Version}
		}
		bs.CreatedBy = userID
		out, err = s.botSources.Create(ctx, bs)
		return out, true, err
	default:
		return botsource.BotSource{}, false, err
	}
}

func (s *Server) handleDeleteBotSource(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, _, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.deleteBotSourceFor(w, r, teamID, r.PathValue("slug"))
}

func (s *Server) deleteBotSourceFor(w http.ResponseWriter, r *http.Request, tenantID, slug string) {
	ctx := store.WithTenant(r.Context(), tenantID)
	bs, err := s.botSources.GetBySlug(ctx, tenantID, slug)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	// The if-match token and the identity the per-file DELETE beside this one
	// takes, on the same query tokens and the same contract: removing a WHOLE
	// bot is the heaviest write of the family, so it is held to no less than
	// the removal of one of its files. Absent = last-write-wins, which is
	// what a caller holding no token gets; malformed is refused rather than
	// read as absent (parseIfMatchVersion).
	version, ok := s.parseIfMatchVersion(w, r)
	if !ok {
		return
	}
	// The bot's identity as the caller's read answered it. Required when a
	// version is presented — a version alone cannot tell one incarnation of
	// a slug from another, since a bot deleted and re-created is v1 again
	// (#2678's second sequence), so a stale client's delete would land on the
	// NEW bot. Judged against the id this route's read resolved: a
	// re-creation between the caller's read and this one is a 409 naming it,
	// never a deletion of a bot the caller never saw. The store's own
	// (id, version) filter then holds the removal to the row this id names.
	botID, ok := s.parseIfMatchBotID(w, r)
	if !ok {
		return
	}
	if version != 0 && botID == "" {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source %q carries no identity: a delete pinned to a version presents the id its read answered (the bundle response's), and none came — reload the bot and redo the delete", slug)
		return
	}
	if botID != "" && botID != bs.ID {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source %q is no longer the bot this delete was decided on: it was deleted and re-created since — reload the bot and redo the delete", slug)
		return
	}
	if err := s.botSources.Delete(ctx, bs.ID, version); err != nil {
		s.botSourceError(w, r, err)
		return
	}
	s.auditBotSource(r, tenantID, "deleted", bs)
	s.writeJSONFor(w, r, map[string]any{"deleted": true})
}

// auditBotSource records a bot-source mutation. Platform-tenant mutations are
// deployment-wide code changes and land on the PLATFORM audit log with the
// content digest — the provenance record for "what exactly is deployed";
// team-scoped mutations land on the team's log.
func (s *Server) auditBotSource(r *http.Request, tenantID, action string, bs botsource.BotSource) {
	meta := map[string]any{
		"slug":    bs.Slug,
		"version": bs.Version,
		"digest":  botsource.Digest(bs.Files),
	}
	if botsource.IsPlatform(tenantID) {
		// The mutating replica reads its own write immediately; the others
		// converge within the entry cache's TTL.
		s.invalidatePlatformBots()
		s.auditPlatform(r, "", "platform.bot."+action, "bot_source", bs.Slug, meta)
		return
	}
	s.auditTenant(r, tenantID, "bot_source."+action, "bot_source", bs.Slug, meta)
}

type botSourceForkReq struct {
	// From is the catalog bot id to fork (e.g. "feature-dev").
	From string `json:"from"`
}

// handleForkBotSource copies a read-only baked catalog bot into the team store
// under the request slug, so the team can then edit it. The whole bundle is
// copied — main.bot, manifest, skills/, prompts/, … — not just main.bot.
func (s *Server) handleForkBotSource(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, id, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	s.forkBotSourceFor(w, r, teamID, id.UserID, r.PathValue("slug"))
}

func (s *Server) forkBotSourceFor(w http.ResponseWriter, r *http.Request, tenantID, userID, slug string) {
	slug = strings.TrimSpace(slug)
	var req botSourceForkReq
	// The body is one {"from": "<slug>"} — cap it; a bare Decode buffers
	// whatever a caller streams.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	files, resolvedID, err := s.catalogBundleFiles(req.From)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	if files == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "catalog bot %q not found", req.From)
		return
	}
	bs := botsource.BotSource{
		TenantID:  tenantID,
		Slug:      slug,
		Files:     files,
		Origin:    "forked:" + resolvedID,
		CreatedBy: userID,
	}
	if err := bs.Validate(); err != nil {
		s.botSourceError(w, r, err)
		return
	}
	out, err := s.botSources.Create(store.WithTenant(r.Context(), tenantID), bs)
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	s.auditBotSource(r, tenantID, "forked", out)
	s.writeJSONFor(w, r, viewOf(out))
}

// catalogBundleFiles reads a baked catalog bot's COMPLETE bundle tree off the
// pod filesystem into a files map (the fork source) — every file, including
// root runtime files like devbox.json/devbox.lock, not just the layout dirs
// (an earlier version copied LayoutDirs only, silently dropping the bot's
// pinned toolchain). Returns (nil, "", nil) when the bot id does not resolve;
// an explicit error when the bundle contains a file the store cannot carry
// (non-UTF-8 — botsource.ReadBundleDir is the one shared definition of
// "what a bundle dir contains", also used by the CLI push).
func (s *Server) catalogBundleFiles(botID string) (map[string]string, string, error) {
	botID = strings.TrimSpace(botID)
	if botID == "" {
		return nil, "", nil
	}
	mainPath, err := botregistry.ResolveBotPath(botID, s.effectivePaths())
	if err != nil {
		return nil, "", nil //nolint:nilerr // unresolvable id = not found, not an error
	}
	if filepath.Base(mainPath) != botsource.MainBotFile {
		// A loose <name>.bot has no bundle dir of its own — walking its
		// PARENT would sweep in every sibling bot. Fork just its source.
		body, rerr := os.ReadFile(mainPath)
		if rerr != nil {
			return nil, "", fmt.Errorf("read catalog bot %q: %w", botID, rerr)
		}
		return map[string]string{botsource.MainBotFile: string(body)}, botID, nil
	}
	files, err := botsource.ReadBundleDir(filepath.Dir(mainPath), botsource.StoreReadLimits)
	if err != nil {
		return nil, "", fmt.Errorf("read catalog bundle %q: %w", botID, err)
	}
	if strings.TrimSpace(files[botsource.MainBotFile]) == "" {
		return nil, "", nil
	}
	return files, botID, nil
}

// validateBundleCompileSelected compiles main.bot plus every explicitly
// modified companion .bot, resolving NOTHING: a bundle whose declared
// dependencies.fragments are not materialized is refused, with the
// dependency named. It is the gate for the planes that have no tier to
// resolve through — a LOCAL authoring target, whose working tree
// materializes the dependency itself — and the shape every test of the
// compile rule itself exercises. Every plane that HAS the team resolves
// first: validateBundleCompileFor, which the bot-source routes and the
// assistant's cloud target go through.
func validateBundleCompileSelected(files map[string]string, modified []string) []string {
	diags, _ := compileBundleSelected(files, modified, declaredFragments(files, ""))
	return diags
}

// validateBundleCompileFor is validateBundleCompileSelected with ADR-145's
// resolution in front of it (#2865): a bundle may DECLARE a shared fragment
// instead of shipping it, and the gate that refuses the import such a
// declaration exists for refuses a bundle the launch resolves and runs. The
// compile rule stays in one place (compileBundleSelected); what this adds is
// the lazy resolution, which costs nothing until a compile has actually
// missed a declared path.
//
// A dependency no tier serves is still refused, by the compile's own
// diagnostic — recompiled so the refusal carries what the resolution of that
// entry found, rather than a working tree the server has not got.
//
// It answers (diags, err): a resolution that FAILED is not a verdict about
// the bundle's compilability, and flattening it into the diagnostic slice
// cost the caller the one thing it has to tell apart — a tier blip to retry
// from a declaration to change.
func (s *Server) validateBundleCompileFor(ctx context.Context, a authoringFragments, files map[string]string, modified []string) ([]string, error) {
	fd := a.declaredFragments(files)
	diags, missed := compileBundleSelected(files, modified, fd)
	// Always asked, and cheap when nothing missed: the resolution also
	// holds the launch's no-shadow verdict, which is about the entries a
	// miss cannot report, and reads no tier until a miss triggers one.
	res, err := a.resolve(ctx, files, fd, missed)
	if err != nil {
		// Explicit, and NOT folded into the diagnostics: a tier that did
		// not answer is not "the bundle does not compile" and is not
		// silence either, and a shadow is the bundle's own declaration
		// against its own files. The routes answer each as itself.
		return nil, err
	}
	if !res.resolved {
		return diags, nil
	}
	// The first pass's diagnostics are discarded whole: they were drawn
	// before the dependencies were placed, and before the resolution knew
	// why the rest are missing, so answering them would send a cloud author
	// to the working tree remedy this plane cannot offer.
	resolved, _ := compileBundleSelected(res.files, modified, res.deps)
	return resolved, nil
}

// fragmentFailureIntroduced answers whether the resolution failure a mutated
// bundle draws is one the MUTATION introduced — the scope rule the per-file
// routes hold over the compile, held over the resolution too: a failure the
// bundle already drew is not this edit's, and the way out of a bundle whose
// declared dependency shadows a file it ships is to DELETE that file.
//
// The comparison reads the violating PATHS a refusal carries, never its
// sentence: a no-shadow refusal met every declared entry, so a verdict read
// off one message reads the walk order instead of the states, and a delete
// that removed one of two shadows is refused while the same delete on the
// other file is taken.
func fragmentFailureIntroduced(before, after error) bool {
	if after == nil {
		return false
	}
	if before == nil {
		return true
	}
	var afterShadow fragmentShadowRefusal
	if !errors.As(after, &afterShadow) {
		// Neither reading resolved, and not over the bundle's own files:
		// the same tier is down for both readings, which is no verdict
		// about this edit. A tier that fell over only AFTER the edit is
		// still the same tier, and the edit did not push it.
		return false
	}
	var beforeShadow fragmentShadowRefusal
	if !errors.As(before, &beforeShadow) {
		// The before reading failed at a tier, which happens AFTER the
		// no-shadow verdict: there was no shadow then, so this one is the
		// edit's.
		return true
	}
	return !beforeShadow.covers(afterShadow.rels)
}

// botSourceFragmentError answers a failure of a write gate's OWN resolution
// of a declared shared fragment: transient when a tier did not answer (503,
// retry — a store blip must not read as a permanent refusal and retire a
// bundle that resolves), the bundle's own declaration against its own files
// otherwise (400, the sentence as its own, never dressed as "bot does not
// compile"). It is the write plane's half of unitRequestError's rule, so one
// class is answered one way on both planes.
func (s *Server) botSourceFragmentError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errBotSnapshotResolve) {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "%v", err)
		return
	}
	s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
}

// compileBundleSelected is the compile rule: materialize the bundle to a temp
// dir and run the same parse → merge-bundle-prompts → compile path as
// `iterion validate`, returning the SeverityError diagnostics (empty =
// compiles) and the declared dependencies.fragments entries the loads MISSED
// — what a resolution is triggered by, and nothing else reads. This is the
// compilability oracle the pure structural botsource.Validate deliberately
// leaves to the route, where the full bundle context is available.
func compileBundleSelected(files map[string]string, modified []string, fd fragmentDependencies) ([]string, map[string]bundle.FragmentDependency) {
	dir, err := os.MkdirTemp("", "botsource-validate-*")
	if err != nil {
		return []string{"internal: " + err.Error()}, nil
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if err := botsource.Materialize(dir, files); err != nil {
		return []string{err.Error()}, nil
	}

	var diags []string
	var missed map[string]bundle.FragmentDependency
	paths := []string{botsource.MainBotFile}
	seen := map[string]bool{botsource.MainBotFile: true}
	add := func(rel string) {
		// A path the bundle no longer holds — the file a delete removed —
		// is not a workflow to compile.
		if _, held := files[rel]; seen[rel] || !held {
			return
		}
		seen[rel] = true
		paths = append(paths, rel)
	}
	for _, rel := range modified {
		rel = filepath.ToSlash(filepath.Clean(rel))
		if !strings.HasSuffix(strings.ToLower(rel), ".bot") {
			continue
		}
		if strings.HasPrefix(rel, unit.FragmentDir+"/") {
			// A fragment is validated through the workflows that import it,
			// and any workflow of the bundle may: every one of them is
			// recompiled, or a fragment only a sibling imports is checked
			// by nobody.
			for name := range files {
				if !strings.Contains(name, "/") && strings.HasSuffix(strings.ToLower(name), ".bot") {
					add(name)
				}
			}
			continue
		}
		add(rel)
	}
	sort.Strings(paths[1:])
	b, _ := bundle.OpenDir(dir)
	for _, rel := range paths {
		// A fragment under lib/ holds no workflow by design: it is validated
		// through the main that imports it.
		if strings.HasPrefix(rel, unit.FragmentDir+"/") {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(rel))
		// The workflow's unit: the file and the fragments its imports reach.
		u, err := unit.LoadDir(path)
		if err != nil {
			// Past the read budget its files share: refused with the
			// refusal, named as the bundle holds the file.
			diags = append(diags, rel+": "+strings.ReplaceAll(err.Error(), dir+string(os.PathSeparator), ""))
			continue
		}
		for _, d := range u.Diagnostics {
			if d.Severity == parser.SeverityError {
				// The unit was read from a temporary directory the editor
				// never sees: a diagnostic names the file as the bundle holds it.
				msg := rel + ": " + strings.ReplaceAll(d.Error(), dir+string(os.PathSeparator), "")
				// Each workflow is loaded ROOTED BESIDE ITSELF, so its rels
				// are read in its own frame, never the bundle's.
				if dep, depRel, ok := fd.asDiskLoadOf(rel).miss(d); ok {
					msg += " — " + fd.note(depRel, dep)
					if missed == nil {
						missed = make(map[string]bundle.FragmentDependency, len(fd.declared))
					}
					missed[depRel] = dep
				}
				diags = append(diags, msg)
			}
		}
		if u.Merged == nil || len(u.Merged.Workflows) == 0 {
			diags = append(diags, rel+": no workflow found")
			continue
		}
		if b != nil {
			_ = runview.MergeBundlePrompts(u.Merged, b)
		}
		cr := ir.Compile(u.Merged)
		for _, d := range cr.Diagnostics {
			if d.Severity == ir.SeverityError {
				diags = append(diags, rel+": "+d.Error())
			}
		}
	}
	return diags, missed
}

// newDiagnostics is what after reports that before did not.
func newDiagnostics(before, after []string) []string {
	known := make(map[string]bool, len(before))
	for _, d := range before {
		known[d] = true
	}
	var fresh []string
	for _, d := range after {
		if !known[d] {
			fresh = append(fresh, d)
		}
	}
	return fresh
}

// parseIfMatchVersion reads the `version` query token a bodyless bot-source
// write presents. Absent is 0, which both store twins read as "no if-match"
// — last-write-wins, the behaviour a caller with no token has to get. A
// token that is not a positive integer is REFUSED: read as absent it would
// hand a caller that asked for the check the one that does not check, and
// the client could not tell the two apart.
func (s *Server) parseIfMatchVersion(w http.ResponseWriter, r *http.Request) (int, bool) {
	// Presence, not emptiness: `Get` cannot tell an ABSENT key from one
	// present and empty, and `?version=` is what `?version=${token ?? ""}`
	// produces. Read as absent it hands a caller that asked for the check
	// the one that does not check — the very thing the refusal below exists
	// to prevent.
	q := r.URL.Query()
	if !q.Has("version") {
		return 0, true
	}
	raw := strings.TrimSpace(q.Get("version"))
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "version must be a positive integer, got %q", raw)
		return 0, false
	}
	return v, true
}

// parseIfMatchBotID reads the `bot_id` token a bodyless bot-source write
// presents beside its version: the bot's identity as the caller's read
// answered it. An ABSENT key is "", which both delete doors read as "no
// identity presented" — last-write-wins on the identity, the behaviour a
// caller holding no id has to get.
//
// PRESENT AND EMPTY is refused, for the reason parseIfMatchVersion refuses a
// malformed version: `?bot_id=` is what `?bot_id=${id ?? ""}` produces, and
// `Get` cannot tell it from an absent key. Read as absent it would hand a
// caller that asked for the identity check the one that does not check, with
// no way to tell the two apart.
func (s *Server) parseIfMatchBotID(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query()
	if !q.Has("bot_id") {
		return "", true
	}
	raw := strings.TrimSpace(q.Get("bot_id"))
	if raw == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "bot_id must name the bot the caller's read answered, got %q", q.Get("bot_id"))
		return "", false
	}
	return raw, true
}

// botSourceError maps store errors to actionable status codes.
func (s *Server) botSourceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, botsource.ErrNotFound):
		s.httpErrorFor(w, r, http.StatusNotFound, "bot source not found")
	case errors.Is(err, botsource.ErrSlugConflict):
		s.httpErrorFor(w, r, http.StatusConflict, "a bot with this slug already exists for the team")
	case errors.Is(err, botsource.ErrVersionConflict):
		s.httpErrorFor(w, r, http.StatusConflict, "%v", err)
	case errors.Is(err, botsource.ErrTenantMissing):
		s.httpErrorFor(w, r, http.StatusForbidden, "%v", err)
	case errors.Is(err, bundle.ErrAuthorDocument):
		s.httpErrorCode(w, r, http.StatusBadRequest, "author_document", "%v", err)
	default:
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
	}
}

// bundleFoldsNothing reports whether a whole-bundle write leaves every
// stored workflow's multi-line values over their lines, answering the
// refusal itself when it does not. stored is the bundle as the write read
// it; nil — nothing stored — is a creation, which folds nothing. With
// allowFold the refusal lifts (#1679): each fold is returned as a warning
// instead, so the write lands saying what it collapsed.
func (s *Server) bundleFoldsNothing(w http.ResponseWriter, r *http.Request, stored *botsource.BotSource, files map[string]string, allowFold bool) (bool, []string) {
	if stored == nil {
		return true, nil
	}
	var warnings []string
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths) // a stable name in the refusal, whatever the map order
	for _, path := range paths {
		if !workflowfile.IsWorkflowFile(path) {
			continue
		}
		line, size, folds, err := canon.Folds(path, stored.Files[path], files[path])
		if err != nil {
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%s cannot be written: %v", path, err)
			return false, nil
		}
		if folds {
			if !allowFold {
				s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%s cannot be written: the value at line %d is written over several lines and this write would fold it onto one, as a single line of %d characters (#1612). Push the file with that value over its lines, as its author wrote it — or repeat the write with allow_fold set when the collapse is deliberate", path, line, size)
				return false, nil
			}
			warnings = append(warnings, foldAllowedWarning(path, line, size))
		}
	}
	return true, warnings
}

// foldAllowedWarning is what a client-authored write says when allow_fold
// let it collapse a value: the file, the line the stored text wrote it on,
// and the line length it now has — the refusal's facts, carried by the write
// that was allowed to make them true.
func foldAllowedWarning(path string, line, size int) string {
	return fmt.Sprintf("%s: the value at line %d was written over several lines and this write folded it onto one, as a single line of %d characters (#1612) — allowed because the write named allow_fold", path, line, size)
}
