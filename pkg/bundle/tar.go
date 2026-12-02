package bundle

import (
	"archive/tar"
	"archive/zip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/internal/safepath"
)

// defaultMaxBundleBytes is the upper bound on the total uncompressed
// size of a bundle archive. Configurable via ITERION_BUNDLE_MAX_BYTES.
const defaultMaxBundleBytes = 256 * 1024 * 1024 // 256 MiB

// defaultMaxBundleEntries caps the number of archive entries to defuse
// archives that try to exhaust inode limits via many tiny files.
const defaultMaxBundleEntries = 10000

// MaxPathSegments and MaxPathBytes bound every path bound for the bot
// store: a key of a stored bundle (pkg/botsource) and an archive entry's
// name in a store-bound extraction (ExtractLimits.MaxPathSegments), before
// anything is created for it. A local bundle (Open, ExtractArchive, PackDir)
// is not held to them. The catalog's deepest path has 4 directory levels and
// 65 bytes. These two constants are the place to raise the bound.
const (
	MaxPathSegments = 16
	MaxPathBytes    = 512
)

// CheckPathBounds refuses a slash-separated bundle path with more than
// MaxPathSegments segments or more than MaxPathBytes bytes. A trailing
// slash (a ZIP directory entry) is not a segment.
func CheckPathBounds(name string) error {
	return checkPathBounds(name, MaxPathSegments, MaxPathBytes)
}

func checkPathBounds(name string, maxSegments, maxBytes int) error {
	if len(name) > maxBytes {
		return fmt.Errorf("path of %d bytes is over the %d-byte limit (MaxPathBytes): %.64q…", len(name), maxBytes, name)
	}
	if n := strings.Count(strings.TrimRight(name, "/"), "/") + 1; n > maxSegments {
		return fmt.Errorf("path of %d segments is over the %d-segment limit (MaxPathSegments): %q", n, maxSegments, name)
	}
	return nil
}

// ExtractLimits bounds one archive extraction. MaxBytes, MaxFiles and
// MaxEntries must be positive; the other fields are optional, and their zero
// value bounds nothing.
type ExtractLimits struct {
	// MaxBytes caps the sum of the bytes written, over every file.
	MaxBytes int64
	// MaxFiles caps the files written.
	MaxFiles int
	// MaxEntries caps the archive entries read: files, directories and the
	// drafts left out alike — the entries Skip leaves out excepted.
	MaxEntries int
	// MaxPathSegments and MaxPathBytes bound each entry's name; zero leaves
	// the bound off.
	MaxPathSegments int
	MaxPathBytes    int
	// Skip leaves an entry out of the extraction before it is counted: it is
	// neither written nor counted against MaxFiles, MaxEntries or the path
	// bounds. Nil skips nothing.
	Skip func(name string) bool
	// MaxSkippedBytes caps what a tar.gz stream inflates beyond the file
	// bodies it writes: the entries Skip and the draft rule leave out, and
	// every header with its long-name and PAX records, as the decompressed
	// stream yields them. The extraction stops once they pass it, and the
	// stream never yields more than MaxBytes + MaxSkippedBytes. Zero leaves
	// it unbounded. A zip archive reads no body it leaves out.
	MaxSkippedBytes int64
}

// DefaultExtractLimits are the caps Open and ExtractArchive apply:
// ITERION_BUNDLE_MAX_BYTES and ITERION_BUNDLE_MAX_ENTRIES (which bounds
// files and entries alike), else 256 MiB and 10000 entries.
func DefaultExtractLimits() ExtractLimits {
	entries := envInt("ITERION_BUNDLE_MAX_ENTRIES", defaultMaxBundleEntries)
	return ExtractLimits{
		MaxBytes:   envInt64("ITERION_BUNDLE_MAX_BYTES", defaultMaxBundleBytes),
		MaxFiles:   entries,
		MaxEntries: entries,
	}
}

// extractLimits captures the resolved caps and destination for one
// extraction, plus the running counters shared across entries.
type extractLimits struct {
	ExtractLimits
	absDest string

	totalBytes int64
	entries    int
	written    int
	// stream meters a tar stream's decompressed bytes when MaxSkippedBytes
	// is set; nil otherwise.
	stream *meteredReader
}

