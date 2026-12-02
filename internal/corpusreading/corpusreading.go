// Package corpusreading reads the committed corpus the way internal/mdcode's
// four first-party readers do — every tracked .md, .yaml and .yml outside the
// skipped trees that git does not mark linguist-generated, hashed under
// mdcode.Mask and mdcode.FenceScanner.Code — and
// keeps the golden internal/mdcode's witness pins it against. A pin is keyed
// by the hash of the content it was read from: a file whose content is
// unchanged must read as pinned, a file edited since the pin is not checked,
// so an ordinary doc edit moves no golden line and only a reader change
// does. One implementation serves the witness, `task corpus:reading`, and the
// release cut, which re-pins the whole corpus from release-it's
// before:git:beforeRelease hook — the golden's periodic re-pin.
package corpusreading

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/internal/mdcode"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
)

// Golden is the pinned reading, relative to the repository root.
const Golden = "internal/mdcode/testdata/committed-reading.txt"

// goldenPrefix keeps the golden's paths in the form its witness has always
// written: relative to internal/mdcode, the directory the test runs in.
const goldenPrefix = "../../"

// skippedDirs are never walked, wherever they sit: vendored and installed
// trees, sibling worktrees and clones, run state, test fixtures, and the
// dispatcher catalogue's sync output (pkg/cli/templates/dispatch_bots/,
// spliced from bots/ at build time).
var skippedDirs = map[string]bool{
	".git": true, "vendor": true, "node_modules": true, ".repos": true,
	".works": true, ".claude": true, ".iterion": true, "testdata": true,
	"dispatch_bots": true,
}

// Entry is one file's reading, keyed by the content it was read from.
type Entry struct {
	Path    string   // slash-separated, relative to the repository root
	Content [32]byte // sha256 of the bytes the walk read: the key the pin holds for
	Mask    [32]byte // sha256 of mdcode.Mask over the body
	Code    [32]byte // sha256 of the per-line FenceScanner.Code verdicts, '1' or '0'
}

// Reading is the entry's reading: the two hashes, hex, space-separated.
func (e Entry) Reading() string {
	return fmt.Sprintf("%x %x", e.Mask, e.Code)
}

// InCorpus reports whether a root-relative slash path has a pinned extension
// and sits under no skipped tree: the files the golden reads, when the index
// carries them and git does not mark them generated.
func InCorpus(rel string) bool {
	switch filepath.Ext(rel) {
	case ".md", ".yaml", ".yml":
	default:
		return false
	}
	dirs := strings.Split(rel, "/")
	for _, dir := range dirs[:len(dirs)-1] {
		if skippedDirs[dir] {
			return false
		}
	}
	return true
}

// Read returns the reading of every tracked .md, .yaml and .yml under root
// outside the skipped trees, in filepath.WalkDir order — the order the golden
// is written in. A file the index does not carry is not part of the committed
// corpus: the release cut runs scripts/build.sh before its hook, and a plain
// filesystem walk would pin whatever the build or a local draft left behind.
func Read(root string) ([]Entry, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve the corpus root: %w", err)
	}
	tracked, err := gitPaths(root, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	var candidates []string
	for rel := range tracked {
		if InCorpus(rel) {
			candidates = append(candidates, rel)
		}
	}
	generated, err := generatedPaths(root, candidates)
	if err != nil {
		return nil, err
	}
	var out []Entry
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !InCorpus(rel) || !tracked[rel] || generated[rel] {
			return nil
		}
		if strings.ContainsAny(rel, "\n\r") {
			return fmt.Errorf("%q cannot be pinned: the golden is line-oriented", rel)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out = append(out, readingOf(rel, body))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk the corpus under %s: %w", root, err)
	}
	return out, nil
}

