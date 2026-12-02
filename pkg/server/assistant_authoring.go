package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/internal/envtrust"
	"github.com/SocialGouv/iterion/internal/httpx"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
	"github.com/SocialGouv/iterion/pkg/store"
)

const botSourceEditorScheme = "botsource://"

type authoringSnapshotRequest struct {
	EditorPath string `json:"editor_path"`
}

type authoringFileSnapshot struct {
	Scope              string `json:"scope"`
	Path               string `json:"path"`
	Size               int    `json:"size"`
	SHA256             string `json:"sha256,omitempty"`
	Available          bool   `json:"available"`
	Readable           bool   `json:"readable"`
	GitCommittable     bool   `json:"git_committable"`
	IsManifestDeclared bool   `json:"is_manifest_declared"`
	Reason             string `json:"reason,omitempty"`
}

type authoringSnapshotResponse struct {
	EditorPath string                  `json:"editor_path"`
	Version    int                     `json:"version,omitempty"`
	Files      []authoringFileSnapshot `json:"files"`
	// ActiveFile is the host-attested bundle-relative identity of the editor
	// file when that exact file is in the bounded replacement perimeter. It
	// deliberately carries no absolute workspace path.
	ActiveFile *authoringActiveFile `json:"active_file,omitempty"`
}

type authoringActiveFile struct {
	Scope string `json:"scope"`
	Path  string `json:"path"`
}

type authoringReplacement struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

type authoringCreate struct {
	Content string `json:"content"`
}

type authoringFileChange struct {
	Scope          string                 `json:"scope"`
	Path           string                 `json:"path"`
	ExpectedSHA256 string                 `json:"expected_sha256,omitempty"`
	Replacements   []authoringReplacement `json:"replacements,omitempty"`
	Create         *authoringCreate       `json:"create,omitempty"`
}

type authoringChangeRequest struct {
	EditorPath string                `json:"editor_path"`
	Version    int                   `json:"version,omitempty"`
	Changes    []authoringFileChange `json:"changes"`
}

type authoringPreviewFile struct {
	Scope     string `json:"scope"`
	Path      string `json:"path"`
	Operation string `json:"operation"`
	Before    string `json:"before"`
	After     string `json:"after"`
	// readWhole says Before was read whole by the strict reader in this
	// request (a unit load that was not cut short), and presented is the
	// digest of Before a raw edit presents (the assistant's expected_sha256):
	// what prepareAuthoringLocal hands checkStoredFile beside the bytes it
	// reads under the lock.
	readWhole bool
	presented string
}

type authoringChangeResponse struct {
	Files      []authoringPreviewFile    `json:"files"`
	Version    int                       `json:"version,omitempty"`
	Saved      bool                      `json:"saved"`
	Validation authoringValidationResult `json:"validation"`
	Recovery   []authoringRecovery       `json:"recovery,omitempty"`
	// Warnings is what a saved commit passed with: the engine-floor guard's
	// warnings, exactly as a push route returns them.
	Warnings []string `json:"warnings,omitempty"`
}

type authoringValidationCheck struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type authoringValidationResult struct {
	Checks          []authoringValidationCheck `json:"checks"`
	BehavioralTests string                     `json:"behavioral_tests"`
}

type authoringValidationFailure struct {
	Code    string
	Message string
}

func (e authoringValidationFailure) Error() string { return e.Message }

// authoringGitCommitRequest is intentionally not a general Git API. The
// browser derives every file's scope and expected hash from a current,
// host-attested authoring snapshot; the model can only select a subset of that
// declared perimeter and supply a bounded message.
type authoringGitCommitRequest struct {
	EditorPath string                   `json:"editor_path"`
	Files      []authoringGitCommitFile `json:"files"`
	Message    string                   `json:"message"`
}

type authoringGitCommitFile struct {
	Scope          string `json:"scope"`
	Path           string `json:"path"`
	ExpectedSHA256 string `json:"expected_sha256"`
}

type authoringGitCommitResponse struct {
	Commit string   `json:"commit"`
	Files  []string `json:"files"`
}

type authoringGitPublishRequest struct {
	EditorPath string `json:"editor_path"`
	Commit     string `json:"commit"`
	Branch     string `json:"branch"`
}

type authoringGitPublishResponse struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"`
}

type authoringTarget struct {
	// s is the server a CLOUD target's gate resolves through: the
	// assistant's own authoring plane is a write gate like the bot-source
	// routes, so a bundle that declares `dependencies.fragments` is held to
	// the same rule there (validateBundleCompileFor). It is nil for a local
	// target, which resolves nothing — a working tree's own `iterion bots
	// sync` materializes the dependency.
	s          *Server
	editorPath string
	// activeBundlePath is the normalized bundle-relative location of the
	// editor file. It is empty for a workspace file or an authoring bootstrap.
	activeBundlePath string
	manifest         *bundle.Manifest
	// bootstrapManifest is set only for a local bundle whose valid manifest
	// declares no authoring perimeter yet. It grants a single, deliberately
	// narrow first change: let the assistant propose the manifest that defines
	// its future companion-file perimeter. Once that manifest declares even one
	// editable file, normal explicit-scope rules take over on the next capture.
	bootstrapManifest string
	bundleDir         string
	workDir           string
	readOnlyRoot      string
	teamID            string
	slug              string
	version           int
	// id is the bot's identity as this snapshot read it (the digest rule's
	// cloud half): a bot deleted and re-created under the same slug at the
	// same version is not the bot the assistant read, and its commit is a
	// conflict, not a write.
	id     string
	files  map[string]string // cloud bundle contents; nil for local
	userID string
}

type resolvedAuthoringFile struct {
	spec bundle.AuthoringEditableFile
	abs  string
}

type authoringLimits struct {
	maxFiles        int
	maxPerFile      int
	maxReplacements int
	maxBlockBytes   int
	maxTotalBytes   int
}

func currentAuthoringLimits() authoringLimits {
	return authoringLimits{
		maxFiles:        envPositiveInt("ITERION_ASSISTANT_AUTHORING_MAX_FILES", 8),
		maxPerFile:      envPositiveInt("ITERION_ASSISTANT_AUTHORING_MAX_REPLACEMENTS_PER_FILE", 16),
		maxReplacements: envPositiveInt("ITERION_ASSISTANT_AUTHORING_MAX_REPLACEMENTS", 64),
		maxBlockBytes:   envPositiveInt("ITERION_ASSISTANT_AUTHORING_MAX_BLOCK_BYTES", 32<<10),
		maxTotalBytes:   envPositiveInt("ITERION_ASSISTANT_AUTHORING_MAX_TOTAL_BYTES", 256<<10),
	}
}

