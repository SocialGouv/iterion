package corpusreading

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/floorsalign"
	"github.com/SocialGouv/iterion/internal/gittest"
)

// writeFiles creates each relative path under root with its body.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// corpusRepo is a repository whose index carries tracked, whose working tree
// also holds untracked — the build output and drafts a cut or a session
// leaves next to the committed corpus — and which holds an empty golden.
func corpusRepo(t *testing.T, tracked, untracked map[string]string) string {
	t.Helper()
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	writeFiles(t, root, tracked)
	for rel := range tracked {
		gittest.Run(t, root, "add", "--", rel)
	}
	writeFiles(t, root, untracked)
	writeFiles(t, root, map[string]string{Golden: ""})
	return root
}

func paths(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out
}

func goldenOf(t *testing.T, root string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(Golden)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func run(t *testing.T, opts Options) (string, error) {
	t.Helper()
	var out bytes.Buffer
	opts.Stdout = &out
	err := Run(opts)
	return out.String(), err
}

// The cut runs scripts/build.sh before its hook, and a session keeps drafts
// beside the committed docs: neither is the committed corpus, so neither may
// enter the golden.
func TestRead_TakesOnlyWhatTheIndexCarries(t *testing.T) {
	root := corpusRepo(t,
		map[string]string{
			"a.md":                   "# a\n",
			"vendor/lib/README.md":   "# vendored\n",
			"pkg/x/testdata/fixt.md": "# fixture\n",
			"docs/guide.yaml":        "k: v\n",
		},
		map[string]string{
			"draft.md":                     "# not committed\n",
			"pkg/server/static/LICENSE.md": "# build output\n",
			"docs/notes.yml":               "k: v\n",
		})
	entries, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(entries), " "); got != "a.md docs/guide.yaml" {
		t.Fatalf("Read returned %q, want %q: an untracked file, or one under a skipped tree, entered the corpus", got, "a.md docs/guide.yaml")
	}
}

// The golden is written in filepath.WalkDir order, where a directory sorts
// before its same-named sibling file (docs/ before docs.md). Writing it in
// index order instead would reorder the committed golden on the first cut.
func TestRead_KeepsTheWalkOrder(t *testing.T) {
	root := corpusRepo(t, map[string]string{
		"docs.md":       "# docs\n",
		"docs/inner.md": "# inner\n",
		"Z.md":          "# Z\n",
	}, nil)
	entries, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(entries), " "); got != "Z.md docs/inner.md docs.md" {
		t.Fatalf("Read returned %q, want %q (filepath.WalkDir order)", got, "Z.md docs/inner.md docs.md")
	}
	if _, err := Parse(Format(entries)); err != nil {
		t.Fatalf("Parse refused the golden the walk writes: %v", err)
	}
}

// A root reached through a symlink is the same corpus: WalkDir does not
// follow a symlinked root, so reading it unresolved would walk nothing.
func TestRead_FollowsASymlinkedRoot(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n"}, nil)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	entries, err := Read(link)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(entries), " "); got != "a.md" {
		t.Fatalf("Read through a symlinked root returned %q, want %q", got, "a.md")
	}
}