func newExtractLimits(dest string, limits ExtractLimits) (*extractLimits, error) {
	if limits.MaxBytes <= 0 || limits.MaxFiles <= 0 || limits.MaxEntries <= 0 {
		return nil, fmt.Errorf("bundle: extraction limits must be positive (got MaxBytes=%d MaxFiles=%d MaxEntries=%d)", limits.MaxBytes, limits.MaxFiles, limits.MaxEntries)
	}
	if limits.MaxPathSegments < 0 || limits.MaxPathBytes < 0 || limits.MaxSkippedBytes < 0 {
		return nil, fmt.Errorf("bundle: optional extraction limits must not be negative (got MaxPathSegments=%d MaxPathBytes=%d MaxSkippedBytes=%d)", limits.MaxPathSegments, limits.MaxPathBytes, limits.MaxSkippedBytes)
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return nil, fmt.Errorf("bundle: resolve dest %s: %w", dest, err)
	}
	if err := os.MkdirAll(absDest, 0o700); err != nil {
		return nil, fmt.Errorf("bundle: mkdir %s: %w", absDest, err)
	}
	return &extractLimits{ExtractLimits: limits, absDest: absDest}, nil
}

// extractTarGz extracts a gzip-decompressed tar stream into dest. The
// caller is responsible for gzip-decompressing the input — extractTarGz
// reads raw tar bytes. This is the legacy (tar.gz) bundle format, kept
// for backward compatibility; new bundles are ZIP (see extractZip).
//
// Safety guards:
//   - rejects paths containing ".." or absolute components;
//   - rejects symlinks (and other non-Reg/Dir types);
//   - rejects entries whose resolved path escapes dest;
//   - enforces total bytes and entry count caps.
//
// Returns the number of regular files written.
func extractTarGz(r io.Reader, dest string, limits ExtractLimits) (int, error) {
	lim, err := newExtractLimits(dest, limits)
	if err != nil {
		return 0, err
	}
	if lim.MaxSkippedBytes > 0 {
		// Bytes not written are bounded by MaxSkippedBytes, written ones by
		// MaxBytes: the stream never yields more than both, whatever a
		// header or a long-name record claims.
		lim.stream = &meteredReader{r: r, limit: lim.MaxBytes + lim.MaxSkippedBytes}
		r = lim.stream
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, errStreamPastLimit) {
			return lim.written, lim.skippedOverflow("the next entry")
		}
		if err != nil {
			return lim.written, fmt.Errorf("bundle: read tar entry: %w", err)
		}
		// Next inflated this entry's headers, long-name and PAX records
		// included, and the padding of the one before.
		if err := lim.checkSkipped(hdr.Name); err != nil {
			return lim.written, err
		}
		if err := safeName(hdr.Name); err != nil {
			return lim.written, err
		}
		if lim.skips(hdr.Name) {
			if err := lim.readPast(hdr.Name, tr); err != nil {
				return lim.written, err
			}
			continue
		}
		if err := lim.countEntry(hdr.Name); err != nil {
			return lim.written, err
		}
		if err := lim.checkPathBounds(hdr.Name); err != nil {
			return lim.written, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			// A directory entry creates nothing (see extractZip): the
			// extracted tree is its files' alone.
			continue
		case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // TypeRegA marks regular files in legacy tar archives we must still read
			if IsDraftEntry(hdr.Name, false) {
				// An author document never leaves an archive (see
				// extractZip).
				if err := lim.readPast(hdr.Name, tr); err != nil {
					return lim.written, err
				}
				continue
			}
			if err := lim.writeFile(hdr.Name, fileMode(hdr.Mode), hdr.Size, tr); err != nil {
				return lim.written, err
			}
		default:
			return lim.written, fmt.Errorf("bundle: unsupported entry type %q for %s (only regular files and directories allowed)", string(hdr.Typeflag), hdr.Name)
		}
	}
	return lim.written, nil
}

