package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/corpusreading"
	"github.com/SocialGouv/iterion/internal/gittest"
)

// fakeReader is a minimal internal/mdcode: the three calls the probe makes.
// maskBody is Mask's body; the base and the head of a fixture differ there.
func fakeReader(maskBody string) string {
	return `package mdcode

import "strings"

func Lines(s string) []string { return strings.Split(s, "\n") }

func Mask(s string) string { ` + maskBody + ` }

type FenceScanner struct{ in bool }

func (f *FenceScanner) Code(line string) bool {
	if strings.HasPrefix(line, "` + "```" + `") {
		f.in = !f.in
		return true
	}
	return f.in
}
`
}

const (
	maskSame       = `return s`
	maskBackticks  = `return strings.ReplaceAll(s, "` + "`" + `", " ")`
	maskTrailingNL = `return strings.TrimSuffix(s, "\n")`
)

// fixture is a module named as this repository, holding a fake reader, the
// probe and two docs, committed as the base. It returns the repository and
// the base commit.
func fixture(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	gittest.InitRepo(t, dir)
	goLine := strings.Join(strings.SplitN(strings.TrimPrefix(runtime.Version(), "go"), ".", 3)[:2], ".")
	write(t, dir, map[string]string{
		"go.sum":                         "",
		"go.mod":                         "module github.com/SocialGouv/iterion\n\ngo " + goLine + "\n",
		"internal/mdcode/mdcode.go":      fakeReader(maskSame),
		probeDir + "/main.go":            string(probeSource),
		"docs/with-code-span.md":         "# a\n\nrun `task check`\n",
		"docs/plain.md":                  "# b\n\nno span here\n",
		"internal/mdcode/mdcode_test.go": "package mdcode\n",
	})
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "base")
	return dir, strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// commitHead commits files on top of the base as the pull request's head.
func commitHead(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	write(t, dir, files)
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "head")
}

func runIn(t *testing.T, dir, base string, accepted bool) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), options{root: dir, base: base, accepted: accepted, out: &out})
	return out.String(), err
}

// A reader change that moves the reading of a file the pull request edits is
// refused, naming that file alone and the label; with the label it is
// listed for the review instead.
func TestAReaderChangeOnAnEditedFileIsRefusedUnlessLabelled(t *testing.T) {
	dir, base := fixture(t)
	commitHead(t, dir, map[string]string{
		"internal/mdcode/mdcode.go": fakeReader(maskBackticks),
		"docs/with-code-span.md":    "# a\n\nrun `task check`\n\nedited\n",
		"docs/plain.md":             "# b\n\nno span here\n\nedited\n",
	})
	out, err := runIn(t, dir, base, false)
	if err == nil {
		t.Fatalf("a reader change that moves an edited file's reading passed:\n%s", out)
	}
	if msg := err.Error(); !strings.Contains(msg, "docs/with-code-span.md") || strings.Contains(msg, "docs/plain.md") || !strings.Contains(msg, "`"+Label+"`") {
		t.Fatalf("the refusal must name docs/with-code-span.md alone and the label: %v", err)
	}
	out, err = runIn(t, dir, base, true)
	if err != nil {
		t.Fatalf("a labelled reader change was refused: %v", err)
	}
	if !strings.Contains(out, "ACCEPTED") || !strings.Contains(out, "docs/with-code-span.md") || strings.Contains(out, "docs/plain.md") {
		t.Fatalf("the accepted change must list the moved file for the review:\n%s", out)
	}
}

// The golden's own blind spot is exactly this: the same change with no edit
// to the file it moves is the golden's to see, and passes here.
func TestAReaderChangeThatMovesNoEditedFilePasses(t *testing.T) {
	dir, base := fixture(t)
	commitHead(t, dir, map[string]string{
		"internal/mdcode/mdcode.go": fakeReader(maskBackticks),
		"docs/plain.md":             "# b\n\nno span here\n\nedited\n",
	})
	out, err := runIn(t, dir, base, false)
	if err != nil || !strings.Contains(out, "read the same") {
		t.Fatalf("err %v, out:\n%s\nwant the edited file read the same by both readers", err, out)
	}
}

func TestNoReaderChangeReadsNothing(t *testing.T) {
	for name, head := range map[string]map[string]string{
		"a doc edit": {"docs/with-code-span.md": "# a\n\nrun `task check`\n\nedited\n"},
		"a test of the reader": {
			"internal/mdcode/mdcode_test.go": "package mdcode\n\n// edited\n",
			"docs/with-code-span.md":         "# a\n\nrun `task check`\n\nedited\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, base := fixture(t)
			commitHead(t, dir, head)
			out, err := runIn(t, dir, base, false)
			if err != nil || !strings.Contains(out, "no reader change") {
				t.Fatalf("err %v, out:\n%s\nwant no reader change", err, out)
			}
		})
	}
}