// A path may hold spaces: the line a write pins must parse back to it.
func TestRun_APathWithSpacesRoundTrips(t *testing.T) {
	root := corpusRepo(t, map[string]string{"my notes.md": "# notes\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	pinned, err := Parse(goldenOf(t, root))
	if err != nil {
		t.Fatalf("the golden a write produced does not parse: %v", err)
	}
	if len(pinned) != 1 || pinned[0].Path != "my notes.md" {
		t.Fatalf("the golden lost the path with spaces: %v", pinned)
	}
	writeFiles(t, root, map[string]string{"my notes.md": "# notes, edited\n"})
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatalf("a second write over a golden pinning a path with spaces: %v", err)
	}
}

// tamper rewrites the golden's pin of path as a reader change would leave
// it: same content hash, another reading.
func tamper(t *testing.T, root, path string) {
	t.Helper()
	pins, err := Parse(goldenOf(t, root))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range pins {
		if pins[i].Path == path {
			pins[i].Mask[0] ^= 0xff
			found = true
		}
	}
	if !found {
		t.Fatalf("the golden does not pin %s", path)
	}
	writeFiles(t, root, map[string]string{Golden: string(Format(pins))})
}

// fourDocs is a corpus where one file in four may drift and the check still
// holds: exactly MinCheckedPercent.
var fourDocs = map[string]string{
	"a.md": "# a\n\n```sh\necho a\n```\n",
	"b.md": "# b\n",
	"c.md": "# c\n",
	"d.md": "# d\n",
}

// A pin holds for its content: an edit to a pinned file is not a reader
// change, so the check lets it through without a re-pin.
func TestRun_CheckLetsAnEditedFileThrough(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatalf("write: %v", err)
	}
	pinned := goldenOf(t, root)
	if _, err := run(t, Options{Root: root}); err != nil {
		t.Fatalf("check over the corpus it just pinned: %v", err)
	}
	writeFiles(t, root, map[string]string{"a.md": "# a\n\nno fence any more\n"})
	out, err := run(t, Options{Root: root})
	if err != nil {
		t.Fatalf("check refused a content edit, which moves no reader's verdict: %v", err)
	}
	if !strings.Contains(out, "1 edited") {
		t.Fatalf("the check must count the edited file as unchecked, got %q", out)
	}
	if !bytes.Equal(goldenOf(t, root), pinned) {
		t.Fatal("the check rewrote the golden")
	}
}

// A file whose content still hashes to its pin but reads differently is what
// a reader change leaves: the check refuses, naming exactly those files — as
// a reader change, not as a golden under the floor, however many it moved.
func TestRun_CheckRefusesAMovedReadingAndNamesIt(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatalf("write: %v", err)
	}
	tamper(t, root, "b.md")
	tamper(t, root, "c.md")
	_, err := run(t, Options{Root: root})
	if err == nil {
		t.Fatal("check passed over pinned files whose content is unchanged and whose reading moved")
	}
	msg := err.Error()
	if !strings.Contains(msg, "b.md") || !strings.Contains(msg, "c.md") || strings.Contains(msg, "a.md") || strings.Contains(msg, "d.md") {
		t.Fatalf("the refusal must name exactly the moved readings b.md and c.md: %v", err)
	}
	if strings.Contains(msg, "floor") {
		t.Fatalf("a reader change was reported as a golden under the floor: %v", err)
	}
}

// New and departed files are not checked either: a page added or deleted
// needs no re-pin.
func TestRun_CheckLetsANewAndAGoneFileThrough(t *testing.T) {
	files := map[string]string{"gone.md": "# gone\n"}
	for i := range 8 {
		files[string(rune('a'+i))+".md"] = "# page\n"
	}
	root := corpusRepo(t, files, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "rm", "-q", "-f", "--", "gone.md")
	writeFiles(t, root, map[string]string{"new.md": "# new\n"})
	gittest.Run(t, root, "add", "--", "new.md")
	out, err := run(t, Options{Root: root})
	if err != nil {
		t.Fatalf("check refused a new or a departed file: %v", err)
	}
	if !strings.Contains(out, "1 new") || !strings.Contains(out, "1 gone") {
		t.Fatalf("the check must count the new and the departed file, got %q", out)
	}
}

// The floor: when too few walked files read against an unchanged pin, the
// check would pass while checking almost nothing, so it refuses and asks for
// the re-pin — and an empty golden, which checks nothing, is the limit case.
func TestRun_CheckRefusesAGoldenUnderTheFloor(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root}); err == nil || !strings.Contains(err.Error(), "floor") {
		t.Fatalf("check passed an empty golden, which checks nothing: %v", err)
	}
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"a.md": "# a, edited\n", "b.md": "# b, edited\n"})
	_, err := run(t, Options{Root: root})
	if err == nil || !strings.Contains(err.Error(), "floor") || !strings.Contains(err.Error(), "--write") {
		t.Fatalf("check passed with 2 of 4 files checked, under the %d%% floor: %v", MinCheckedPercent, err)
	}
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, Options{Root: root}); err != nil {
		t.Fatalf("check after the re-pin: %v", err)
	}
}