func envPositiveInt(name string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(envOperator(name)))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func (s *Server) handleAuthoringSnapshot(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var req authoringSnapshotRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	target, err := s.resolveAuthoringTarget(r, req.EditorPath)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	out := authoringSnapshotResponse{EditorPath: target.editorPath, Version: target.version, Files: []authoringFileSnapshot{}}
	active, hasActive := target.activeBundleFile()
	for _, replaceable := range target.replaceableFiles() {
		resolved, content, available, reason, err := target.readDeclared(replaceable)
		if err != nil {
			s.authoringError(w, r, err)
			return
		}
		item := authoringFileSnapshot{
			Scope:              replaceable.Scope,
			Path:               replaceable.Path,
			Available:          available,
			Readable:           target.files == nil && available,
			GitCommittable:     target.isManifestDeclared(replaceable.Scope, replaceable.Path),
			IsManifestDeclared: target.isManifestDeclared(replaceable.Scope, replaceable.Path),
			Reason:             reason,
		}
		if available {
			item.Size = len(content)
			item.SHA256 = contentSHA256(content)
			_ = resolved
		}
		out.Files = append(out.Files, item)
		if hasActive && available && sameAuthoringFile(replaceable, active) {
			out.ActiveFile = &authoringActiveFile{Scope: replaceable.Scope, Path: replaceable.Path}
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleAuthoringPreview(w http.ResponseWriter, r *http.Request) {
	s.handleAuthoringChange(w, r, false)
}

func (s *Server) handleAuthoringCommit(w http.ResponseWriter, r *http.Request) {
	s.handleAuthoringChange(w, r, true)
}

func (s *Server) handleAuthoringGitCommit(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var req authoringGitCommitRequest
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if err := validateAuthoringGitCommitShape(req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	// The repository's index lock is held through the commit: the index is
	// the commit's until it publishes. The bot tree's lock, on the
	// repository's whole working tree, covers everything that reads or
	// writes that tree — the perimeter, the attested bytes, the staging, the
	// hooks and the publication — and is let go only around the signature,
	// which reads the tree object the commit built and may wait on a person.
	tree, release, ok := s.lockRepositoryForEditor(w, r, botTreeWriterAuthoringGitCommit, req.EditorPath, true)
	if !ok {
		return
	}
	defer release()
	target, err := s.resolveAuthoringTarget(r, req.EditorPath)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	commit, files, err := authoringGitCommit(r, target, req, tree)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	writeJSON(w, authoringGitCommitResponse{Commit: commit, Files: files})
}

func (s *Server) handleAuthoringGitPublish(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var req authoringGitPublishRequest
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if err := validateAuthoringGitPublishShape(req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	// The perimeter the publication checks and the HEAD it pins are read
	// under the bot tree's lock on the repository's working tree; the remote
	// is reached with it let go, the commit pinned — a commit landing
	// meanwhile moves HEAD, never what this publication pushes — and the
	// pre-push hook, which reads the tree, runs under it again.
	tree, release, ok := s.lockRepositoryForEditor(w, r, botTreeWriterAuthoringGitPush, req.EditorPath, false)
	if !ok {
		return
	}
	defer release()
	target, err := s.resolveAuthoringTarget(r, req.EditorPath)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	publication, err := prepareAuthoringGitPublish(r, target, req)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	tree.leave()
	commit, err := publication.push(r.Context(), tree)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	writeJSON(w, authoringGitPublishResponse{Commit: commit, Branch: req.Branch})
}

func validateAuthoringGitCommitShape(req authoringGitCommitRequest) error {
	if strings.TrimSpace(req.EditorPath) == "" {
		return errors.New("editor_path is required")
	}
	message := strings.TrimSpace(req.Message)
	if message == "" || len(message) > 240 || strings.ContainsAny(message, "\x00\r\n") {
		return errors.New("message must be one non-empty line of at most 240 characters")
	}
	if len(req.Files) == 0 || len(req.Files) > currentAuthoringLimits().maxFiles {
		return fmt.Errorf("files must contain between 1 and %d declared authoring files", currentAuthoringLimits().maxFiles)
	}
	seen := make(map[string]bool, len(req.Files))
	for i, file := range req.Files {
		key := strings.TrimSpace(file.Scope) + ":" + filepath.ToSlash(filepath.Clean(strings.TrimSpace(file.Path)))
		if file.Scope == "" || strings.TrimSpace(file.Path) == "" || key == ".:." || seen[key] {
			return fmt.Errorf("files[%d] must identify one unique declared file", i)
		}
		seen[key] = true
		if len(file.ExpectedSHA256) != sha256.Size*2 {
			return fmt.Errorf("files[%d].expected_sha256 is invalid", i)
		}
	}
	return nil
}

var authoringCommitPrefix = regexp.MustCompile(`^[0-9a-f]{12,40}$`)
var authoringBranch = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

func validateAuthoringGitPublishShape(req authoringGitPublishRequest) error {
	if strings.TrimSpace(req.EditorPath) == "" {
		return errors.New("editor_path is required")
	}
	if !authoringCommitPrefix.MatchString(req.Commit) {
		return errors.New("commit must be a 12-to-40 character lowercase hexadecimal prefix")
	}
	if !authoringBranch.MatchString(req.Branch) || strings.Contains(req.Branch, "..") {
		return errors.New("branch is invalid")
	}
	return nil
}

func (s *Server) handleAuthoringChange(w http.ResponseWriter, r *http.Request, commit bool) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var req authoringChangeRequest
	r.Body = http.MaxBytesReader(w, r.Body, int64(currentAuthoringLimits().maxTotalBytes*8+(64<<10)))
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if err := validateAuthoringChangesShape(req.Changes, currentAuthoringLimits()); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	// A commit resolves its bundle, reads the files it replaces and
	// validates the bundle under the bot tree's write lock, held through its
	// write: another writer's publication is never half-seen, and a loser
	// decides on what the winner wrote. A preview writes nothing and takes
	// nothing.
	if commit {
		release, ok := s.lockBotTreeForEditor(w, r, botTreeWriterAuthoringCommit, req.EditorPath)
		if !ok {
			return
		}
		defer release()
	}
	target, err := s.resolveAuthoringTarget(r, req.EditorPath)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	// Cloud CAS is checked before reading any proposed path. Local files use
	// one hash per file below, because the workspace has no aggregate version.
	if target.files != nil && req.Version != target.version {
		s.httpErrorFor(w, r, http.StatusConflict, "bot source version changed (expected %d, current %d)", req.Version, target.version)
		return
	}
	previews, resolved, err := target.preview(req.Changes)
	if err != nil {
		s.authoringError(w, r, err)
		return
	}
	validation, err := target.validateChanges(r.Context(), previews)
	if err != nil {
		var failure authoringValidationFailure
		if errors.As(err, &failure) {
			s.writeAuthoringValidationError(w, r, failure)
			return
		}
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	if !commit {
		writeJSON(w, authoringChangeResponse{Files: previews, Version: target.version, Saved: false, Validation: validation})
		return
	}
	version, recovery, warnings, err := s.commitAuthoring(r, target, previews, resolved)
	if err != nil {
		// A typed refusal of the write (the engine floor the edit's syntax
		// asks for) carries its code, like a refusal of the preview: the
		// client acts on the code, not on the sentence.
		var failure authoringValidationFailure
		if errors.As(err, &failure) {
			s.writeAuthoringValidationError(w, r, failure)
			return
		}
		s.authoringError(w, r, err)
		return
	}
	writeJSON(w, authoringChangeResponse{Files: previews, Version: version, Saved: true, Validation: validation, Recovery: recovery, Warnings: warnings})
}

func validateAuthoringChangesShape(changes []authoringFileChange, limits authoringLimits) error {
	if len(changes) == 0 {
		return errors.New("changes must not be empty")
	}
	if len(changes) > limits.maxFiles {
		return fmt.Errorf("changes has %d files, over the %d-file limit (override with ITERION_ASSISTANT_AUTHORING_MAX_FILES)", len(changes), limits.maxFiles)
	}
	seen := map[string]bool{}
	totalReplacements, totalBytes := 0, 0
	for i, change := range changes {
		scope := strings.ToLower(strings.TrimSpace(change.Scope))
		path := filepath.ToSlash(filepath.Clean(strings.TrimSpace(change.Path)))
		if scope == "" || path == "" || path == "." {
			return fmt.Errorf("changes[%d] must identify one file", i)
		}
		key := scope + ":" + path
		if seen[key] {
			return fmt.Errorf("changes[%d] duplicates %s", i, key)
		}
		seen[key] = true
		if change.Create != nil {
			if len(change.Replacements) != 0 || change.ExpectedSHA256 != "" {
				return fmt.Errorf("changes[%d] must use either create or replacements, never both", i)
			}
			if len(change.Create.Content) > limits.maxBlockBytes {
				return fmt.Errorf("changes[%d].create.content exceeds the block limit (override with ITERION_ASSISTANT_AUTHORING_MAX_BLOCK_BYTES)", i)
			}
			totalBytes += len(change.Create.Content)
			continue
		}
		if len(change.Replacements) == 0 {
			return fmt.Errorf("changes[%d].replacements must not be empty when create is absent", i)
		}
		if len(change.Replacements) > limits.maxPerFile {
			return fmt.Errorf("changes[%d] has too many replacements (override with ITERION_ASSISTANT_AUTHORING_MAX_REPLACEMENTS_PER_FILE)", i)
		}
		totalReplacements += len(change.Replacements)
		for j, replacement := range change.Replacements {
			if replacement.Before == "" {
				return fmt.Errorf("changes[%d].replacements[%d].before must not be empty (file creation is not supported in v1)", i, j)
			}
			if len(replacement.Before) > limits.maxBlockBytes || len(replacement.After) > limits.maxBlockBytes {
				return fmt.Errorf("changes[%d].replacements[%d] exceeds the block limit (override with ITERION_ASSISTANT_AUTHORING_MAX_BLOCK_BYTES)", i, j)
			}
			totalBytes += len(replacement.Before) + len(replacement.After)
		}
	}
	if totalReplacements > limits.maxReplacements {
		return fmt.Errorf("changes have too many replacements (override with ITERION_ASSISTANT_AUTHORING_MAX_REPLACEMENTS)")
	}
	if totalBytes > limits.maxTotalBytes {
		return fmt.Errorf("changes exceed the cumulative byte limit (override with ITERION_ASSISTANT_AUTHORING_MAX_TOTAL_BYTES)")
	}
	return nil
}

func (s *Server) resolveAuthoringTarget(r *http.Request, editorPath string) (*authoringTarget, error) {
	editorPath = strings.TrimSpace(editorPath)
	if editorPath == "" {
		return nil, errors.New("editor_path is required")
	}
	if strings.HasPrefix(editorPath, botSourceEditorScheme) {
		if s.botSources == nil {
			return nil, errors.New("bot editing is not enabled on this server")
		}
		teamID, slug, rel, err := parseBotSourceEditorPathServer(editorPath)
		if err != nil {
			return nil, err
		}
		id, ok := auth.FromContext(r.Context())
		if !ok || !s.canEditBots(r.Context(), id, teamID) {
			return nil, authoringForbiddenError{"bot editor, team admin, or owner required"}
		}
		bs, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), teamID), teamID, slug)
		if err != nil {
			return nil, err
		}
		m := bs.Manifest()
		if m == nil {
			return nil, errors.New("the bot source has no valid manifest")
		}
		activePath := filepath.ToSlash(filepath.Clean(rel))
		if activePath == "." || activePath == ".." || strings.HasPrefix(activePath, "../") {
			return nil, errors.New("active editor file is outside its bundle")
		}
		if _, ok := bs.Files[activePath]; !ok {
			return nil, errors.New("active editor file is absent from the bot source")
		}
		return &authoringTarget{s: s, editorPath: editorPath, activeBundlePath: activePath, manifest: m, teamID: teamID, slug: slug, version: bs.Version, id: bs.ID, files: bs.Files, userID: id.UserID}, nil
	}
	absEditor, err := s.safePath(editorPath)
	if err != nil {
		return nil, fmt.Errorf("invalid editor_path: %w", err)
	}
	if s.isMaterializedBotDependencyPath(absEditor) {
		return nil, authoringForbiddenError{"shared bot bundles under .botz are read-only; edit the source bundle instead"}
	}
	s.stateMu.RLock()
	workDir := s.cfg.WorkDir
	s.stateMu.RUnlock()
	bundleDir, manifestFile, m, err := findAuthoringManifest(absEditor, workDir)
	if err != nil {
		return nil, err
	}
	readOnlyRoot, err := s.materializedBotDependenciesRoot()
	if err != nil {
		return nil, fmt.Errorf("resolve read-only bot dependencies: %w", err)
	}
	rel, err := filepath.Rel(bundleDir, absEditor)
	if err != nil {
		return nil, fmt.Errorf("resolve active bundle path: %w", err)
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("active editor file is outside its bundle")
	}
	target := &authoringTarget{editorPath: editorPath, activeBundlePath: filepath.ToSlash(rel), manifest: m, bundleDir: bundleDir, workDir: workDir, readOnlyRoot: readOnlyRoot}
	if m.Authoring == nil || len(m.Authoring.EditableFiles) == 0 {
		// A new local bundle otherwise has no path through the assistant to
		// declare its first exact companion file. Do not treat this as a broad
		// fallback: the manifest is the sole bootstrap target and all normal
		// hash, replacement, parse, compile and write-race guards still apply.
		target.bootstrapManifest = manifestFile
	}
	return target, nil
}

func findAuthoringManifest(editorPath, workDir string) (string, string, *bundle.Manifest, error) {
	dir := filepath.Dir(editorPath)
	root, err := filepath.Abs(workDir)
	if err != nil {
		return "", "", nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", nil, err
	}
	for pathContains(root, dir) {
		for _, manifestFile := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
			m, err := bundle.LoadManifest(filepath.Join(dir, manifestFile))
			if err != nil {
				return "", "", nil, err
			}
			if m != nil {
				return dir, manifestFile, m, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", "", nil, errors.New("no bundle manifest found for the active editor file")
}

func parseBotSourceEditorPathServer(value string) (teamID, slug, rel string, err error) {
	parts := strings.Split(strings.TrimPrefix(value, botSourceEditorScheme), "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return "", "", "", errors.New("invalid botsource editor path")
	}
	return parts[0], parts[1], strings.Join(parts[2:], "/"), nil
}

func (t *authoringTarget) declared(scope, path string) (bundle.AuthoringEditableFile, bool) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	for _, f := range t.editableFiles() {
		if f.Scope == scope && f.Path == path {
			return f, true
		}
	}
	return bundle.AuthoringEditableFile{}, false
}

func (t *authoringTarget) replaceable(scope, path string) (bundle.AuthoringEditableFile, bool) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	for _, f := range t.replaceableFiles() {
		if f.Scope == scope && f.Path == path {
			return f, true
		}
	}
	return bundle.AuthoringEditableFile{}, false
}

func (t *authoringTarget) activeBundleFile() (bundle.AuthoringEditableFile, bool) {
	if t.activeBundlePath == "" {
		return bundle.AuthoringEditableFile{}, false
	}
	return bundle.AuthoringEditableFile{Scope: bundle.AuthoringScopeBundle, Path: t.activeBundlePath}, true
}

func (t *authoringTarget) editableFiles() []bundle.AuthoringEditableFile {
	if t.bootstrapManifest != "" {
		return []bundle.AuthoringEditableFile{{
			Scope: bundle.AuthoringScopeBundle,
			Path:  t.bootstrapManifest,
		}}
	}
	if t.manifest == nil || t.manifest.Authoring == nil {
		return nil
	}
	return t.manifest.Authoring.EditableFiles
}

func (t *authoringTarget) replaceableFiles() []bundle.AuthoringEditableFile {
	files := append([]bundle.AuthoringEditableFile(nil), t.editableFiles()...)
	active, ok := t.activeBundleFile()
	if !ok {
		return files
	}
	for _, file := range files {
		if sameAuthoringFile(file, active) {
			return files
		}
	}
	return append(files, active)
}

func (t *authoringTarget) isManifestDeclared(scope, path string) bool {
	if t.bootstrapManifest != "" || t.manifest == nil || t.manifest.Authoring == nil {
		return false
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	for _, file := range t.manifest.Authoring.EditableFiles {
		if file.Scope == scope && file.Path == path {
			return true
		}
	}
	return false
}

func sameAuthoringFile(a, b bundle.AuthoringEditableFile) bool {
	return strings.EqualFold(strings.TrimSpace(a.Scope), strings.TrimSpace(b.Scope)) &&
		filepath.ToSlash(filepath.Clean(strings.TrimSpace(a.Path))) == filepath.ToSlash(filepath.Clean(strings.TrimSpace(b.Path)))
}

func (t *authoringTarget) readDeclared(spec bundle.AuthoringEditableFile) (resolvedAuthoringFile, string, bool, string, error) {
	if t.files != nil {
		if spec.Scope == bundle.AuthoringScopeWorkspace {
			return resolvedAuthoringFile{spec: spec}, "", false, "cloud_workspace_unavailable", nil
		}
		content, ok := t.files[spec.Path]
		if !ok {
			return resolvedAuthoringFile{spec: spec}, "", false, "declared_missing_cloud_file", nil
		}
		return resolvedAuthoringFile{spec: spec}, content, true, "", nil
	}
	base := t.bundleDir
	if spec.Scope == bundle.AuthoringScopeWorkspace {
		base = t.workDir
	}
	abs, err := safePathWithin(base, spec.Path)
	if err != nil {
		return resolvedAuthoringFile{}, "", false, "", fmt.Errorf("%s:%s: %w", spec.Scope, spec.Path, err)
	}
	if t.readOnlyRoot != "" && pathContains(t.readOnlyRoot, abs) {
		return resolvedAuthoringFile{}, "", false, "", authoringForbiddenError{"shared bot bundles under .botz are read-only; edit the source bundle instead"}
	}
	body, err := os.ReadFile(abs) // #nosec G304 -- symlink-aware safePathWithin result
	if errors.Is(err, os.ErrNotExist) {
		return resolvedAuthoringFile{spec: spec, abs: abs}, "", false, "declared_missing_local_file", nil
	}
	if err != nil {
		return resolvedAuthoringFile{}, "", false, "", err
	}
	if !utf8.Valid(body) {
		return resolvedAuthoringFile{}, "", false, "", fmt.Errorf("%s:%s is not UTF-8 text", spec.Scope, spec.Path)
	}
	return resolvedAuthoringFile{spec: spec, abs: abs}, string(body), true, "", nil
}

func (t *authoringTarget) preview(changes []authoringFileChange) ([]authoringPreviewFile, []resolvedAuthoringFile, error) {
	previews := make([]authoringPreviewFile, 0, len(changes))
	resolved := make([]resolvedAuthoringFile, 0, len(changes))
	for i, change := range changes {
		if change.Create != nil {
			if t.files != nil {
				return nil, nil, authoringForbiddenError{"file creation is unavailable for cloud bot sources"}
			}
			declared, ok := t.manifestDeclared(change.Scope, change.Path)
			if !ok {
				return nil, nil, fmt.Errorf("changes[%d]: %s:%s is not explicitly declared in authoring.editable_files", i, change.Scope, change.Path)
			}
			file, _, available, reason, err := t.readDeclared(declared)
			if err != nil {
				return nil, nil, err
			}
			if available {
				return nil, nil, authoringFileExistsError{fmt.Sprintf("%s:%s already exists", declared.Scope, declared.Path)}
			}
			if reason != "declared_missing_local_file" || t.files != nil {
				return nil, nil, fmt.Errorf("changes[%d]: %s:%s cannot be created from this authoring target: %s", i, declared.Scope, declared.Path, reason)
			}
			if err := t.validateCreateDestination(declared, file.abs); err != nil {
				return nil, nil, err
			}
			if !utf8.ValidString(change.Create.Content) {
				return nil, nil, fmt.Errorf("changes[%d].create.content is not UTF-8 text", i)
			}
			previews = append(previews, authoringPreviewFile{Scope: declared.Scope, Path: declared.Path, Operation: "create", Before: "", After: change.Create.Content})
			resolved = append(resolved, file)
			continue
		}
		declared, ok := t.replaceable(change.Scope, change.Path)
		if !ok {
			// Crucially before readDeclared: preview cannot be used as an oracle
			// for arbitrary workspace paths.
			return nil, nil, fmt.Errorf("changes[%d]: %s:%s is neither the active editor file nor in authoring.editable_files", i, change.Scope, change.Path)
		}
		file, content, available, reason, err := t.readDeclared(declared)
		if err != nil {
			return nil, nil, err
		}
		if !available {
			return nil, nil, fmt.Errorf("changes[%d]: %s:%s is unavailable: %s", i, declared.Scope, declared.Path, reason)
		}
		if change.ExpectedSHA256 == "" || change.ExpectedSHA256 != contentSHA256(content) {
			return nil, nil, authoringConflictError{fmt.Sprintf("%s:%s changed since the assistant snapshot", declared.Scope, declared.Path)}
		}
		next := content
		for j, replacement := range change.Replacements {
			matches := strings.Count(next, replacement.Before)
			if matches != 1 {
				return nil, nil, fmt.Errorf("changes[%d].replacements[%d]: before text matched %d times, want exactly once", i, j, matches)
			}
			next = strings.Replace(next, replacement.Before, replacement.After, 1)
		}
		if !utf8.ValidString(next) {
			return nil, nil, fmt.Errorf("changes[%d] result is not UTF-8 text", i)
		}
		// The replacements are exact edits of the bytes the assistant's
		// snapshot read (expected_sha256): the digest goes with the preview,
		// the write's claim that it replaces those bytes and no reading of
		// them (checkStoredFile).
		previews = append(previews, authoringPreviewFile{Scope: declared.Scope, Path: declared.Path, Operation: "replace", Before: content, After: next, presented: change.ExpectedSHA256})
		resolved = append(resolved, file)
	}
	return previews, resolved, nil
}

func (t *authoringTarget) manifestDeclared(scope, path string) (bundle.AuthoringEditableFile, bool) {
	if !t.isManifestDeclared(scope, path) {
		return bundle.AuthoringEditableFile{}, false
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	for _, file := range t.manifest.Authoring.EditableFiles {
		if file.Scope == scope && file.Path == path {
			return file, true
		}
	}
	return bundle.AuthoringEditableFile{}, false
}

func (t *authoringTarget) validateCreateDestination(spec bundle.AuthoringEditableFile, resolved string) error {
	if t.files != nil {
		return authoringForbiddenError{"file creation is unavailable for cloud bot sources"}
	}
	base := t.bundleDir
	if spec.Scope == bundle.AuthoringScopeWorkspace {
		base = t.workDir
	}
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		return err
	}
	clean := filepath.Clean(filepath.FromSlash(spec.Path))
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return authoringForbiddenError{"declared creation path is invalid"}
	}
	current := base
	parts := strings.Split(clean, string(filepath.Separator))
	for _, part := range parts[:len(parts)-1] {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("parent directory does not exist for %s:%s", spec.Scope, spec.Path)
			}
			return statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return authoringForbiddenError{"declared creation path traverses a symbolic link"}
		}
		if !info.IsDir() {
			return fmt.Errorf("parent component is not a directory for %s:%s", spec.Scope, spec.Path)
		}
	}
	if filepath.Clean(filepath.Join(base, clean)) != filepath.Clean(resolved) {
		return authoringForbiddenError{"declared creation path resolves through a symbolic link"}
	}
	info, statErr := os.Lstat(resolved)
	if statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return authoringForbiddenError{"declared creation destination is a symbolic link"}
		}
		return authoringFileExistsError{fmt.Sprintf("%s:%s already exists", spec.Scope, spec.Path)}
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return nil
}