func TestAReaderChangeWithNoEditedCorpusFilePasses(t *testing.T) {
	dir, base := fixture(t)
	commitHead(t, dir, map[string]string{"internal/mdcode/mdcode.go": fakeReader(maskTrailingNL)})
	out, err := runIn(t, dir, base, false)
	if err != nil || !strings.Contains(out, "no corpus file edited") {
		t.Fatalf("err %v, out:\n%s\nwant the golden left to witness it", err, out)
	}
}

// A reader whose API the probe no longer builds against is a reader change
// too: refused without the label, accepted with it.
func TestABaseReaderThatCannotBuildTheProbeIsRefusedUnlessLabelled(t *testing.T) {
	dir, base := fixture(t)
	// The head renames Mask, and its probe follows: the base's reader has no
	// MaskAll for the head's probe to call.
	headProbe := strings.ReplaceAll(string(probeSource), "mdcode.Mask(", "mdcode.MaskAll(")
	commitHead(t, dir, map[string]string{
		"internal/mdcode/mdcode.go": strings.Replace(fakeReader(maskSame), "func Mask(", "func MaskAll(", 1),
		probeDir + "/main.go":       headProbe,
		"docs/plain.md":             "# b\n\nedited\n",
	})
	saved := probeSource
	probeSource = []byte(headProbe)
	defer func() { probeSource = saved }()
	if _, err := runIn(t, dir, base, false); err == nil || !strings.Contains(err.Error(), "could not read") || !strings.Contains(err.Error(), Label) {
		t.Fatalf("err %v, want the unbuildable base reader refused, naming the label", err)
	}
	if out, err := runIn(t, dir, base, true); err != nil || !strings.Contains(out, "ACCEPTED") {
		t.Fatalf("err %v, out:\n%s\nwant it accepted under the label", err, out)
	}
}

func TestTheBaseMustBeACommit(t *testing.T) {
	dir, _ := fixture(t)
	if _, err := runIn(t, dir, "", false); err == nil || !strings.Contains(err.Error(), "-base is required") {
		t.Fatalf("err %v, want -base required", err)
	}
	if _, err := runIn(t, dir, "no-such-ref", false); err == nil || !strings.Contains(err.Error(), "is not a commit here") {
		t.Fatalf("err %v, want an unknown base refused", err)
	}
}

func TestIsReaderCode(t *testing.T) {
	for p, want := range map[string]bool{
		"internal/mdcode/mask.go":                        true,
		"internal/mdcode/mask_test.go":                   false,
		"internal/mdcode/testdata/committed-reading.txt": false,
		"internal/mdcode/testdata/fixture.go":            false,
		"internal/mdcode/README.md":                      false,
	} {
		if got := isReaderCode(p); got != want {
			t.Errorf("isReaderCode(%q) = %v, want %v", p, got, want)
		}
	}
}

// The probe reads as the golden does: on files of this repository, its
// output is corpusreading's reading, so the witness and the golden judge the
// same thing.
func TestTheProbeReadsAsTheGolden(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := corpusreading.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	var files []string
	for _, e := range entries {
		if slices.Contains([]string{"AGENTS.md", "docs/merge-policy.md", "Taskfile.yml"}, e.Path) {
			want[e.Path] = fmt.Sprintf("%x\t%x", e.Mask, e.Code)
			files = append(files, e.Path)
		}
	}
	if len(files) != 3 {
		t.Fatalf("the corpus walk did not reach the three sample files: %v", files)
	}
	got, err := probe(context.Background(), root, root, files, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range files {
		if got[p] != want[p] {
			t.Errorf("%s: the probe reads %q, the golden %q", p, got[p], want[p])
		}
	}
}

// The probe the base builds is the head's own file, embedded byte for byte.
func TestTheEmbeddedProbeIsTheProbeFile(t *testing.T) {
	onDisk, err := os.ReadFile(filepath.Join("probe", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, probeSource) {
		t.Fatal("the embedded probe is not probe/main.go")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("the witness runs go: %v", err)
	}
}

// A base the witness cannot extract is the witness's failure, never a
// reader change: the label does not accept it.
func TestAnUnextractableBaseIsAnErrorEvenLabelled(t *testing.T) {
	dir, base := fixture(t)
	gittest.Run(t, dir, "rm", "-q", "go.sum")
	gittest.Run(t, dir, "commit", "-q", "-m", "no go.sum")
	base = strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	commitHead(t, dir, map[string]string{
		"go.sum":                    "",
		"internal/mdcode/mdcode.go": fakeReader(maskBackticks),
		"docs/with-code-span.md":    "# a\n\nrun `task check`\n\nedited\n",
	})
	if _, err := runIn(t, dir, base, true); err == nil || !strings.Contains(err.Error(), "extract the base's reader") {
		t.Fatalf("err %v, want the extraction failure reported even under the label", err)
	}
}