// The golden is in the generator's form, so a check that let a reordered
// golden through would pass what the witness refuses.
func TestRun_CheckRefusesAReorderedGolden(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n", "b.md": "# b\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(goldenOf(t, root)), "\n")
	reordered := lines[1] + lines[0]
	writeFiles(t, root, map[string]string{Golden: reordered})
	if _, err := run(t, Options{Root: root}); err == nil || !strings.Contains(err.Error(), "order") {
		t.Fatalf("a check passed a golden whose lines are out of the walk's order: %v", err)
	}
}

// A path pinned twice would let the second pin win in silence.
func TestParse_RefusesAPathPinnedTwice(t *testing.T) {
	line := pinLine("a.md")
	if _, err := Parse([]byte(line + line)); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("Parse accepted a path pinned twice: %v", err)
	}
}

func pinLine(path string) string {
	return strings.Repeat("a", 64) + " " + strings.Repeat("b", 64) + " " + strings.Repeat("c", 64) + " ../../" + path + "\n"
}

// Parse accepts only what Format writes: anything else would be rewritten by
// the next re-pin on lines no pin changed.
func TestParse_RefusesWhatTheGeneratorDoesNotWrite(t *testing.T) {
	for name, golden := range map[string]string{
		"no final newline": strings.TrimSuffix(pinLine("a.md"), "\n"),
		"two hashes":       strings.Repeat("a", 64) + " " + strings.Repeat("b", 64) + " ../../a.md\n",
		"uppercase hash":   strings.ToUpper(strings.Repeat("a", 64)) + pinLine("a.md")[64:],
		"blank line":       pinLine("a.md") + "\n" + pinLine("b.md"),
		"no prefix":        strings.Replace(pinLine("a.md"), "../../", "", 1),
		"out of order":     pinLine("b.md") + pinLine("a.md"),
		"dir after file":   pinLine("docs.md") + pinLine("docs/inner.md"),
	} {
		if _, err := Parse([]byte(golden)); err == nil {
			t.Errorf("%s: Parse accepted %q", name, golden)
		}
	}
	good := pinLine("Z.md") + pinLine("docs/inner.md") + pinLine("docs.md")
	pins, err := Parse([]byte(good))
	if err != nil {
		t.Fatalf("Parse refused a golden in walk order: %v", err)
	}
	if !bytes.Equal(Format(pins), []byte(good)) {
		t.Fatalf("Format does not write back what Parse read:\n%s", Format(pins))
	}
}