// localBundleReadLimits bound the assistant's read of a LOCAL bundle at the
// local snapshot's caps (bundle.MaxSnapshotBytes, bundle.MaxSnapshotFiles):
// a local bundle is compiled where it lives, never stored, so the store's
// caps (botsource.StoreReadLimits) are not its bound.
var localBundleReadLimits = botsource.ReadLimits{MaxBytes: bundle.MaxSnapshotBytes, MaxFiles: bundle.MaxSnapshotFiles}

// validateChangedBots is the assistant's own compile gate. A CLOUD target
// resolves its bundle's declared `dependencies.fragments` first, through the
// same chokepoint the bot-source routes and the launch use: without it the
// assistant could change no file of any bot whose bundle declares a shared
// fragment — every preview refused with the E046 the declaration exists for —
// while a human PUT of the same bytes is accepted and the launch runs it. A
// LOCAL target resolves nothing: that plane has a working tree, and
// validateBundleCompileSelected is the gate with no tier to resolve through.
func (t *authoringTarget) validateChangedBots(ctx context.Context, previews []authoringPreviewFile) error {
	var modified []string
	if t.files != nil {
		files := cloneAuthoringStringMap(t.files)
		for _, p := range previews {
			if p.Scope == bundle.AuthoringScopeBundle {
				files[p.Path] = p.After
				if strings.HasSuffix(strings.ToLower(p.Path), ".bot") {
					modified = append(modified, p.Path)
				}
			}
		}
		if err := validateChangedAuthoringManifest(files, previews); err != nil {
			return err
		}
		if len(modified) == 0 {
			return nil
		}
		diags, err := t.s.validateBundleCompileFor(ctx, t.s.authoringFragmentsForWrite(t.teamID), files, modified)
		if err != nil {
			return err
		}
		if len(diags) > 0 {
			return errors.New(strings.Join(diags, "; "))
		}
		return nil
	}
	files, err := botsource.ReadBundleDir(t.bundleDir, localBundleReadLimits)
	if err != nil {
		return err
	}
	for i, p := range previews {
		if p.Scope == bundle.AuthoringScopeBundle {
			files[p.Path] = p.After
			if strings.HasSuffix(strings.ToLower(p.Path), ".bot") {
				modified = append(modified, p.Path)
			}
		} else if strings.HasSuffix(strings.ToLower(p.Path), ".bot") {
			// A workspace .bot is compiled in the same materialized bundle so
			// declared prompts are available, but under a synthetic safe path —
			// it is never persisted into the bundle.
			rel := fmt.Sprintf("__authoring_workspace/%d-%s", i, filepath.Base(p.Path))
			files[rel] = p.After
			modified = append(modified, rel)
		}
	}
	if err := validateChangedAuthoringManifest(files, previews); err != nil {
		return err
	}
	if len(modified) == 0 {
		return nil
	}
	if diags := validateBundleCompileSelected(files, modified); len(diags) > 0 {
		return errors.New(strings.Join(diags, "; "))
	}
	return nil
}

