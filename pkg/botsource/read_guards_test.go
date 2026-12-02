package botsource

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/bundle"
)

// A stored key is refused when it names a .git segment at any depth in any
// case, or carries a character that makes the listed name read as another
// one — by Validate on every write, and by Materialize for a row stored
// before the rule.
func TestSafeBundlePath_RefusesHostileKeys(t *testing.T) {
	refused := map[string]string{
		".git at the root":   ".git/config",
		".GIT any case":      ".GIT/config",
		".git nested":        "skills/lib/.git/hooks/post-checkout",
		".Git as a file":     "prompts/.Git",
		"control character":  "prompts/a\x01b.md",
		"newline":            "prompts/a\nb.md",
		"DEL":                "prompts/a\x7f.md",
		"RLO bidi override":  "prompts/txt.\u202emd",
		"LRE bidi embedding": "prompts/\u202atxt.md",
		"FSI bidi isolate":   "prompts/\u2068txt.md",
		"PDI bidi isolate":   "prompts/\u2069txt.md",
		"LRI bidi isolate":   "prompts/\u2066txt.md",
		"PDF bidi pop":       "prompts/\u202ctxt.md",
		"RLE bidi embedding": "prompts/\u202btxt.md",
		"LRO bidi override":  "prompts/\u202dtxt.md",
		"RLI bidi isolate":   "prompts/\u2067txt.md",
	}
	for name, key := range refused {
		t.Run(name, func(t *testing.T) {
			s := validSource("team-1", "reviewer")
			s.Files[key] = "x"
			if err := s.Validate(); err == nil {
				t.Fatalf("Validate accepted the key %q", key)
			}
			dir := filepath.Join(t.TempDir(), "bundle")
			if err := Materialize(dir, map[string]string{MainBotFile: miniBot, key: "x"}); err == nil {
				t.Fatalf("Materialize wrote the key %q", key)
			}
		})
	}
	accepted := []string{
		strings.TrimSuffix(strings.Repeat("d/", bundle.MaxPathSegments), "/"),
		strings.Repeat("l", bundle.MaxPathBytes),
		strings.Repeat("d/", bundle.MaxPathSegments) + "x.md",
		strings.Repeat("l", bundle.MaxPathBytes+1),
		".gitignore",
		"skills/.github/x.md",
		"prompts/été.md",
	}
	for _, key := range accepted {
		if err := safeBundlePath(key); err != nil {
			t.Errorf("safeBundlePath(%.40q) = %v, want accepted", key, err)
		}
	}
}

// longStorePath is 610 bytes in 4 segments: past bundle.MaxPathBytes, each
// segment within a filesystem's name limit.
var longStorePath = "docs/" + strings.Repeat("a", 200) + "/" + strings.Repeat("b", 200) + "/" + strings.Repeat("c", 200) + ".md"

// The store's path bounds bind stored rows only: Validate refuses a key past
// them on write and MaterializeStored when a stored row carries one, while
// Materialize — a local bundle, a run's source snapshot — writes it.
func TestStorePathBounds_BindStoredRowsOnly(t *testing.T) {
	for name, key := range map[string]string{
		"17 segments": strings.Repeat("d/", bundle.MaxPathSegments) + "notes.md",
		"610 bytes":   longStorePath,
	} {
		t.Run(name, func(t *testing.T) {
			s := validSource("team-1", "reviewer")
			s.Files[key] = "x"
			if err := s.Validate(); err == nil {
				t.Errorf("Validate accepted the key %.40q", key)
			}
			files := map[string]string{MainBotFile: miniBot, key: "x"}
			stored := filepath.Join(t.TempDir(), "stored")
			if err := MaterializeStored(stored, files); err == nil {
				t.Errorf("MaterializeStored wrote the key %.40q", key)
			}
			if _, err := os.Stat(stored); !os.IsNotExist(err) {
				t.Errorf("MaterializeStored left %s behind: %v", stored, err)
			}
			local := filepath.Join(t.TempDir(), "local")
			if err := Materialize(local, files); err != nil {
				t.Errorf("Materialize = %v, want the key %.40q written", err, key)
			}
		})
	}
}