// A cut that edits nothing pinned must leave the golden byte for byte as it
// was, so the release commit carries only the lines of the files it edited.
func TestRun_WriteLeavesAMatchingGoldenUntouched(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n", "c.yml": "k: v\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	first := goldenOf(t, root)
	out, err := run(t, Options{Root: root, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	if second := goldenOf(t, root); !bytes.Equal(first, second) {
		t.Fatalf("a second write over an unchanged corpus changed the golden:\n%s\n---\n%s", first, second)
	}
	if !strings.Contains(out, "unchanged") {
		t.Fatalf("a no-op write must say so, got %q", out)
	}
}

// A file that leaves the corpus leaves the golden with it, and the report
// names it: a pin nothing reads any more is a pin the witness would refuse.
func TestRun_WriteDropsAFileThatLeftTheCorpus(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n", "gone.md": "# gone\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "rm", "-q", "-f", "--", "gone.md")
	out, err := run(t, Options{Root: root, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(goldenOf(t, root), []byte("gone.md")) {
		t.Fatal("the golden still pins a file that left the corpus")
	}
	if !strings.Contains(out, "gone.md") {
		t.Fatalf("the report must name the file that left the corpus, got %q", out)
	}
}

// A rebase that conflicts in the golden leaves markers in it: the write a
// developer runs to recover must rebuild the golden from the corpus, not
// refuse the file it exists to rewrite. The cut, unattended, refuses instead.
func TestRun_WriteRebuildsAConflictedGoldenTheCutRefusesIt(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	commitAll(t, root, "chore: seed")
	clean := goldenOf(t, root)
	writeFiles(t, root, map[string]string{Golden: "<<<<<<< HEAD\n" + string(clean) + "=======\n>>>>>>> theirs\n"})
	if _, err := run(t, Options{Root: root, Cut: true}); err == nil || !strings.Contains(err.Error(), "parse the golden") {
		t.Fatalf("the cut must refuse a golden that does not parse, saying so: %v", err)
	}
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatalf("a write could not rebuild a conflicted golden: %v", err)
	}
	if got := goldenOf(t, root); !bytes.Equal(got, clean) {
		t.Fatalf("the rebuilt golden is not the corpus's:\n%s", got)
	}
}

// A new page is pinned only once added; until then the run says so, since a
// green local check would otherwise go red on the clean checkout CI runs.
func TestRun_NamesACorpusCandidateTheIndexLacks(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n"}, map[string]string{"docs/new-page.md": "# new\n", "notes.txt": "x\n"})
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not pinned") || !strings.Contains(out, "docs/new-page.md") || strings.Contains(out, "notes.txt") {
		t.Fatalf("the run must name the untracked corpus candidate docs/new-page.md and nothing else, got %q", out)
	}
}

// A root that holds no golden is not this repository's root: writing one
// there would pin a corpus nothing checks, so the run refuses instead.
func TestRun_RefusesARootWithoutAGolden(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a.md": "# a\n"}, nil)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(Golden))); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, Options{Root: root, Write: true}); err == nil || !strings.Contains(err.Error(), "read the golden") {
		t.Fatalf("a write under a root without a golden must refuse, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(Golden))); statErr == nil {
		t.Fatal("the refused write still created a golden")
	}
}

// A walk that reaches nothing is a wrong root, not an empty corpus: a write
// there would empty the golden and exit green.
func TestRun_RefusesToReadAnEmptyCorpus(t *testing.T) {
	root := corpusRepo(t, map[string]string{"code.go": "package x\n"}, nil)
	writeFiles(t, root, map[string]string{Golden: pinLine("a.md")})
	if _, err := run(t, Options{Root: root, Write: true}); err == nil || !strings.Contains(err.Error(), "no corpus file") {
		t.Fatalf("a write over an empty walk must refuse, got %v", err)
	}
	if !bytes.Contains(goldenOf(t, root), []byte("a.md")) {
		t.Fatal("the refused write emptied the golden")
	}
}

// commitAll commits the repository's tracked state as the main a cut starts from.
func commitAll(t *testing.T, root, msg string) {
	t.Helper()
	gittest.Run(t, root, "add", "-A", "--", ".")
	gittest.Run(t, root, "commit", "-q", "-m", msg)
}

// The cut is the golden's periodic re-pin: it re-pins every file edited
// since the last pin — its own CHANGELOG.md edit and the doc main changed
// without a re-pin alike — so the golden on main is whole again after it.
func TestRun_TheCutRepinsTheWholeCorpus(t *testing.T) {
	root := corpusRepo(t, map[string]string{"CHANGELOG.md": "# Changelog\n", "doc.md": "# doc\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	commitAll(t, root, "chore: seed")
	writeFiles(t, root, map[string]string{"doc.md": "# doc\n\n```sh\nrm -rf x\n```\n"})
	commitAll(t, root, "docs: an edit, no re-pin")

	writeFiles(t, root, map[string]string{"CHANGELOG.md": "# Changelog\n\n## 1.0.1\n\n- fix\n"})
	out, err := run(t, Options{Root: root, Cut: true})
	if err != nil {
		t.Fatalf("the cut refused content edits, which move no reader's verdict: %v", err)
	}
	if !strings.Contains(out, "edited: CHANGELOG.md") || !strings.Contains(out, "edited: doc.md") {
		t.Fatalf("the cut must re-pin both edited files, got %q", out)
	}
	entries, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(goldenOf(t, root), Format(entries)) {
		t.Fatalf("the cut left a golden that is not the corpus's:\n%s", goldenOf(t, root))
	}
}

// A reading that moved on a file whose content the golden pins unchanged is
// a reader change main carries without its re-pin: the unattended cut
// refuses it (aborting the release) rather than pin it, and leaves the
// golden as it was.
func TestRun_TheCutRefusesAMovedReading(t *testing.T) {
	root := corpusRepo(t, map[string]string{"CHANGELOG.md": "# Changelog\n", "doc.md": "# doc\n"}, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	tamper(t, root, "doc.md")
	commitAll(t, root, "chore: seed, a reader change without its re-pin")
	pinnedBefore := goldenOf(t, root)

	writeFiles(t, root, map[string]string{"CHANGELOG.md": "# Changelog\n\n## 1.0.1\n"})
	_, err := run(t, Options{Root: root, Cut: true})
	if err == nil || !strings.Contains(err.Error(), "doc.md") || strings.Contains(err.Error(), "CHANGELOG.md") {
		t.Fatalf("the cut must refuse, naming the moved reading it did not make (doc.md): %v", err)
	}
	if !bytes.Equal(goldenOf(t, root), pinnedBefore) {
		t.Fatal("the refused cut still rewrote the golden")
	}
	if _, err := run(t, Options{Root: root, Write: true, AcceptMoved: true}); err != nil {
		t.Fatalf("the deliberate re-pin a reviewed change carries: %v", err)
	}
	if _, err := run(t, Options{Root: root, Cut: true}); err != nil {
		t.Fatalf("the cut after the re-pin: %v", err)
	}
}

// The release commit is the golden's periodic re-pin: release-it stages
// tracked edits right after before:git:beforeRelease, and
// internal/floorsalign's hook test proves that slot's writes land in the
// release commit. The rewrite must run after every other writer of the slot
// — today the floors aligner — so the golden pins the bytes the commit
// ships; and it must be the cut's rewrite, which refuses a moved reading,
// not --write, which would pin it unattended.
func TestTheReleaseHookRewritesTheGoldenLast(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", ".release-it.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	hook, err := floorsalign.ReleaseHook(src, "before:git:beforeRelease")
	if err != nil {
		t.Fatal(err)
	}
	floors := slices.Index(hook, "go run ./cmd/release-floors --apply")
	reading := slices.Index(hook, "go run ./cmd/corpus-reading --cut")
	if reading < 0 {
		t.Fatalf(".release-it.mjs's before:git:beforeRelease runs %q, without `go run ./cmd/corpus-reading --cut` — the release commit is the golden's periodic re-pin; without it the pins decay under internal/mdcode's witness floor", hook)
	}
	if floors < 0 || reading < floors {
		t.Fatalf("the corpus rewrite must run after `go run ./cmd/release-floors --apply` in before:git:beforeRelease, so the golden pins the aligner's final bytes; the slot runs %q", hook)
	}
}

// The golden is line-oriented: a tracked path holding a newline cannot be
// pinned, and reading it as two lines would pin a path that does not exist.
func TestRead_RefusesAPathItCannotPin(t *testing.T) {
	root := corpusRepo(t, map[string]string{"a\nb.md": "# odd\n"}, nil)
	if _, err := Read(root); err == nil || !strings.Contains(err.Error(), "line-oriented") {
		t.Fatalf("Read accepted a tracked path holding a newline: %v", err)
	}
}

// A file git marks linguist-generated (.gitattributes) is not part of the
// corpus: its reading moves with every regeneration, so a pin on it pins
// churn and makes two changes that regenerate it collide on the same golden
// line. Both spellings of the attribute mark; an explicit unset does not.
func TestRead_SkipsAFileGitMarksGenerated(t *testing.T) {
	root := corpusRepo(t,
		map[string]string{
			".gitattributes":   "maps/*.md linguist-generated\ndocs/g.yaml linguist-generated=true\nb.md -linguist-generated\n",
			"a.md":             "# a\n",
			"b.md":             "# b\n",
			"maps/packages.md": "# generated\n",
			"docs/g.yaml":      "k: v\n",
		}, nil)
	entries, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(entries), " "); got != "a.md b.md" {
		t.Fatalf("Read returned %q, want %q: a file git marks linguist-generated entered the corpus, or an unmarked one left it", got, "a.md b.md")
	}
}

// A verdict over an empty walk read nothing: Run refuses such a walk on its
// own, and the verdict must not be the one place where it passes.
func TestVerdict_AnEmptyWalkIsNoPass(t *testing.T) {
	if err := Compare(nil, nil, nil).Err(); err == nil || !strings.Contains(err.Error(), "floor") {
		t.Fatalf("a verdict over an empty walk passed: %v", err)
	}
}

// A re-pin also moves every line edited since the last one, so a moved
// reading would be one line in hundreds of its diff: --write refuses it,
// naming exactly those files and leaving the golden as it was, until
// --accept-moved says the reader change is deliberate — and then the run
// names them again, apart from the drift.
func TestRun_WriteRefusesAMovedReadingUnlessAccepted(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	tamper(t, root, "b.md")
	writeFiles(t, root, map[string]string{"a.md": "# a, edited\n"})
	before := goldenOf(t, root)
	_, err := run(t, Options{Root: root, Write: true})
	if err == nil || !strings.Contains(err.Error(), "b.md") || strings.Contains(err.Error(), "a.md") || !strings.Contains(err.Error(), "--accept-moved") {
		t.Fatalf("a write must refuse the moved reading b.md alone, naming --accept-moved: %v", err)
	}
	if !bytes.Equal(goldenOf(t, root), before) {
		t.Fatal("the refused write still rewrote the golden")
	}
	out, err := run(t, Options{Root: root, Write: true, AcceptMoved: true})
	if err != nil {
		t.Fatalf("an accepted reader change: %v", err)
	}
	if !strings.Contains(out, "ACCEPTED reader change") || !strings.Contains(out, ": b.md") {
		t.Fatalf("the accepted re-pin must name the moved reading apart from the drift, got %q", out)
	}
	if _, err := run(t, Options{Root: root}); err != nil {
		t.Fatalf("check after the accepted re-pin: %v", err)
	}
}

// A walk that shrinks — a tree newly skipped, files newly marked generated —
// leaves pins it no longer reaches. They count against the floor: checking
// only what is left of the walk would pass while reading half the corpus.
func TestRun_CheckRefusesAShrinkingWalk(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{".gitattributes": "c.md linguist-generated\nd.md linguist-generated\n"})
	gittest.Run(t, root, "add", "--", ".gitattributes")
	_, err := run(t, Options{Root: root})
	if err == nil || !strings.Contains(err.Error(), "git still tracks: c.md, d.md") {
		t.Fatalf("check passed a walk that no longer reads two tracked pinned files: %v", err)
	}
	if _, err := run(t, Options{Root: root, Cut: true}); err == nil || !strings.Contains(err.Error(), "git still tracks") {
		t.Fatalf("the unattended cut re-pinned a shrunken walk: %v", err)
	}
}

// One shrunken file is refused too: the floor would let it through.
func TestRun_CheckRefusesASingleTrackedFileTheWalkLost(t *testing.T) {
	files := map[string]string{}
	for i := range 10 {
		files[string(rune('a'+i))+".md"] = "# page\n"
	}
	root := corpusRepo(t, files, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{".gitattributes": "j.md linguist-generated\n"})
	if _, err := run(t, Options{Root: root}); err == nil || !strings.Contains(err.Error(), "git still tracks: j.md") || strings.Contains(err.Error(), "floor") {
		t.Fatalf("check passed, or blamed the floor for, one tracked pinned file the walk lost: %v", err)
	}
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatalf("the deliberate re-pin of a shrunken walk: %v", err)
	}
	if _, err := run(t, Options{Root: root}); err != nil {
		t.Fatalf("check after the re-pin: %v", err)
	}
}

// Deleted pages leave the index and their pins go: they are not checked, but
// they count against the floor like every pin the walk no longer reads.
func TestRun_CheckCountsDeletedPinsAgainstTheFloor(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "rm", "-q", "-f", "--", "c.md", "d.md")
	if _, err := run(t, Options{Root: root}); err == nil || !strings.Contains(err.Error(), "floor") || !strings.Contains(err.Error(), "2 pinned but no longer walked") {
		t.Fatalf("check passed with half the pins gone: %v", err)
	}
}

// A deletion not yet staged (`rm` before `git rm`) leaves the path in the
// index but not in the tree: the walk cannot read it, and it is a gone pin,
// not a walk that shrank — the check an agent runs before staging must not
// ask for a whole-corpus re-pin.
func TestRun_CheckReadsAnUnstagedDeletionAsGone(t *testing.T) {
	files := map[string]string{}
	for i := range 8 {
		files[string(rune('a'+i))+".md"] = "# page " + string(rune('a'+i)) + "\n"
	}
	root := corpusRepo(t, files, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "h.md")); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, Options{Root: root})
	if err != nil {
		t.Fatalf("check refused a deletion not yet staged: %v", err)
	}
	if !strings.Contains(out, "1 gone") || !strings.Contains(out, "0 pinned and tracked but no longer walked") {
		t.Fatalf("the unstaged deletion must count as gone, got %q", out)
	}
	if _, err := run(t, Options{Root: root, Cut: true}); err != nil {
		t.Fatalf("the cut refused a deletion not yet staged as a shrunken walk: %v", err)
	}
}