const (
	authoringPythonSyntaxTimeout = 3 * time.Second
	// authoringPythonDrainBound is the default bound on the wait for the
	// parser's output once the interpreter has gone — the invariant that it
	// spawns nothing is the interpreter's, not ours, and
	// [proc.WaitDelayEnv] overrides the bound on either platform.
	authoringPythonDrainBound  = 500 * time.Millisecond
	authoringPythonOutputLimit = 8 << 10
)

// authoringPythonProgram is deliberately constant. Candidate source is sent
// over stdin and is never interpolated into argv or a shell command.
const authoringPythonProgram = `import ast
import sys

filename = sys.argv[1] if len(sys.argv) > 1 else "<authoring>"
source = sys.stdin.buffer.read()
try:
    ast.parse(source.decode("utf-8"), filename=filename, mode="exec")
except (SyntaxError, UnicodeDecodeError) as exc:
    line = getattr(exc, "lineno", 0) or 0
    column = getattr(exc, "offset", 0) or 0
    message = getattr(exc, "msg", "invalid Python source")
    sys.stderr.write(f"{line}:{column}:{message}")
    raise SystemExit(1)
`

type authoringBoundedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *authoringBoundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= b.Len() {
		b.truncated = true
		return len(p), nil
	}
	remaining := b.limit - b.Len()
	if len(p) > remaining {
		_, _ = b.Buffer.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.Buffer.Write(p)
	return len(p), nil
}