// gitPaths runs a git listing under root that prints NUL-separated paths and
// returns them as a set.
func gitPaths(root string, args ...string) (map[string]bool, error) {
	cmd := exec.Command("git", gitlib.NoRunHooks(append([]string{"-C", root}, args...)...)...)
	cmd.Env = gitlib.SanitizeEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s in %s: %v: %s", strings.Join(args, " "), root, err, strings.TrimSpace(stderr.String()))
	}
	set := map[string]bool{}
	for _, p := range strings.Split(stdout.String(), "\x00") {
		if p != "" {
			set[p] = true
		}
	}
	return set, nil
}

// generatedPaths returns the candidates git marks linguist-generated in
// .gitattributes (set, or =true). A generated file's reading moves with every
// regeneration — the repository maps move on nearly every landing — so a pin
// on it pins churn, not a reader's verdict, and makes every change that
// regenerates the file collide with the next one on the same golden line in
// the merge queue. The declaration lives in .gitattributes, where GitHub
// reads it as well.
func generatedPaths(root string, candidates []string) (map[string]bool, error) {
	generated := map[string]bool{}
	if len(candidates) == 0 {
		return generated, nil
	}
	cmd := exec.Command("git", gitlib.NoRunHooks("-C", root, "check-attr", "-z", "--stdin", "linguist-generated")...)
	cmd.Env = gitlib.SanitizeEnv(os.Environ())
	cmd.Stdin = strings.NewReader(strings.Join(candidates, "\x00") + "\x00")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git check-attr linguist-generated in %s: %v: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 {
		return generated, nil
	}
	// -z prints path, attribute and value, each NUL-terminated.
	fields := strings.Split(strings.TrimSuffix(stdout.String(), "\x00"), "\x00")
	if len(fields)%3 != 0 {
		return nil, fmt.Errorf("git check-attr in %s answered %d field(s), not path/attribute/value triplets", root, len(fields))
	}
	for i := 0; i+2 < len(fields); i += 3 {
		switch fields[i+2] {
		case "set", "true":
			generated[fields[i]] = true
		}
	}
	return generated, nil
}

func readingOf(path string, body []byte) Entry {
	var f mdcode.FenceScanner
	var code []byte
	for _, line := range mdcode.Lines(string(body)) {
		if f.Code(line) {
			code = append(code, '1')
		} else {
			code = append(code, '0')
		}
	}
	return Entry{
		Path:    path,
		Content: sha256.Sum256(body),
		Mask:    sha256.Sum256([]byte(mdcode.Mask(string(body)))),
		Code:    sha256.Sum256(code),
	}
}

// Format renders entries as the golden: one "content mask code path" line
// per file, in the order given — Read's walk order.
func Format(entries []Entry) []byte {
	var b bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&b, "%x %s %s%s\n", e.Content, e.Reading(), goldenPrefix, e.Path)
	}
	return b.Bytes()
}

// walkLess orders two root-relative slash paths as filepath.WalkDir visits
// them: component by component, so docs/inner.md comes before docs.md.
func walkLess(a, b string) bool {
	return slices.Compare(strings.Split(a, "/"), strings.Split(b, "/")) < 0
}