// TrackedInTree is what both the check and the witness test read: a tracked
// path whose file is gone from the tree is left out, one still there is kept.
func TestTrackedInTree_LeavesOutWhatTheTreeLost(t *testing.T) {
	root := corpusRepo(t, map[string]string{"kept.md": "# kept\n", "lost.md": "# lost\n"}, nil)
	if err := os.Remove(filepath.Join(root, "lost.md")); err != nil {
		t.Fatal(err)
	}
	inTree, err := TrackedInTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if !inTree["kept.md"] || inTree["lost.md"] {
		t.Fatalf("TrackedInTree = %v, want kept.md and not lost.md", inTree)
	}
}

// A conflicted golden rebuilt with no baseline would pin a reader change
// unnamed: every file new, nothing moved. The rebuild judges the readings
// against HEAD's golden instead, so a moved reading is refused there as on a
// parseable golden, and named apart once accepted.
func TestRun_WriteJudgesAConflictedGoldenAgainstHEAD(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	tamper(t, root, "b.md")
	commitAll(t, root, "chore: seed, b.md pinned under another reader")
	head := goldenOf(t, root)
	writeFiles(t, root, map[string]string{Golden: "<<<<<<< HEAD\n" + string(head) + "=======\n>>>>>>> theirs\n"})
	conflicted := goldenOf(t, root)
	_, err := run(t, Options{Root: root, Write: true})
	if err == nil || !strings.Contains(err.Error(), "b.md") || !strings.Contains(err.Error(), "--accept-moved") {
		t.Fatalf("the rebuild of a conflicted golden re-pinned a moved reading unnamed: %v", err)
	}
	if !bytes.Equal(goldenOf(t, root), conflicted) {
		t.Fatal("the refused rebuild still rewrote the golden")
	}
	out, err := run(t, Options{Root: root, Write: true, AcceptMoved: true})
	if err != nil {
		t.Fatalf("an accepted rebuild: %v", err)
	}
	if !strings.Contains(out, "judged against HEAD's golden") || !strings.Contains(out, "ACCEPTED reader change") || !strings.Contains(out, ": b.md") {
		t.Fatalf("the accepted rebuild must say its baseline and name the moved reading, got %q", out)
	}
}