func (t *authoringTarget) validateChanges(ctx context.Context, previews []authoringPreviewFile) (authoringValidationResult, error) {
	result := authoringValidationResult{
		Checks:          make([]authoringValidationCheck, 0, len(previews)),
		BehavioralTests: "not_run",
	}
	if err := t.validateChangedBots(ctx, previews); err != nil {
		return result, authoringValidationFailure{Code: "bot_compile_failed", Message: fmt.Sprintf("bot does not compile: %v", err)}
	}
	for _, preview := range previews {
		lowerPath := strings.ToLower(preview.Path)
		switch {
		case strings.HasSuffix(lowerPath, ".bot"):
			result.Checks = append(result.Checks, authoringValidationCheck{Kind: "bot_compile", Path: preview.Path, Status: "passed"})
		case strings.HasSuffix(lowerPath, ".py"):
			if err := validateAuthoringPythonSyntax(ctx, preview.Path, preview.After); err != nil {
				var failure authoringValidationFailure
				if errors.As(err, &failure) {
					return result, failure
				}
				return result, authoringValidationFailure{Code: "python_syntax_failed", Message: err.Error()}
			}
			result.Checks = append(result.Checks, authoringValidationCheck{Kind: "python_syntax", Path: preview.Path, Status: "passed"})
		case strings.HasSuffix(lowerPath, ".json"):
			var value any
			if err := json.Unmarshal([]byte(preview.After), &value); err != nil {
				return result, authoringValidationFailure{Code: "json_syntax_failed", Message: fmt.Sprintf("JSON syntax validation failed for %s: %v", filepath.ToSlash(filepath.Clean(preview.Path)), err)}
			}
			result.Checks = append(result.Checks, authoringValidationCheck{Kind: "json_syntax", Path: preview.Path, Status: "passed"})
		}
	}
	return result, nil
}

