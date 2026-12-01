package server

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/SocialGouv/iterion/internal/safepath"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/store"
)

// maxBotImportArchive caps the .botz archive an import accepts when the
// server's upload cap is unset or larger. The stored bundle is far smaller
// still (botsource.MaxBundleBytes, enforced by Validate on the extracted
// files).
const maxBotImportArchive = 50 << 20

// botImportArchiveLimit is the archive cap: the server's upload cap when it
// is set and below maxBotImportArchive, maxBotImportArchive otherwise.
func botImportArchiveLimit(maxUpload int64) int64 {
	if maxUpload > 0 && maxUpload < maxBotImportArchive {
		return maxUpload
	}
	return maxBotImportArchive
}

// handleImportBotSource answers POST /api/teams/{id}/bot-sources/{slug}/import:
// a .botz archive (zip or tar.gz, multipart field `file`) or a folder (one
// multipart part per file, field `files`, each part's filename its path in
// the folder), read back through botsource.ReadBundleDir and written to the
// team bot store through the same path as the JSON PUT — Validate, the compile,
// the fold check and the version pin. An existing slug is replaced only with
// `replace=true`, and then pinned to the version this request read, so a
// write landing in between is a 409.
func (s *Server) handleImportBotSource(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	teamID, id, ok := s.botSourceCtx(w, r)
	if !ok {
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if err := botsource.ValidSlug(slug); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	limit := botImportArchiveLimit(s.cfg.MaxUploadSize)
	r.Body = http.MaxBytesReader(w, r.Body, limit+16<<10)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.httpErrorFor(w, r, http.StatusRequestEntityTooLarge, "upload exceeds %d bytes", limit)
			return
		}
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid multipart form: %v", err)
		return
	}
	defer func() {
		if err := r.MultipartForm.RemoveAll(); err != nil {
			s.logWarn("bot import %s/%s: multipart spool not removed: %v", teamID, slug, err)
		}
	}()
	archives, parts := r.MultipartForm.File["file"], r.MultipartForm.File["files"]
	if (len(archives) == 0) == (len(parts) == 0) || len(archives) > 1 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "send exactly one of `file` (one .botz archive) or `files` (a folder's files, each part named by its path in the folder)")
		return
	}
	replace := r.FormValue("replace") == "true"

	var files map[string]string
	var err error
	if len(archives) == 1 {
		files, err = s.readBotArchive(teamID, slug, archives[0])
	} else {
		files, err = s.readBotFolder(teamID, slug, parts)
	}
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid bot upload: %s", redactAbsolutePathsInText(err.Error()))
		return
	}
	req := botSourcePutReq{Files: files}
	stored, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), teamID), teamID, slug)
	switch {
	case err == nil:
		if !replace {
			s.httpErrorFor(w, r, http.StatusConflict, "bot source %q exists (v%d); re-import with replace=true", slug, stored.Version)
			return
		}
		// The replace is decided on THIS read: the write is pinned to its
		// version and identity, and presents the digests it issued, so a
		// write landing in between is a 409 rather than overwritten.
		req.Version = stored.Version
		req.ID = stored.ID
		req.StoredSHA256 = make(map[string]string, len(stored.Files))
		for path, content := range stored.Files {
			req.StoredSHA256[path] = contentSHA256(content)
		}
	case errors.Is(err, botsource.ErrNotFound):
	default:
		s.botSourceError(w, r, err)
		return
	}
	var notices []string
	imported := botsource.BotSource{Files: files}
	if m := imported.Manifest(); m != nil && m.Name != "" && m.Name != slug {
		notices = append(notices, fmt.Sprintf("the manifest names the bot %q, imported as %q: it is listed, launched and bound as %q, and if another team bot's manifest also names %q, the bot list shows only one of the two until one is renamed", m.Name, slug, slug, m.Name))
	}
	s.putBotSourceBundle(w, r, teamID, id.UserID, slug, req, notices...)
}

// withBotImportDir runs fill on a private temporary directory, reads it back
// as a file map with botsource.ReadBundleDir — the one definition of what a
// bundle directory contains: its skip rules, and an explicit refusal of a
// non-UTF-8 file naming it — and removes the directory before returning.
func (s *Server) withBotImportDir(teamID, slug string, fill func(root string) error) (map[string]string, error) {
	dir, err := os.MkdirTemp("", "iterion-bot-import-*")
	if err != nil {
		return nil, fmt.Errorf("create extraction directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			s.logWarn("bot import %s/%s: extraction directory %s not removed: %v", teamID, slug, dir, err)
		}
	}()
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve extraction directory: %w", err)
	}
	if err := fill(root); err != nil {
		return nil, err
	}
	files, err := botsource.ReadBundleDir(root)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("the upload holds no bundle file")
	}
	return files, nil
}

// readBotArchive extracts a .botz archive under the bundle loader's guards
// against traversal, symlinks and size (bundle.ExtractArchive).
func (s *Server) readBotArchive(teamID, slug string, part *multipart.FileHeader) (map[string]string, error) {
	return s.withBotImportDir(teamID, slug, func(root string) error {
		f, err := part.Open()
		if err != nil {
			return fmt.Errorf("open archive part: %w", err)
		}
		defer f.Close()
		_, err = bundle.ExtractArchive(f, root)
		return err
	})
}

// readBotFolder writes a folder upload's parts, byte for byte, under the
// import directory: each part is one file, named by its path relative to the
// folder's root.
func (s *Server) readBotFolder(teamID, slug string, parts []*multipart.FileHeader) (map[string]string, error) {
	return s.withBotImportDir(teamID, slug, func(root string) error {
		seen := make(map[string]bool, len(parts))
		for _, part := range parts {
			rel, err := folderPartPath(part)
			if err != nil {
				return err
			}
			if seen[rel] {
				return fmt.Errorf("file %q is sent twice", rel)
			}
			seen[rel] = true
			if err := writeFolderPart(root, rel, part); err != nil {
				return err
			}
		}
		return nil
	})
}

// folderPartPath is the path a folder part names, read from the raw
// Content-Disposition filename: the multipart reader's FileHeader.Filename
// keeps only the base name. The path is relative and slash-separated, with no
// empty, ".", ".." segment, no backslash and no NUL.
func folderPartPath(part *multipart.FileHeader) (string, error) {
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if err != nil {
		return "", fmt.Errorf("a folder part has an unreadable Content-Disposition: %w", err)
	}
	name := params["filename"]
	if name == "" {
		return "", errors.New("a folder part names no file path")
	}
	if strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("file path %q is not a relative slash-separated path", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("file path %q has an empty, \".\" or \"..\" segment", name)
		}
	}
	return name, nil
}

// writeFolderPart writes one part at rel under root, after asserting the
// joined path stays strictly under root (lexically and through every existing
// component).
func writeFolderPart(root, rel string, part *multipart.FileHeader) error {
	target, err := safepath.Join(root, rel)
	if err != nil {
		return fmt.Errorf("file path %q: %w", rel, err)
	}
	if target == root || !strings.HasPrefix(target, root+string(os.PathSeparator)) {
		return fmt.Errorf("file path %q does not name a file under the upload", rel)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("file %q: %w", rel, err)
	}
	src, err := part.Open()
	if err != nil {
		return fmt.Errorf("open part %q: %w", rel, err)
	}
	defer src.Close()
	dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("file %q: %w", rel, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("write %q: %w", rel, err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("write %q: %w", rel, err)
	}
	return nil
}