// With no parseable golden at HEAD either, nothing can tell a reader change
// from an edit: the rebuild needs --accept-moved, and says it judged nothing.
func TestRun_WriteRefusesABaselessRebuildUnlessAccepted(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	writeFiles(t, root, map[string]string{Golden: "<<<<<<< HEAD\n=======\n>>>>>>> theirs\n"})
	commitAll(t, root, "chore: seed, a conflicted golden committed")
	_, err := run(t, Options{Root: root, Write: true})
	if err == nil || !strings.Contains(err.Error(), "nor does HEAD's") || !strings.Contains(err.Error(), "--accept-moved") {
		t.Fatalf("a rebuild with no baseline went through without --accept-moved: %v", err)
	}
	out, err := run(t, Options{Root: root, Write: true, AcceptMoved: true})
	if err != nil {
		t.Fatalf("an accepted rebuild with no baseline: %v", err)
	}
	if !strings.Contains(out, "no baseline") {
		t.Fatalf("the rebuild must say it had no baseline, got %q", out)
	}
	if _, err := run(t, Options{Root: root}); err != nil {
		t.Fatalf("check after the rebuild: %v", err)
	}
}

// --accept-moved belongs to a reviewed re-pin: given to the check or the cut
// it would be ignored, so it is refused there.
func TestRun_RefusesAcceptMovedOutsideAWrite(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]Options{
		"check":          {Root: root, AcceptMoved: true},
		"cut":            {Root: root, Cut: true, AcceptMoved: true},
		"cut with write": {Root: root, Cut: true, Write: true, AcceptMoved: true},
	} {
		if _, err := run(t, opts); err == nil || !strings.Contains(err.Error(), "--accept-moved applies to --write alone") {
			t.Fatalf("%s: --accept-moved was not refused: %v", name, err)
		}
	}
}