func validateAuthoringPythonSyntax(parent context.Context, path, source string) error {
	interpreter := strings.TrimSpace(envOperator("ITERION_ASSISTANT_PYTHON"))
	if interpreter == "" {
		interpreter = "python3"
	}
	// envtrust.LookPath, not exec.LookPath: the interpreter then parses a
	// bot source the operator is authoring, and which python3 that is is an
	// authority question a PATH a project .env planted must not answer —
	// the refusal reads as the parser being unavailable (#2876, the class
	// #2809 closed site by site). An explicit ITERION_ASSISTANT_PYTHON path
	// consults no PATH and resolves exactly as before.
	resolved, err := envtrust.LookPath(interpreter)
	if err != nil {
		return authoringValidationFailure{Code: "python_parser_unavailable", Message: "Python syntax parser is unavailable"}
	}
	ctx, cancel := context.WithTimeout(parent, authoringPythonSyntaxTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, resolved, "-I", "-S", "-B", "-c", authoringPythonProgram, filepath.ToSlash(filepath.Clean(path)))
	cmd.Env = []string{"LC_ALL=C", "LANG=C", "PYTHONDONTWRITEBYTECODE=1", "PYTHONNOUSERSITE=1"}
	cmd.Dir = os.TempDir()
	configureAuthoringPythonCommand(cmd)
	cmd.Stdin = strings.NewReader(source)
	var stdout, stderr authoringBoundedBuffer
	stdout.limit = authoringPythonOutputLimit
	stderr.limit = authoringPythonOutputLimit
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return authoringValidationFailure{Code: "python_syntax_timeout", Message: "Python syntax validation timed out"}
		}
		return authoringValidationFailure{Code: "python_syntax_cancelled", Message: "Python syntax validation was cancelled"}
	}
	if err == nil {
		return nil
	}
	diagnostic := strings.TrimSpace(stderr.String())
	if diagnostic == "" {
		diagnostic = "Python syntax validation failed"
	}
	diagnostic = strings.Join(strings.Fields(diagnostic), " ")
	if len(diagnostic) > 512 {
		diagnostic = diagnostic[:512] + "..."
	}
	return authoringValidationFailure{Code: "python_syntax_failed", Message: fmt.Sprintf("Python syntax validation failed for %s: %s", filepath.ToSlash(filepath.Clean(path)), diagnostic)}
}

func validateChangedAuthoringManifest(files map[string]string, previews []authoringPreviewFile) error {
	for _, p := range previews {
		if p.Scope != bundle.AuthoringScopeBundle || (p.Path != bundle.ManifestFile && p.Path != bundle.ManifestFileAlt) {
			continue
		}
		if _, err := bundle.DecodeManifest([]byte(files[p.Path]), p.Path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) commitAuthoring(r *http.Request, target *authoringTarget, previews []authoringPreviewFile, resolved []resolvedAuthoringFile) (int, []authoringRecovery, []string, error) {
	if target.files != nil {
		for _, preview := range previews {
			if preview.Operation == "create" {
				return 0, nil, nil, authoringForbiddenError{"file creation is unavailable for cloud bot sources"}
			}
		}
		bs, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), target.teamID), target.teamID, target.slug)
		if err != nil {
			return 0, nil, nil, err
		}
		if bs.Version != target.version {
			return 0, nil, nil, authoringConflictError{"bot source changed before commit"}
		}
		if bs.ID != target.id {
			return 0, nil, nil, authoringConflictError{"bot source changed before commit: the bot was deleted and re-created (a new id), and this commit was decided on the old one"}
		}
		files := cloneAuthoringStringMap(bs.Files)
		for _, p := range previews {
			if p.Scope != bundle.AuthoringScopeBundle {
				return 0, nil, nil, errors.New("cloud workspace files are not writable without a connected repository")
			}
			files[p.Path] = p.After
		}
		bs.Files = files
		bs.Version = target.version
		bs.UpdatedBy = target.userID
		if err := bs.Validate(); err != nil {
			return 0, nil, nil, err
		}
		// The same floor guard as every push route: an edit that introduces
		// a syntax with a floor the manifest does not reach (a profile,
		// `import`, a `contract`) is refused here too, never stored for a
		// runner that cannot parse it. No force on this path: the assistant
		// edits the manifest like any file.
		if gap := bundleSyntaxFloorGap(bs); gap != nil {
			return 0, nil, nil, authoringValidationFailure{Code: "bot_engine_floor", Message: gap.refusal(bs.Slug)}
		}
		// The requires half of the same guard, run exactly as the push
		// routes run it: an edit that raises requires.iterion above this
		// deployment's engine floor is refused here too, never stored for a
		// runner that cannot launch it. No force on this path. The deletion
		// half cannot fire here — the change shape is replace-only (create
		// is refused for cloud), so the manifest never leaves the file set —
		// hence no stored bundle handed over.
		// What it passes with warnings (a floor that could not be ordered, a
		// half of the deployment the registry did not show) is returned with
		// the commit, as the push routes return it: never stored in silence.
		floor := s.requiresFloorGap(r.Context(), bs, nil, false)
		if floor.refusal != "" {
			return 0, nil, nil, authoringValidationFailure{Code: "bot_engine_floor", Message: floor.refusal}
		}
		floorWarnings := floor.warnings
		// The store write every bot-source update goes through: pinned to the
		// version the previews were read at, each file it replaces held to
		// the bytes the assistant's snapshot read (its expected_sha256).
		presented := make(map[string]string, len(previews))
		for _, p := range previews {
			presented[p.Path] = p.presented
		}
		out, _, err := s.storeBotSource(r.Context(), target.teamID, target.userID, bs, presented, "")
		if err != nil {
			return 0, nil, nil, err
		}
		s.auditBotSource(r, target.teamID, "updated", out)
		return out.Version, nil, floorWarnings, nil
	}
	paths := make([]string, len(resolved))
	for i, file := range resolved {
		paths[i] = file.abs
	}
	locks, err := acquireAuthoringLocalLocks(r.Context(), paths)
	if err != nil {
		return 0, nil, nil, err
	}
	defer closeAuthoringLocalLocks(locks)

	// Resolve the local editor and live manifest again at commit time. Preview
	// validation can be slow enough for the authoring perimeter, workdir, or a
	// destination to change underneath it; never carry those stale path grants
	// into a write.
	freshTarget, err := s.resolveAuthoringTarget(r, target.editorPath)
	if err != nil {
		return 0, nil, nil, err
	}
	if freshTarget.files != nil {
		return 0, nil, nil, authoringForbiddenError{"local authoring target changed source kind before commit"}
	}
	for i, preview := range previews {
		var declared bundle.AuthoringEditableFile
		var ok bool
		if preview.Operation == "create" {
			declared, ok = freshTarget.manifestDeclared(preview.Scope, preview.Path)
		} else {
			declared, ok = freshTarget.replaceable(preview.Scope, preview.Path)
		}
		if !ok {
			return 0, nil, nil, authoringForbiddenError{fmt.Sprintf("%s:%s left the live authoring perimeter before commit", preview.Scope, preview.Path)}
		}
		file, content, available, reason, err := freshTarget.readDeclared(declared)
		if err != nil {
			return 0, nil, nil, err
		}
		if preview.Operation == "create" {
			if available {
				return 0, nil, nil, authoringFileExistsError{fmt.Sprintf("%s:%s already exists", preview.Scope, preview.Path)}
			}
			if reason != "declared_missing_local_file" {
				return 0, nil, nil, authoringForbiddenError{fmt.Sprintf("%s:%s is not a declared missing local file", preview.Scope, preview.Path)}
			}
			if err := freshTarget.validateCreateDestination(declared, file.abs); err != nil {
				return 0, nil, nil, err
			}
		} else {
			if !available || content != preview.Before {
				return 0, nil, nil, authoringConflictError{fmt.Sprintf("%s:%s changed before commit", preview.Scope, preview.Path)}
			}
		}
		if filepath.Clean(file.abs) != locks[i].path {
			return 0, nil, nil, authoringConflictError{"authoring destination changed while acquiring its lock"}
		}
		if err := locks[i].verify(); err != nil {
			return 0, nil, nil, err
		}
	}
	if _, err := freshTarget.validateChanges(r.Context(), previews); err != nil {
		return 0, nil, nil, err
	}
	// Prepare every candidate before exposing any bytes. Publication moves the
	// current inode into recovery and checks that actual displaced object;
	// no read-then-unconditional-overwrite remains at the live destination.
	rec, err := s.publishAuthoringLocal(r.Context(), locks, previews, true)
	return 0, rec, nil, err
}