// Parse reads a golden as the generator writes it: each line three 64-digit
// lowercase hex hashes (content, mask, code) and a path, which may itself
// hold spaces; every line newline-terminated; the paths strictly in walk
// order. A path pinned twice is refused, since the second pin would silently
// win; a golden out of order is refused, since the next rewrite would move
// lines no pin changed.
func Parse(data []byte) ([]Entry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		return nil, fmt.Errorf("the golden does not end with a newline")
	}
	var out []Entry
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		parts := strings.SplitN(line, " ", 4)
		if len(parts) != 4 || strings.Contains(line, "\r") {
			return nil, fmt.Errorf("golden line %d %q is not three hashes and a path", i+1, line)
		}
		var e Entry
		for j, dst := range []*[32]byte{&e.Content, &e.Mask, &e.Code} {
			if !decodeHash(parts[j], dst) {
				return nil, fmt.Errorf("golden line %d %q is not three hashes and a path", i+1, line)
			}
		}
		path, ok := strings.CutPrefix(parts[3], goldenPrefix)
		if !ok || path == "" {
			return nil, fmt.Errorf("golden path %q does not start with %q", parts[3], goldenPrefix)
		}
		e.Path = path
		if n := len(out); n > 0 {
			switch prev := out[n-1].Path; {
			case prev == path:
				return nil, fmt.Errorf("golden pins %s twice", path)
			case !walkLess(prev, path):
				return nil, fmt.Errorf("golden line %d pins %s after %s, out of the walk's order", i+1, path, prev)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

func decodeHash(s string, dst *[32]byte) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.Decode(dst[:], []byte(s))
	return err == nil
}

// MinCheckedPercent is the floor of the witness: the share of the walked
// files, plus the pins the walk no longer reads, that must read against a
// pin whose content is unchanged. Edited, new and departed files are not
// checked, so without a floor the pins would decay, edit after edit, into a
// vacuous pass. A pin the walk no longer reads counts against it — and one
// git still tracks is refused on its own (Verdict.Unreached): a walk that
// shrinks cannot pass by checking only what is left. The release cut re-pins the
// whole corpus; between two cuts the drift peaked at 63 of the ~1070 files
// (6 %) over the last 40 releases, and a whole week of main with no cut moves
// about 225 (21 %). 75 % tolerates more than a week without any re-pin and
// still checks about 800 files on every run.
const MinCheckedPercent = 75

// Verdict is the walk's reading set against the golden's pins.
type Verdict struct {
	Walked  int      // files the walk read
	Checked int      // pinned, content unchanged, reading unchanged
	Moved   []string // pinned, content unchanged, reading moved: the readers changed their verdict
	Edited  []string // pinned, content changed since the pin: not checked
	New     []string // walked, not pinned: not checked
	Gone    []string // pinned, no longer in the tree
	// Renamed are walked files no pin names whose content a gone pin holds:
	// a move (`git mv`) keeps the bytes, and a reading depends on the bytes
	// alone, so the gone pin witnesses the file at its new path. Each counts
	// as checked, or as moved when it reads differently.
	Renamed []string
	// Unreached are pinned files git still tracks, and the working tree
	// still holds, that the walk no longer reads: the walk shrank (a tree
	// newly skipped, a file newly marked generated), which a check over what
	// is left would never see.
	Unreached []string
}

// TrackedInTree returns the paths the index under root carries whose file
// the working tree still holds. A file deleted but not yet staged (`rm`
// before `git rm`), or left out of a sparse checkout, is gone from what the
// walk can read, not a walk that shrank.
func TrackedInTree(root string) (map[string]bool, error) {
	tracked, err := gitPaths(root, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	for p := range tracked {
		_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			delete(tracked, p)
		case err != nil:
			return nil, fmt.Errorf("stat the tracked file %s: %w", p, err)
		}
	}
	return tracked, nil
}

// Compare sets entries against the pins. A pin holds for its content: a
// file whose bytes changed since the pin says nothing about the readers, a
// file whose bytes did not must read exactly as pinned. inTree is the
// tracked paths the working tree holds (TrackedInTree): a pin the walk
// misses is Unreached when its file is still there, Gone otherwise — unless
// a walked file no pin names carries its content, a rename.
func Compare(pins, entries []Entry, inTree map[string]bool) Verdict {
	byPath := make(map[string]Entry, len(pins))
	for _, p := range pins {
		byPath[p.Path] = p
	}
	v := Verdict{Walked: len(entries)}
	seen := make(map[string]bool, len(entries))
	var unpinned []Entry
	for _, e := range entries {
		seen[e.Path] = true
		p, ok := byPath[e.Path]
		switch {
		case !ok:
			unpinned = append(unpinned, e)
		case p.Content != e.Content:
			v.Edited = append(v.Edited, e.Path)
		case p.Mask != e.Mask || p.Code != e.Code:
			v.Moved = append(v.Moved, e.Path)
		default:
			v.Checked++
		}
	}
	goneByContent := map[[32]byte][]int{}
	for i, p := range pins {
		switch {
		case seen[p.Path]:
		case inTree[p.Path]:
			v.Unreached = append(v.Unreached, p.Path)
		default:
			goneByContent[p.Content] = append(goneByContent[p.Content], i)
		}
	}
	// A rename pairs a walked file with a gone pin of the same content, each
	// pin used once, both taken in order (walk order, pin order): the pairing
	// is the same on every run.
	renamedFrom := map[int]bool{}
	for _, e := range unpinned {
		idx := goneByContent[e.Content]
		if len(idx) == 0 {
			v.New = append(v.New, e.Path)
			continue
		}
		goneByContent[e.Content] = idx[1:]
		renamedFrom[idx[0]] = true
		v.Renamed = append(v.Renamed, e.Path)
		if p := pins[idx[0]]; p.Mask != e.Mask || p.Code != e.Code {
			v.Moved = append(v.Moved, e.Path)
		} else {
			v.Checked++
		}
	}
	for i, p := range pins {
		if !seen[p.Path] && !inTree[p.Path] && !renamedFrom[i] {
			v.Gone = append(v.Gone, p.Path)
		}
	}
	return v
}

// Err refuses a moved reading, and a check that reads too few pinned files
// to witness anything.
func (v Verdict) Err() error {
	var errs []error
	if len(v.Moved) > 0 {
		errs = append(errs, fmt.Errorf("the readers' verdict moved on %d file(s) whose content the golden pins unchanged: %s — internal/mdcode reads them differently now; if that is the change's point, re-pin deliberately (`task corpus:reading -- --write --accept-moved`) and review the moved lines", len(v.Moved), sample(v.Moved)))
	}
	if len(v.Unreached) > 0 {
		errs = append(errs, fmt.Errorf("the walk no longer reads %d pinned file(s) git still tracks: %s — a tree newly skipped or a file newly marked generated shrinks what the witness reads; if that is deliberate, re-pin: `task corpus:reading -- --write`", len(v.Unreached), sample(v.Unreached)))
	}
	// A moved reading was read against its pin too: the floor counts it, so
	// a reader change is named as one, not as a decayed golden. A pin the
	// walk no longer reads counts in the whole.
	read, whole := v.Checked+len(v.Moved), v.Walked+len(v.Gone)+len(v.Unreached)
	if v.Walked == 0 || read*100 < whole*MinCheckedPercent {
		errs = append(errs, fmt.Errorf("only %d of %d file(s) (%d walked, %d pinned but no longer walked) read against a pin whose content is unchanged, under the %d%% floor (%d edited since the pin, %d new) — the witness is decaying into a vacuous pass; re-pin: `task corpus:reading -- --write`", read, whole, v.Walked, len(v.Gone)+len(v.Unreached), MinCheckedPercent, len(v.Edited), len(v.New)))
	}
	return errors.Join(errs...)
}

// Summary is the verdict's counts, one line.
func (v Verdict) Summary() string {
	return fmt.Sprintf("%d of %d file(s) checked against their pin; %d renamed since the pin, read against it; %d edited and %d new since the pin, %d gone — not checked until the next re-pin; %d pinned and tracked but no longer walked", v.Checked, v.Walked, len(v.Renamed), len(v.Edited), len(v.New), len(v.Gone), len(v.Unreached))
}

// sample names at most 20 paths, then how many it left out.
func sample(paths []string) string {
	const shown = 20
	if len(paths) <= shown {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(paths[:shown], ", "), len(paths)-shown)
}

// Options configures Run. Without Write or Cut the run only checks.
type Options struct {
	Root string // repository root

	// Write re-pins the whole corpus: every file's current content and
	// reading. A doc edit does not need it; a golden below the floor does. A
	// golden that no longer parses — a merge conflict in it — is rebuilt from
	// the corpus, its moved readings judged against HEAD's golden; when HEAD's
	// does not parse either, the rebuild needs AcceptMoved.
	Write bool

	// AcceptMoved lets Write re-pin a reading that moved on a file whose
	// content the golden pins unchanged — a reader change. Without it Write
	// refuses, naming those files: buried among the edited files a re-pin
	// also moves, they would be one line in hundreds of the diff. It is
	// refused without Write, and with Cut.
	AcceptMoved bool

	// Cut is the release cut's rewrite, the golden's periodic re-pin: it
	// re-pins the whole corpus like Write, but refuses — aborting the cut —
	// a reading that moved on a file whose content the golden pins
	// unchanged: a reader change main carries without its re-pin is a change
	// nobody reviewed, and an unattended commit must not be the one to pin it.
	Cut bool

	Stdout io.Writer
}

// Run sets the corpus's reading against the golden. A check refuses what
// Verdict.Err refuses, and a golden that does not parse; Write refuses a
// moved reading unless AcceptMoved, and Cut refuses it always, along with a
// walk that shrank and a golden that does not parse. Write and Cut rewrite
// the golden in place (a sibling temporary file renamed over it); a golden
// that already matches byte for byte is left untouched. Corpus candidates
// the index does not carry yet are listed, since they are pinned only once
// added.
func Run(opts Options) error {
	if opts.AcceptMoved && (!opts.Write || opts.Cut) {
		return fmt.Errorf("--accept-moved applies to --write alone: it accepts a reader change into a reviewed re-pin, and the check and the release cut never re-pin one")
	}
	root, err := filepath.EvalSymlinks(opts.Root)
	if err != nil {
		return fmt.Errorf("resolve the repository root: %w", err)
	}
	entries, err := Read(root)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("the walk under %s reached no corpus file; refusing to read it as an empty corpus", root)
	}
	goldenPath := filepath.Join(root, filepath.FromSlash(Golden))
	old, err := os.ReadFile(goldenPath)
	if err != nil {
		// A missing golden means Root is not this repository's root; writing
		// one there would pin a corpus nothing checks.
		return fmt.Errorf("read the golden: %w", err)
	}
	if err := reportUntracked(root, opts.Stdout); err != nil {
		return err
	}
	pins, parseErr := Parse(old)
	switch {
	case parseErr != nil && opts.Write && !opts.Cut:
		// Rebuilt against nothing, every file would be new and a reader
		// change would re-pin unnamed. HEAD's golden is the baseline the
		// conflict started from: it names the moved readings as a parseable
		// golden would.
		headPins, headErr := headGolden(root)
		switch {
		case headErr == nil:
			fmt.Fprintf(opts.Stdout, "the golden does not parse (%v); rebuilding it from the corpus, its readings judged against HEAD's golden\n", parseErr)
			pins = headPins
		case opts.AcceptMoved:
			fmt.Fprintf(opts.Stdout, "the golden does not parse (%v), nor does HEAD's (%v); rebuilding it from the corpus with no baseline — every reading is accepted, review the whole diff\n", parseErr, headErr)
			pins = nil
		default:
			return fmt.Errorf("the golden does not parse (%v), nor does HEAD's (%v): a rebuild could not tell a reader change from an edit. Resolve the conflict by taking one side (`git checkout --ours %s` in a rebase keeps main's), or rebuild with `--write --accept-moved` and review the whole diff", parseErr, headErr, Golden)
		}
	case parseErr != nil:
		return fmt.Errorf("parse the golden %s: %w", Golden, parseErr)
	}
	inTree, err := TrackedInTree(root)
	if err != nil {
		return err
	}
	v := Compare(pins, entries, inTree)
	switch {
	case opts.Cut:
		if len(v.Unreached) > 0 {
			return fmt.Errorf("the walk no longer reads %d pinned file(s) git still tracks: %s — the walk shrank without a reviewed re-pin; land it through a reviewed change (`task corpus:reading -- --write`) before cutting", len(v.Unreached), sample(v.Unreached))
		}
		if len(v.Moved) > 0 {
			return fmt.Errorf("the readers' verdict moved on %d file(s) whose content the golden pins unchanged: %s — main carries a reader change without its re-pin, which nobody reviewed; land the re-pin through a reviewed change (`task corpus:reading -- --write --accept-moved`) before cutting", len(v.Moved), sample(v.Moved))
		}
	case opts.Write && len(v.Moved) > 0 && !opts.AcceptMoved:
		return fmt.Errorf("the readers' verdict moved on %d file(s) whose content the golden pins unchanged: %s — a reader change; the golden is left as it was. If that is the change's point, re-pin with `task corpus:reading -- --write --accept-moved` and review those lines", len(v.Moved), strings.Join(v.Moved, ", "))
	case !opts.Write:
		if err := v.Err(); err != nil {
			return fmt.Errorf("the golden %s: %w", Golden, err)
		}
		fmt.Fprintf(opts.Stdout, "corpus reading holds: %s\n", v.Summary())
		return nil
	}
	fresh := Format(entries)
	if bytes.Equal(old, fresh) {
		fmt.Fprintf(opts.Stdout, "corpus reading unchanged (%d files)\n", len(entries))
		return nil
	}
	if err := writeAtomic(goldenPath, fresh); err != nil {
		return err
	}
	fmt.Fprintf(opts.Stdout, "corpus reading re-pinned (%d files): %d reading(s) moved with unchanged content, %d edited, %d renamed, %d new, %d gone, %d no longer walked\n", len(entries), len(v.Moved), len(v.Edited), len(v.Renamed), len(v.New), len(v.Gone), len(v.Unreached))
	if len(v.Moved) > 0 {
		fmt.Fprintf(opts.Stdout, "ACCEPTED reader change — review these %d line(s) of the diff: %s\n", len(v.Moved), strings.Join(v.Moved, ", "))
	}
	for _, group := range []struct {
		label string
		paths []string
	}{{"reading moved", v.Moved}, {"edited", v.Edited}, {"renamed", v.Renamed}, {"new", v.New}, {"gone", v.Gone}, {"no longer walked", v.Unreached}} {
		for _, p := range group.paths {
			fmt.Fprintf(opts.Stdout, "  %s: %s\n", group.label, p)
		}
	}
	return nil
}