// A move keeps the bytes, and a reading depends on the bytes alone: the gone
// pin witnesses the file at its new path, so a rename is checked, not counted
// twice against the floor (new and gone) — moving half the pages would
// otherwise fail it.
func TestRun_CheckReadsARenameAgainstItsOldPin(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "mv", "c.md", "docs-c.md")
	gittest.Run(t, root, "mv", "d.md", "docs-d.md")
	out, err := run(t, Options{Root: root})
	if err != nil {
		t.Fatalf("check refused two renames: %v", err)
	}
	if !strings.Contains(out, "4 of 4 file(s) checked") || !strings.Contains(out, "2 renamed") || !strings.Contains(out, "0 new") || !strings.Contains(out, "0 gone") {
		t.Fatalf("the renames must be checked against their old pins, got %q", out)
	}
}

// A renamed file read differently from its old pin is a reader change like
// any other: refused, under its new path.
func TestRun_CheckRefusesARenameWhoseReadingMoved(t *testing.T) {
	root := corpusRepo(t, fourDocs, nil)
	if _, err := run(t, Options{Root: root, Write: true}); err != nil {
		t.Fatal(err)
	}
	tamper(t, root, "c.md")
	gittest.Run(t, root, "mv", "c.md", "docs-c.md")
	_, err := run(t, Options{Root: root})
	if err == nil || !strings.Contains(err.Error(), "docs-c.md") || strings.Contains(err.Error(), "floor") {
		t.Fatalf("check passed, or blamed the floor for, a renamed file whose reading moved: %v", err)
	}
}

// Two files of the same content renamed at once pair with the two pins of
// that content, whatever order the walk and the pins come in.
func TestCompare_PairsRenamesOfTheSameContentOnce(t *testing.T) {
	e := func(path string) Entry { return readingOf(path, []byte("# same\n")) }
	pins := []Entry{e("a.md"), e("b.md")}
	for name, entries := range map[string][]Entry{
		"walk order":    {e("x.md"), e("y.md"), e("z.md")},
		"reverse order": {e("z.md"), e("y.md"), e("x.md")},
	} {
		v := Compare(pins, entries, nil)
		if v.Checked != 2 || len(v.Renamed) != 2 || len(v.New) != 1 || len(v.Gone) != 0 {
			t.Fatalf("%s: %+v, want 2 renames checked and 1 new", name, v)
		}
	}
}