func writeBundleFile(t *testing.T, dir, rel string, content []byte) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A bundle read from disk never follows a symlink: a link to a file outside
// the bundle, to a process's environment or to a directory is refused by
// name, and never listed as executable.
func TestReadBundleDir_RefusesASymlinkByName(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("TOKEN=leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"a file outside the bundle": outside,
		"/proc/self/environ":        "/proc/self/environ",
		"a directory":               filepath.Dir(outside),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeBundleFile(t, dir, MainBotFile, []byte(miniBot))
			if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "prompts", "link.md")); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			files, err := ReadBundleDir(dir, StoreReadLimits)
			if err == nil || !strings.Contains(err.Error(), "prompts/link.md is a symlink") {
				t.Fatalf("ReadBundleDir = %v (files %v), want the link refused by name", err, keysOf(files))
			}
			if x := ExecutableFiles(dir); len(x) != 0 {
				t.Fatalf("ExecutableFiles listed %v, want no symlink listed", x)
			}
		})
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A file larger than what the store accepts is refused from its size,
// before its content is read: an unreadable file of that size is refused
// for its size, not for its permissions.
func TestReadBundleDir_RefusesAnOversizedFileBeforeReadingIt(t *testing.T) {
	dir := t.TempDir()
	writeBundleFile(t, dir, MainBotFile, []byte(miniBot))
	big := filepath.Join(dir, "prompts", "big.md")
	writeBundleFile(t, dir, "prompts/big.md", nil)
	if err := os.Truncate(big, MaxBundleBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(big, 0o000); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(big); err == nil {
		_ = f.Close()
		t.Skip("running with privileges that read a 0000 file")
	}
	_, err := ReadBundleDir(dir, StoreReadLimits)
	want := fmt.Sprintf("over the %d-byte limit at prompts/big.md", MaxBundleBytes)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ReadBundleDir = %v, want %q", err, want)
	}
}

// The byte cap is a running total over paths and contents, like Validate's.
func TestReadBundleDir_RefusesFilesSummingPastTheByteCap(t *testing.T) {
	dir := t.TempDir()
	writeBundleFile(t, dir, MainBotFile, []byte(miniBot))
	writeBundleFile(t, dir, "prompts/a.md", []byte(strings.Repeat("a", MaxBundleBytes/2)))
	writeBundleFile(t, dir, "prompts/b.md", []byte(strings.Repeat("b", MaxBundleBytes/2)))
	_, err := ReadBundleDir(dir, StoreReadLimits)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("over the %d-byte limit", MaxBundleBytes)) {
		t.Fatalf("ReadBundleDir = %v, want the running total refused", err)
	}
}

func TestReadBundleDir_RefusesMoreFilesThanTheStoreHolds(t *testing.T) {
	dir := t.TempDir()
	writeBundleFile(t, dir, MainBotFile, []byte(miniBot))
	for i := 0; i < MaxBundleFiles; i++ {
		writeBundleFile(t, dir, fmt.Sprintf("prompts/p%03d.md", i), []byte("x"))
	}
	_, err := ReadBundleDir(dir, StoreReadLimits)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("over the %d-file limit", MaxBundleFiles)) {
		t.Fatalf("ReadBundleDir of %d files = %v, want the file cap's refusal", MaxBundleFiles+1, err)
	}
}

// readAtMost refuses a file holding more than its limit — the case of a file
// grown between the size read from its entry and its content.
func TestReadAtMost_RefusesAFileLongerThanItsLimit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readAtMost(p, 4, 4); err == nil {
		t.Fatal("readAtMost read 5 bytes under a 4-byte limit")
	}
	if b, err := readAtMost(p, 5, 5); err != nil || string(b) != "12345" {
		t.Fatalf("readAtMost(5) = %q, %v; want the file", b, err)
	}
}

// A submodule or a linked worktree holds a .git FILE naming its git
// directory: git state, never bundle content. ReadBundleDir skips it as it
// skips a .git directory, so the map it reads is one Validate and
// Materialize accept.
func TestReadBundleDir_SkipsAGitFile(t *testing.T) {
	dir := t.TempDir()
	for p, c := range map[string]string{
		MainBotFile:              "workflow main:\n  entry: done\n",
		"skills/shared/SKILL.md": "# s\n",
		"skills/shared/.git":     "gitdir: ../../.git/modules/shared\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := ReadBundleDir(dir, StoreReadLimits)
	if err != nil {
		t.Fatalf("ReadBundleDir = %v", err)
	}
	if _, ok := files["skills/shared/.git"]; ok || len(files) != 2 {
		t.Fatalf("files = %v, want main.bot and the skill without its .git file", files)
	}
	bs := BotSource{TenantID: "t", Slug: "s", Files: files}
	if err := bs.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
}

// SkipArchivePath is the walk's skip rule on an archive entry name: under a
// skipped directory at any depth, or a skipped file.
func TestSkipArchivePath_IsTheWalksRule(t *testing.T) {
	skipped := []string{
		"node_modules/x/index.js", "lib/node_modules/y.js", "node_modules/",
		".git/config", "skills/shared/.git", ".iterion/run.json", ".iterion",
		".devbox/gen/x", "__pycache__/a.pyc", "pkg/a_test.go", "notes.bot.yaml",
		"prompts/.DS_Store", "Thumbs.db",
	}
	for _, name := range skipped {
		if !SkipArchivePath(name) {
			t.Errorf("SkipArchivePath(%q) = false, want skipped", name)
		}
	}
	kept := []string{MainBotFile, "manifest.yaml", "prompts/node_modules.md", "skills/devbox/SKILL.md", "a_test.go/readme.md", "prompts/"}
	for _, name := range kept {
		if SkipArchivePath(name) {
			t.Errorf("SkipArchivePath(%q) = true, want kept", name)
		}
	}
}