// extractZip extracts a ZIP archive (read via archive/zip, which needs a
// ReaderAt + size) into dest. This is the current `.botz` format. It
// applies the same path-traversal / size / symlink / cap guards as
// extractTarGz. Returns the number of regular files written.
func extractZip(zr *zip.Reader, dest string, limits ExtractLimits) (int, error) {
	lim, err := newExtractLimits(dest, limits)
	if err != nil {
		return 0, err
	}
	for _, zf := range zr.File {
		name := zf.Name
		if err := safeName(name); err != nil {
			return lim.written, err
		}
		if lim.skips(name) {
			continue // no body is read: a zip entry is opened only to be written
		}
		if err := lim.countEntry(name); err != nil {
			return lim.written, err
		}
		if err := lim.checkPathBounds(name); err != nil {
			return lim.written, err
		}
		mode := zf.Mode()
		// Directory entries carry a trailing slash by ZIP convention. They
		// create nothing: the directories of the extracted tree are the
		// parents of its files (writeFile), so the tree is a function of the
		// files alone — the content the hash sees — and two archives that
		// hash alike land the same tree in the shared cache slot whichever
		// is opened first. A directory whose only member was left out (a
		// draft) does not survive as an empty directory the bundle then
		// reads as a resource (prompts/, skills/).
		if strings.HasSuffix(name, "/") || mode.IsDir() {
			continue
		}
		if mode&os.ModeSymlink != 0 {
			return lim.written, fmt.Errorf("bundle: symlinks not allowed (%s)", name)
		}
		if !mode.IsRegular() {
			return lim.written, fmt.Errorf("bundle: unsupported entry type for %s (only regular files and directories allowed)", name)
		}
		if IsDraftEntry(name, false) {
			// An author document never leaves an archive: one packed before
			// the rule, or by hand, may carry a draft, and the extracted tree
			// has to be a function of the content hash — which does not see
			// drafts — because Open shares one cache slot between every
			// archive that hashes alike. Not written, not counted as written.
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return lim.written, fmt.Errorf("bundle: open zip entry %s: %w", name, err)
		}
		// zf.UncompressedSize64 is advisory (a crafted archive may lie),
		// so writeFile bounds the copy by the remaining byte budget and
		// stops as soon as the cap is exceeded.
		writeErr := lim.writeFile(name, fileMode(int64(mode.Perm())), int64(zf.UncompressedSize64), rc)
		_ = rc.Close()
		if writeErr != nil {
			return lim.written, writeErr
		}
	}
	return lim.written, nil
}

func (lim *extractLimits) countEntry(name string) error {
	lim.entries++
	if lim.entries > lim.MaxEntries {
		return fmt.Errorf("bundle: the archive has more than %d entries (MaxEntries), at %q", lim.MaxEntries, name)
	}
	return nil
}

// skips reports whether the extraction's Skip leaves name out.
func (lim *extractLimits) skips(name string) bool {
	return lim.Skip != nil && lim.Skip(name)
}

// errStreamPastLimit is a meteredReader's refusal to yield past its limit.
var errStreamPastLimit = errors.New("bundle: decompressed stream past its limit")

// meteredReader counts the bytes r yields and yields none past limit.
type meteredReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (m *meteredReader) Read(p []byte) (int, error) {
	if m.n >= m.limit {
		return 0, errStreamPastLimit
	}
	if rest := m.limit - m.n; int64(len(p)) > rest {
		p = p[:rest]
	}
	n, err := m.r.Read(p)
	m.n += int64(n)
	return n, err
}

// readPast reads through the body of an entry the extraction leaves out, so
// what it inflates is charged to that entry under MaxSkippedBytes, when it
// is set.
func (lim *extractLimits) readPast(name string, body io.Reader) error {
	if lim.stream == nil {
		return nil
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		if errors.Is(err, errStreamPastLimit) {
			return lim.skippedOverflow(fmt.Sprintf("%q", name))
		}
		return fmt.Errorf("bundle: read past %s: %w", name, err)
	}
	return lim.checkSkipped(name)
}

// checkSkipped refuses the extraction once the bytes the stream yielded
// beyond the file bodies written pass MaxSkippedBytes.
func (lim *extractLimits) checkSkipped(name string) error {
	if lim.stream == nil || lim.stream.n-lim.totalBytes <= lim.MaxSkippedBytes {
		return nil
	}
	return lim.skippedOverflow(fmt.Sprintf("%q", name))
}

func (lim *extractLimits) skippedOverflow(at string) error {
	return fmt.Errorf("bundle: the archive inflates more than %d bytes beyond the files written — entries left out, headers and long names (MaxSkippedBytes), at %s", lim.MaxSkippedBytes, at)
}

// checkPathBounds applies the extraction's path bounds, when they are set.
func (lim *extractLimits) checkPathBounds(name string) error {
	maxSegments, maxBytes := lim.MaxPathSegments, lim.MaxPathBytes
	if maxSegments == 0 && maxBytes == 0 {
		return nil
	}
	if maxSegments == 0 {
		maxSegments = math.MaxInt
	}
	if maxBytes == 0 {
		maxBytes = math.MaxInt
	}
	if err := checkPathBounds(name, maxSegments, maxBytes); err != nil {
		return fmt.Errorf("bundle: %w", err)
	}
	return nil
}