func (s *Server) rollbackAuthoring(transactions []*authoringLocalTransaction) []string {
	var rollbackErrs []string
	for i := len(transactions) - 1; i >= 0; i-- {
		tx := transactions[i]
		if err := tx.rollback(); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Sprintf("%s:%s: %v", tx.preview.Scope, tx.preview.Path, err))
		}
	}
	return rollbackErrs
}

// authoringGitCommit stages and commits only the host-attested subset of an
// active local authoring bundle. It deliberately uses Git's argv API rather
// than a shell: the model cannot inject options, choose a repository, or run
// a second command. A dirty worktree is normal; a non-selected staged path is
// not, because it could otherwise ride into this commit.
//
// tree is the caller's hold of the bot tree's lock, which the commit lets go
// around its signature alone (commitAttestedAuthoring).
func authoringGitCommit(r *http.Request, target *authoringTarget, req authoringGitCommitRequest, tree *treeHold) (string, []string, error) {
	if target.files != nil {
		return "", nil, errors.New("git commits are unavailable for cloud bot sources without a connected repository")
	}
	if target.bootstrapManifest != "" {
		return "", nil, errors.New("git commits require a declared authoring perimeter")
	}
	gitRootOut, err := runAuthoringGit(r.Context(), target.workDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", nil, err
	}
	gitRoot, err := filepath.EvalSymlinks(strings.TrimSpace(gitRootOut))
	if err != nil {
		return "", nil, fmt.Errorf("resolve Git root: %w", err)
	}

	paths := make([]string, 0, len(req.Files))
	expectedHashes := make(map[string]string, len(req.Files))
	for i, requested := range req.Files {
		declared, ok := target.declared(requested.Scope, requested.Path)
		if !ok {
			return "", nil, fmt.Errorf("files[%d]: %s:%s is not manifest-declared in authoring.editable_files", i, requested.Scope, requested.Path)
		}
		resolved, content, available, reason, err := target.readDeclared(declared)
		if err != nil {
			return "", nil, err
		}
		if !available {
			return "", nil, fmt.Errorf("files[%d]: %s:%s is unavailable: %s", i, declared.Scope, declared.Path, reason)
		}
		if requested.ExpectedSHA256 != contentSHA256(content) {
			return "", nil, authoringConflictError{fmt.Sprintf("%s:%s changed since the host snapshot", declared.Scope, declared.Path)}
		}
		path, err := filepath.Rel(gitRoot, resolved.abs)
		if err != nil || path == "." || path == ".." || strings.HasPrefix(path, ".."+string(filepath.Separator)) {
			return "", nil, fmt.Errorf("files[%d]: declared file is outside the active Git repository", i)
		}
		path = filepath.ToSlash(path)
		paths = append(paths, path)
		expectedHashes[path] = requested.ExpectedSHA256
	}

	head, err := commitAttestedAuthoring(r.Context(), gitRoot, paths, expectedHashes, strings.TrimSpace(req.Message), nil, tree)
	return head, paths, err
}

// authoringGitPublication is one deliberately narrow network mutation: push
// the immutable commit that was the active local authoring repository's HEAD
// to a fresh origin branch. It neither chooses a remote nor accepts a
// refspec. prepareAuthoringGitPublish pins it from local state only; push
// reaches the remote.
type authoringGitPublication struct {
	root, head, dest string
}

func prepareAuthoringGitPublish(r *http.Request, target *authoringTarget, req authoringGitPublishRequest) (authoringGitPublication, error) {
	if target.files != nil {
		return authoringGitPublication{}, errors.New("git publication is unavailable for cloud bot sources without a connected repository")
	}
	if target.bootstrapManifest != "" {
		return authoringGitPublication{}, errors.New("git publication requires a declared authoring perimeter")
	}
	rootOut, err := runAuthoringGit(r.Context(), target.workDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return authoringGitPublication{}, err
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(rootOut))
	if err != nil {
		return authoringGitPublication{}, fmt.Errorf("resolve Git root: %w", err)
	}
	headOut, err := runAuthoringGit(r.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		return authoringGitPublication{}, err
	}
	head := strings.TrimSpace(headOut)
	resolvedOut, err := runAuthoringGit(r.Context(), root, "rev-parse", "--verify", req.Commit+"^{commit}")
	if err != nil || strings.TrimSpace(resolvedOut) != head {
		return authoringGitPublication{}, authoringConflictError{"requested commit is not the current repository HEAD"}
	}
	if _, err := runAuthoringGit(r.Context(), root, "check-ref-format", "--branch", req.Branch); err != nil {
		return authoringGitPublication{}, fmt.Errorf("invalid branch: %w", err)
	}
	if _, err := runAuthoringGit(r.Context(), root, "remote", "get-url", "origin"); err != nil {
		return authoringGitPublication{}, errors.New("origin remote is required for authoring publication")
	}
	return authoringGitPublication{root: root, head: head, dest: "refs/heads/" + req.Branch}, nil
}

// push publishes the pinned commit and answers it. The remote is reached
// with the bot tree let go; a pre-push hook runs under tree, held again —
// how depends on the git (pushRunningPrePushUnderTree).
func (p authoringGitPublication) push(ctx context.Context, tree *treeHold) (string, error) {
	remoteBefore, err := runAuthoringGit(ctx, p.root, "ls-remote", "origin", p.dest)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(remoteBefore) != "" {
		return "", authoringConflictError{"remote branch already exists; publication never overwrites it"}
	}
	// A branch created between ls-remote and push is safe: non-force push
	// rejects it rather than overwriting it.
	if err := p.pushRunningPrePushUnderTree(ctx, tree); err != nil {
		return "", err
	}
	remoteAfter, err := runAuthoringGit(ctx, p.root, "ls-remote", "origin", p.dest)
	if err != nil {
		return p.head, fmt.Errorf("published %s but could not verify remote branch; no rollback was attempted: %w", p.head, err)
	}
	fields := strings.Fields(remoteAfter)
	if len(fields) < 2 || fields[0] != p.head || fields[1] != p.dest {
		return p.head, fmt.Errorf("published %s but remote branch verification diverged; no rollback was attempted", p.head)
	}
	return p.head, nil
}

// gitHookRunToStdinMinor is the first git 2.x whose `git hook run` takes
// --to-stdin, which hands the pre-push hook the update a push hands it.
const gitHookRunToStdinMinor = 40