// headGolden returns the pins of the golden HEAD commits.
func headGolden(root string) ([]Entry, error) {
	cmd := exec.Command("git", gitlib.NoRunHooks("-C", root, "show", "HEAD:"+Golden)...)
	cmd.Env = gitlib.SanitizeEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git show HEAD:%s: %v: %s", Golden, err, strings.TrimSpace(stderr.String()))
	}
	pins, err := Parse(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("HEAD's golden: %w", err)
	}
	if len(pins) == 0 {
		return nil, fmt.Errorf("HEAD's golden pins nothing")
	}
	return pins, nil
}

// reportUntracked names the corpus candidates the index does not carry: a
// new page is pinned only once added, and a re-pin over a tree that holds
// one would leave it out of the golden it writes.
func reportUntracked(root string, w io.Writer) error {
	others, err := gitPaths(root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	var candidates []string
	for p := range others {
		if InCorpus(p) {
			candidates = append(candidates, p)
		}
	}
	slices.Sort(candidates)
	for _, p := range candidates {
		fmt.Fprintf(w, "not pinned (untracked; `git add` it to pin it): %s\n", p)
	}
	return nil
}

// writeAtomic replaces path with data through a temporary file created in the
// same directory, so a reader never sees a half-written golden.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".committed-reading-*")
	if err != nil {
		return fmt.Errorf("create the golden's temporary file: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("write the golden's temporary file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("chmod the golden's temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("close the golden's temporary file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return fmt.Errorf("replace the golden: %w", err)
	}
	return nil
}