// writeFile writes one regular-file entry. declaredSize is the archive's
// claimed uncompressed size (used for the up-front budget check); the
// actual bytes copied are bounded by the remaining budget so a lying
// header cannot exhaust disk.
func (lim *extractLimits) writeFile(name string, mode os.FileMode, declaredSize int64, src io.Reader) error {
	if lim.written >= lim.MaxFiles {
		return fmt.Errorf("bundle: the archive has more than %d files to write (MaxFiles), at %q", lim.MaxFiles, name)
	}
	target, err := safeJoin(lim.absDest, name)
	if err != nil {
		return err
	}
	remaining := lim.MaxBytes - lim.totalBytes
	if declaredSize > remaining {
		return fmt.Errorf("bundle: the files written add up to more than %d bytes (MaxBytes), at %q", lim.MaxBytes, name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("bundle: mkdir parent %s: %w", filepath.Dir(target), err)
	}
	// O_TRUNC because we may be extracting into a cache dir that was
	// partially populated by an earlier failed run; we want the new
	// bytes, not an append. O_NOFOLLOW closes the TOCTOU gap between
	// assertNoEscapingSymlink (which checks at safeJoin time) and this
	// open — a process with write access to the destination dir could
	// otherwise drop a symlink at `target` in the interim and redirect
	// the write out of the dest.
	f, err := openFileNoFollow(target, mode)
	if err != nil {
		return fmt.Errorf("bundle: create %s: %w", target, err)
	}
	// Copy at most remaining+1 bytes so an over-long body (header lied
	// about its size) is detected rather than silently truncated.
	n, copyErr := io.CopyN(f, src, remaining+1)
	closeErr := f.Close()
	if errors.Is(copyErr, errStreamPastLimit) {
		return lim.skippedOverflow(fmt.Sprintf("%q", name))
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		return fmt.Errorf("bundle: write %s: %w", target, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("bundle: close %s: %w", target, closeErr)
	}
	if n > remaining {
		return fmt.Errorf("bundle: the files written add up to more than %d bytes (MaxBytes), at %q", lim.MaxBytes, name)
	}
	lim.totalBytes += n
	lim.written++
	return nil
}

// safeName checks an archive entry name for the simple bans (absolute
// paths, "..", non-portable separators) before any filesystem operation,
// whether the entry is extracted or skipped.
func safeName(name string) error {
	if err := safepath.GuardName(name); err != nil {
		return fmt.Errorf("bundle: %w", err)
	}
	return nil
}

// collectContentHash walks an extracted bundle directory and computes the
// stable, format-independent content hash (see contentHasher): the sorted
// sequence of (relative-path, file-bytes). Because the writer (PackDir)
// hashes the same logical content from the source tree, a freshly-packed
// ZIP bundle and a legacy tar.gz bundle holding identical files produce
// the same hash.
func collectContentHash(dir string) (string, error) {
	var files []string
	walkErr := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		// The extraction-side walker applies the packer's draft rule too,
		// so the two hash walkers agree on any tree: an extracted tree —
		// where no draft was written — hashes as the packer hashed its
		// source, and a tree with a draft on disk hashes as one without.
		if IsDraftEntry(rel, false) {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if walkErr != nil {
		return "", fmt.Errorf("bundle: hash walk %s: %w", dir, walkErr)
	}
	sort.Strings(files)

	hasher := newContentHasher()
	for _, rel := range files {
		hasher.AddFile(rel)
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", fmt.Errorf("bundle: hash open %s: %w", rel, err)
		}
		_, copyErr := io.Copy(hasher, f)
		_ = f.Close()
		if copyErr != nil {
			return "", fmt.Errorf("bundle: hash read %s: %w", rel, copyErr)
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// safeJoin joins root and rel and verifies the result stays under root —
// lexically, and through every existing component of the path. The shared
// rules live in internal/safepath: a bundle and a sandbox export read names
// chosen by someone else, and one copy of that reasoning is enough.
func safeJoin(root, rel string) (string, error) {
	abs, err := safepath.Join(root, rel)
	if err != nil {
		return "", fmt.Errorf("bundle: %w", err)
	}
	return abs, nil
}

// fileMode masks the supplied mode to the subset we permit on disk.
// Archive headers can carry sticky/suid bits; bundles must not. We also
// strip group/other bits (& 0o700): bundle files (skills, recipes, the
// .bot) are read by the iterion process only, so a world-readable
// extraction would expose potentially-sensitive prompts to other UIDs on
// a shared host.
func fileMode(m int64) os.FileMode {
	return os.FileMode(m) & 0o700
}

func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envInt64(name string, def int64) int64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