// pushRunningPrePushUnderTree pushes the pinned commit with its pre-push
// hook run under the bot tree's lock, never skipped. A git from 2.40 runs
// the hook itself under the lock (prePush: `git hook run`, which finds a
// hook file and a hook set in the config alike) and pushes --no-verify with
// the lock let go. An older git has neither that command nor hooks set in
// the config, and its push runs the hook found at the effective hooks path:
// with none there, it pushes with a plain `git push`, the lock let go; with
// one, the push holds the lock throughout, the network included — the
// writers of the tree wait the push out, the hook reads the tree they write.
// A version that does not parse takes the older git's way, which every git
// runs.
func (p authoringGitPublication) pushRunningPrePushUnderTree(ctx context.Context, tree *treeHold) error {
	refspec := p.head + ":" + p.dest
	version, err := runAuthoringGit(ctx, p.root, "version")
	if err != nil {
		return err
	}
	if gitVersionAtLeast(version, 2, gitHookRunToStdinMinor) {
		if err := p.prePush(ctx, tree); err != nil {
			return err
		}
		_, err := runAuthoringGit(ctx, p.root, "push", "--no-verify", "--porcelain", "origin", refspec)
		return err
	}
	hooked, err := p.hasPrePushHookFile(ctx)
	if err != nil {
		return err
	}
	if hooked {
		if err := tree.take(ctx); err != nil {
			return err
		}
		defer tree.leave()
	}
	_, err = runAuthoringGit(ctx, p.root, "push", "--porcelain", "origin", refspec)
	return err
}

// hasPrePushHookFile reports whether the repository's effective hooks path
// holds a pre-push hook: a file at `git rev-parse --git-path
// hooks/pre-push`, which honours core.hooksPath and answers relative to the
// top of the working tree unless absolute. A file git skips (not executable)
// counts too: it costs the push's wait, never a hook run outside the lock.
func (p authoringGitPublication) hasPrePushHookFile(ctx context.Context) (bool, error) {
	out, err := runAuthoringGit(ctx, p.root, "rev-parse", "--git-path", "hooks/pre-push")
	if err != nil {
		return false, err
	}
	path := strings.TrimSuffix(out, "\n")
	if !filepath.IsAbs(path) {
		path = filepath.Join(p.root, path)
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect the pre-push hook %s: %w", path, err)
	}
	return !info.IsDir(), nil
}

// gitVersionAtLeast reports whether `git version`'s answer names a git at
// least major.minor; an answer that does not parse names none.
func gitVersionAtLeast(version string, major, minor int) bool {
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(version, "git version %d.%d", &gotMajor, &gotMinor); err != nil {
		return false
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// prePush runs the repository's pre-push hook under the bot tree's lock, as
// git's own push would run it: the remote's name and each push URL as its
// arguments, on its stdin the one update this publication makes — the
// pinned commit, spelled as the refspec spells it, onto a branch the remote
// does not have. A hook reads the worktree (a linter, a test run), so it
// cannot run inside the push, which reaches the network: the push runs with
// --no-verify once the hook has passed. A hook that reaches the network
// itself (git-lfs uploads its objects from it) does so under the lock. It
// needs git 2.40 (`git hook run --to-stdin`).
func (p authoringGitPublication) prePush(ctx context.Context, tree *treeHold) error {
	urlsOut, err := runAuthoringGit(ctx, p.root, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return err
	}
	input, err := os.CreateTemp("", "iterion-pre-push-")
	if err != nil {
		return fmt.Errorf("stage the pre-push hook's input: %w", err)
	}
	defer func() { _ = os.Remove(input.Name()) }()
	_, err = fmt.Fprintf(input, "%s %s %s %s\n", p.head, p.head, p.dest, strings.Repeat("0", len(p.head)))
	if closeErr := input.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("stage the pre-push hook's input: %w", err)
	}
	if err := tree.take(ctx); err != nil {
		return err
	}
	defer tree.leave()
	for _, url := range strings.Split(strings.TrimRight(urlsOut, "\n"), "\n") {
		if _, err := runAuthoringGit(ctx, p.root, "hook", "run", "--ignore-missing", "--to-stdin="+input.Name(), "pre-push", "--", "origin", url); err != nil {
			return err
		}
	}
	return nil
}

func runAuthoringGit(ctx context.Context, workDir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", workDir}, gitlib.NoAutoMaintenance(args...)...)...)
	// The C locale, as pkg/git.gitEnv already forces it: callers match on
	// git's own diagnostics ("not a git repository"), which a localized
	// build translates.
	cmd.Env = append(gitlib.SanitizeEnv(os.Environ()), "LC_ALL=C", "LANG=C")
	// The answer is stdout: these callers read a SHA, a path they then create
	// a lock file at, a NUL-separated list, `git version` under Sscanf. git
	// writes warnings, hints and advice on stderr whenever the environment
	// gives it a reason to, and spliced into the answer such a line IS the
	// value — a path that resolves nowhere, a version that parses as older
	// than the one installed. git's reason stays in the error, the only place
	// these callers read it (one matches "not a git repository" there).
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if gitlib.IsNotRepositoryDiagnostic(stderr.String()) {
			err = errors.Join(err, gitlib.ErrNotGitRepo)
		}
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func splitGitPathList(value string) []string {
	parts := strings.Split(value, "\x00")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, filepath.ToSlash(part))
		}
	}
	return out
}

func splitGitLines(value string) []string {
	return splitGitPathList(strings.ReplaceAll(value, "\n", "\x00"))
}

func sameGitPathSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	seen := make(map[string]bool, len(want))
	for _, path := range want {
		if seen[path] {
			return false
		}
		seen[path] = true
	}
	for _, path := range got {
		if !seen[path] {
			return false
		}
		delete(seen, path)
	}
	return len(seen) == 0
}

func contentSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func cloneAuthoringStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}

type authoringConflictError struct{ message string }

func (e authoringConflictError) Error() string { return e.message }

type authoringFileExistsError struct{ message string }

func (e authoringFileExistsError) Error() string { return e.message }

type authoringForbiddenError struct{ message string }

func (e authoringForbiddenError) Error() string { return e.message }

func (s *Server) authoringError(w http.ResponseWriter, r *http.Request, err error) {
	if s.writeStoredFileRefusal(w, r, err) || s.writeBotTreeWait(w, r, err) {
		return
	}
	var conflict authoringConflictError
	var fileExists authoringFileExistsError
	var forbidden authoringForbiddenError
	switch {
	case errors.As(err, &fileExists):
		s.reflectAllowedOrigin(w, r)
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": fileExists.Error(), "error_code": "file_already_exists"})
	case errors.As(err, &conflict), errors.Is(err, botsource.ErrVersionConflict):
		s.httpErrorFor(w, r, http.StatusConflict, "%v", err)
	case errors.As(err, &forbidden):
		s.httpErrorFor(w, r, http.StatusForbidden, "%v", err)
	case errors.Is(err, botsource.ErrNotFound), errors.Is(err, os.ErrNotExist):
		s.httpErrorFor(w, r, http.StatusNotFound, "%v", err)
	case errors.Is(err, errAuthoringReadLimit):
		s.httpErrorFor(w, r, http.StatusRequestEntityTooLarge, "%v — the authoring journal reads at most %d bytes (ITERION_ASSISTANT_AUTHORING_MAX_TOTAL_BYTES)", err, currentAuthoringLimits().maxTotalBytes)
	default:
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
	}
}

func (s *Server) writeAuthoringValidationError(w http.ResponseWriter, r *http.Request, failure authoringValidationFailure) {
	s.reflectAllowedOrigin(w, r)
	httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
		"error":      failure.Message,
		"error_code": failure.Code,
	})
}
