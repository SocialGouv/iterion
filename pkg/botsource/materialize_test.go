package botsource

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Materialize is ALL-OR-NOTHING: a single unsafe path aborts and removes
// everything already written, so no caller can ever operate on a silently
// partial bundle tree.
func TestMaterialize_AllOrNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bundle")
	err := Materialize(dir, map[string]string{
		"main.bot":        "workflow main:\n",
		"skills/probe.md": "# probe",
		"../escape.txt":   "outside",
	})
	if err == nil {
		t.Fatal("traversal key must error")
	}
	if _, serr := os.Stat(dir); !os.IsNotExist(serr) {
		t.Fatalf("partial tree must be removed on error, stat = %v", serr)
	}
}

func TestMaterialize_WritesTree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bundle")
	files := map[string]string{
		"main.bot":        "workflow main:\n",
		"manifest.yaml":   "name: x\n",
		"skills/probe.md": "# probe",
		"devbox.json":     "{}",
	}
	if err := Materialize(dir, files); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", rel, got, err)
		}
	}
}

// Digest is order-independent over the map and collision-safe across
// (path, content) boundaries.
func TestDigest(t *testing.T) {
	a := map[string]string{"a": "1", "b": "2"}
	b := map[string]string{"b": "2", "a": "1"}
	if Digest(a) != Digest(b) {
		t.Error("digest must be map-order independent")
	}
	// "ab"+"c" vs "a"+"bc" must not collide (length-prefixing).
	if Digest(map[string]string{"ab": "c"}) == Digest(map[string]string{"a": "bc"}) {
		t.Error("digest must not collide across path/content boundaries")
	}
	if Digest(a) == Digest(map[string]string{"a": "1"}) {
		t.Error("digest must reflect every entry")
	}
}

// The bundle limits reject at Validate time, before any store write.
func TestValidate_Limits(t *testing.T) {
	base := BotSource{TenantID: "t1", Slug: "big", Files: map[string]string{
		MainBotFile:   "workflow main:\n",
		"skills/x.md": strings.Repeat("x", MaxBundleBytes),
	}}
	if err := base.Validate(); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("oversize bundle must fail naming the byte limit, got %v", err)
	}
	many := BotSource{TenantID: "t1", Slug: "many", Files: map[string]string{MainBotFile: "workflow main:\n"}}
	for i := 0; i <= MaxBundleFiles; i++ {
		many.Files[fmt.Sprintf("skills/s%04d.md", i)] = "s"
	}
	if err := many.Validate(); err == nil || !strings.Contains(err.Error(), "file limit") {
		t.Fatalf("too many files must fail naming the file limit, got %v", err)
	}
}

func TestIsPlatform(t *testing.T) {
	if !IsPlatform(PlatformTenantID) || IsPlatform("team-1") || IsPlatform("") {
		t.Fatal("IsPlatform must match exactly the sentinel")
	}
}

func TestReadBundleDirExcludesNestedRuntimeStorageSymlink(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "scripts")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.bot"), []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(nested, ".iterion")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	files, err := ReadBundleDir(dir, StoreReadLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files["main.bot"] != "source" {
		t.Fatalf("unexpected bundle files: %+v", files)
	}
	if paths := ExecutableFiles(dir); len(paths) != 0 {
		t.Fatalf("runtime storage exposed as executable: %v", paths)
	}
}

// A folder the desktop has shown carries .DS_Store (macOS) or Thumbs.db
// (Windows): binary litter that is never a member of the bundle. Read as a
// file, it would refuse the whole bundle as non-UTF-8.
func TestReadBundleDirSkipsOperatingSystemLitter(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, content []byte) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	binary := []byte{0x00, 0x00, 0x00, 0x01, 0x42, 0x75, 0x64, 0x31, 0xff, 0xfe}
	write(MainBotFile, []byte("workflow main:\n  entry: done\n"))
	write(".DS_Store", binary)
	write("prompts/.DS_Store", binary)
	write("prompts/Thumbs.db", binary)
	write("prompts/p.md", []byte("# p\n"))

	files, err := ReadBundleDir(dir, StoreReadLimits)
	if err != nil {
		t.Fatalf("ReadBundleDir = %v, want the litter skipped rather than refused", err)
	}
	for path := range files {
		if strings.HasSuffix(path, ".DS_Store") || strings.HasSuffix(path, "Thumbs.db") {
			t.Errorf("ReadBundleDir kept %s", path)
		}
	}
	if files["prompts/p.md"] != "# p\n" || files[MainBotFile] == "" {
		t.Errorf("ReadBundleDir = %v, want the bundle's own files", files)
	}
}
