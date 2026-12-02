package botsource

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/bundle"
)

// Materialize writes a bundle file map under dir, creating it if needed.
// It is ALL-OR-NOTHING: the first unsafe path, mkdir or write failure
// aborts with an explicit error and removes everything written under dir,
// so a caller can never operate on a silently partial tree (a bundle
// missing one skill still "works" while doing the wrong thing). Every key
// is re-validated against the same traversal rules Validate enforces at
// write time — defense in depth for a row persisted by an older build.
func Materialize(dir string, files map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("botsource: materialize %s: %w", dir, err)
	}
	for rel, content := range files {
		if err := safeBundlePath(rel); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
		if bundle.IsDraftEntry(rel, false) {
			// A row persisted before the rule may carry a draft: it is not
			// materialised — the store holds what launches, and ReadBundleDir
			// would not carry it back. The two stay inverses on what launches.
			continue
		}
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			_ = os.RemoveAll(dir)
			return fmt.Errorf("botsource: materialize %s: %w", rel, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			_ = os.RemoveAll(dir)
			return fmt.Errorf("botsource: materialize %s: %w", rel, err)
		}
	}
	return nil
}

// MaterializeStored materializes a stored row's files: Materialize, once the
// store's path bounds (storePathBounds) accept every key — a row stored
// before the bounds is refused at materialization as Validate refuses it on
// write. Nothing is written when a key is past them.
func MaterializeStored(dir string, files map[string]string) error {
	for rel := range files {
		if err := storePathBounds(rel); err != nil {
			return err
		}
	}
	return Materialize(dir, files)
}

// ReadLimits bounds one ReadBundleDir walk: MaxBytes of paths and contents
// together, MaxFiles files. Both must be positive.
type ReadLimits struct {
	MaxBytes int
	MaxFiles int
}

// StoreReadLimits are the store's own bounds (MaxBundleBytes,
// MaxBundleFiles), what Validate accepts: every walk whose map is bound for
// the store reads under them.
var StoreReadLimits = ReadLimits{MaxBytes: MaxBundleBytes, MaxFiles: MaxBundleFiles}

// ReadBundleDir is Materialize's inverse on what launches — a draft a
// persisted row still carries is neither materialised nor read back: it
// walks a bundle directory into the path→content map the store persists. One
// definition of "what a bundle dir contains" shared by the CLI push, the
// server-side fork-from-catalog and import, and the assistant's compile gate
// on a local bundle, so they cannot drift: skips the generated trees, Go test
// files, author documents and OS litter (skipBundleEntry), refuses non-UTF-8
// content explicitly (the store carries JSON text — a binary file would be
// corrupted, not stored).
//
// It never follows a symlink: a link, to a file or a directory, is refused
// by name, and so is any other entry that is not a regular file. It reads no
// more than limits allow: each file's size is read from its directory entry
// before its content, and a running total of paths and contents past
// limits.MaxBytes, or a file past limits.MaxFiles, stops the walk. A caller
// bound for the store passes StoreReadLimits.
func ReadBundleDir(dir string, limits ReadLimits) (map[string]string, error) {
	if limits.MaxBytes <= 0 || limits.MaxFiles <= 0 {
		return nil, fmt.Errorf("botsource: read limits must be positive (got %+v)", limits)
	}
	files := map[string]string{}
	total := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		skipDir, skipFile := skipBundleEntry(d)
		if skipDir {
			return filepath.SkipDir
		}
		if skipFile || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		if err := regularBundleEntry(rel, d); err != nil {
			return err
		}
		if len(files) >= limits.MaxFiles {
			return fmt.Errorf("botsource: the bundle has more than %d files, over the %d-file limit", limits.MaxFiles, limits.MaxFiles)
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		remaining := limits.MaxBytes - total - len(rel)
		if info.Size() > int64(remaining) {
			return fmt.Errorf("botsource: the bundle is over the %d-byte limit at %s", limits.MaxBytes, rel)
		}
		b, berr := readAtMost(p, remaining, limits.MaxBytes)
		if berr != nil {
			return fmt.Errorf("botsource: %s: %w", rel, berr)
		}
		if !utf8.Valid(b) {
			return fmt.Errorf("botsource: %s is not UTF-8 text — binary files cannot be stored in a bot source, which holds text only", rel)
		}
		total += len(rel) + len(b)
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// regularBundleEntry refuses a walked entry that is not a regular file: a
// symlink (whatever it points at) or a device, socket or pipe. d.Type()
// comes from the directory listing, so a link is seen as a link, never as
// its target.
func regularBundleEntry(rel string, d fs.DirEntry) error {
	switch t := d.Type(); {
	case t&fs.ModeSymlink != 0:
		return fmt.Errorf("botsource: %s is a symlink — a bundle holds regular files only, and a link is never followed", rel)
	case !t.IsRegular():
		return fmt.Errorf("botsource: %s is not a regular file (%s) — a bundle holds regular files only", rel, t.Type())
	}
	return nil
}

// readAtMost reads the file at p, refusing it when it holds more than limit
// bytes — a file grown since its size was read included. bundleLimit is the
// walk's byte limit, the one the refusal names.
func readAtMost(p string, limit, bundleLimit int) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("over the %d-byte bundle limit", bundleLimit)
	}
	return b, nil
}

// ExecutableFiles lists the bundle-relative paths (same walk + skip rules
// as ReadBundleDir: skipBundleEntry) whose mode carries an execute bit. The
// path→content map drops file modes — Materialize writes everything 0o644 —
// so a bundle shipping an executable helper round-trips with the +x bit gone
// and a tool node invoking it fails on permission denied. Push surfaces warn
// from this list instead of failing silently at run time. A symlink is not
// listed: its mode is the link's, and ReadBundleDir refuses it.
func ExecutableFiles(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		skipDir, skipFile := skipBundleEntry(d)
		if skipDir {
			return filepath.SkipDir
		}
		if skipFile || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil //nolint:nilerr // advisory walk: an unreadable entry just isn't listed
		}
		if info.Mode()&0o111 != 0 {
			if rel, rerr := filepath.Rel(dir, p); rerr == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return out
}

// skipBundleEntry is the one rule for what the store's walkers leave
// behind — ReadBundleDir and ExecutableFiles describe the same bundle, so
// they walk by the same rule (skipBundleName), and a store-bound archive
// extraction skips by it too (SkipArchivePath).
func skipBundleEntry(d fs.DirEntry) (skipDir, skipFile bool) {
	if !skipBundleName(d.Name(), d.IsDir()) {
		return false, false
	}
	return d.IsDir(), !d.IsDir()
}

// skipBundleName reports whether a bundle entry of that base name is left
// out of the store: the run store and the generated trees as whole
// subtrees, Go test files, author documents and operating-system litter as
// files (bundle.IsDraftEntry: a draft is never a member of the bundle, and a
// warning about one would name a file the store never receives; .DS_Store
// and Thumbs.db are binary files the desktop writes into every folder it
// shows, and would refuse the whole bundle as non-UTF-8).
//
// .iterion and .git are left out whether they are a directory or a file:
// operator-owned run storage may be a symlink, and a submodule or a linked
// worktree holds a .git FILE naming its git directory — git state either
// way, never bundle content.
func skipBundleName(name string, isDir bool) bool {
	switch name {
	case ".iterion", ".git":
		return true
	}
	if isDir {
		switch name {
		// Generated / artifact trees that live INSIDE real bundle dirs:
		// devbox regenerates .devbox/ next to a bot's devbox.json, and a
		// dogfood run leaves .iterion/ run state — pushing either ships
		// run inputs into the deployment-wide store (or fails on the
		// first non-UTF-8 blob, naming a file the operator never meant
		// to push).
		case ".devbox", "node_modules", "__pycache__":
			return true
		}
		return false
	}
	switch name {
	case ".DS_Store", "Thumbs.db":
		return true
	}
	return strings.HasSuffix(name, "_test.go") || bundle.IsDraftEntry(name, false)
}

// SkipArchivePath is skipBundleEntry on a slash-separated archive entry
// name: an entry under a skipped directory, or a skipped file, is one
// ReadBundleDir would not read back from the extracted tree. A store-bound
// extraction (ArchiveLimits) neither writes nor counts it. A trailing slash
// marks a directory entry.
func SkipArchivePath(name string) bool {
	isDir := strings.HasSuffix(name, "/")
	segs := strings.Split(strings.TrimSuffix(name, "/"), "/")
	for i, seg := range segs {
		if skipBundleName(seg, isDir || i < len(segs)-1) {
			return true
		}
	}
	return false
}

// Digest returns the sha256 hex digest of the bundle content, computed
// over the sorted (path, content) pairs — the provenance record the audit
// log and `admin bots show` carry so "what exactly is deployed" has a
// stable, comparable answer.
func Digest(files map[string]string) string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		// Length-prefix both fields so (path, content) pairs cannot collide
		// across boundaries.
		fmt.Fprintf(h, "%d:%s%d:", len(p), p, len(files[p]))
		h.Write([]byte(files[p]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IsPlatform reports whether a tenant id is the platform sentinel.
func IsPlatform(tenantID string) bool {
	return strings.TrimSpace(tenantID) == PlatformTenantID
}
