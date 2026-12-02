// Command readerchange is the witness of a reader change confined to the
// files a pull request edits (#3979).
//
// The committed-reading golden (internal/corpusreading) pins how
// internal/mdcode reads every corpus file, keyed by the file's content: a
// file edited since its pin is not checked. So a change to the reader that
// moves only the reading of files the same pull request edits passes the
// golden, and the next release cut pins it with nobody having looked.
//
// When the pull request changes internal/mdcode's code, this reads each
// corpus file it edits twice, on the head's content: with the head's reader
// and with the base's. The base's reader is the base's internal/mdcode,
// extracted from git into a scratch directory, and both are run through the
// same probe (./probe). A reading that differs is refused, unless the pull
// request says the change is deliberate — the `reader-change` label, passed
// as -accepted — in which case the moved files are listed for the review.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/internal/corpusreading"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
)

// probeSource is the probe, written into the base's tree so that the base's
// reader builds it.
//
//go:embed probe/main.go
var probeSource []byte

// probeDir is where the probe lives, in the head's tree and in the base's.
const probeDir = "scripts/ci/readerchange/probe"

// readerDir holds the reader's code.
const readerDir = "internal/mdcode"

// Label is the pull request label that says a reader change is deliberate.
const Label = "reader-change"

type options struct {
	root     string
	base     string
	accepted bool
	out      io.Writer
}

func main() {
	var o options
	flag.StringVar(&o.root, "root", ".", "the pull request's tree, at its head")
	flag.StringVar(&o.base, "base", "", "the commit the pull request merges into (required)")
	flag.BoolVar(&o.accepted, "accepted", false, "the pull request carries the `"+Label+"` label: a moved reading is listed, not refused")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "readerchange: unexpected arguments %q\n", flag.Args())
		os.Exit(2)
	}
	o.out = os.Stdout
	if err := run(context.Background(), o); err != nil {
		fmt.Fprintf(os.Stderr, "readerchange: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) error {
	if o.base == "" {
		return errors.New("-base is required: the commit the pull request merges into")
	}
	root, err := filepath.EvalSymlinks(o.root)
	if err != nil {
		return fmt.Errorf("resolve the tree: %w", err)
	}
	base, err := git(ctx, root, nil, "rev-parse", "--verify", "--quiet", o.base+"^{commit}")
	if err != nil {
		return fmt.Errorf("the base %q is not a commit here (fetch it first): %w", o.base, err)
	}
	base = strings.TrimSpace(base)

	changed, err := gitLines(ctx, root, "diff", "--name-only", base, "HEAD", "--", readerDir)
	if err != nil {
		return err
	}
	code := slices.DeleteFunc(changed, func(p string) bool { return !isReaderCode(p) })
	if len(code) == 0 {
		fmt.Fprintf(o.out, "no reader change: %s's code is the same at %s and HEAD\n", readerDir, short(base))
		return nil
	}
	fmt.Fprintf(o.out, "a reader change: %s\n", strings.Join(code, ", "))

	edited, err := gitLines(ctx, root, "diff", "--name-only", "--diff-filter=AMR", base, "HEAD")
	if err != nil {
		return err
	}
	files := slices.DeleteFunc(edited, func(p string) bool { return !corpusreading.InCorpus(p) })
	if len(files) == 0 {
		fmt.Fprintln(o.out, "no corpus file edited: the golden reads every corpus file against its pin, and holds the change")
		return nil
	}

	head, err := probe(ctx, root, root, files, "")
	if err != nil {
		return fmt.Errorf("read the edited files with the head's reader: %w", err)
	}
	// The scratch tree is this run's own, made here and removed here.
	scratch, err := os.MkdirTemp("", "readerchange-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := extractBase(ctx, root, base, scratch); err != nil {
		return fmt.Errorf("extract the base's reader: %w", err)
	}
	baseReading, baseErr := probe(ctx, scratch, root, files, "-mod=readonly")
	if baseErr != nil {
		msg := fmt.Sprintf("the base's reader could not read the edited files (%v) — the reader's API changed under the probe, or its code needs more than the module's internal tree", baseErr)
		if o.accepted {
			fmt.Fprintf(o.out, "ACCEPTED (the `%s` label): %s\n", Label, msg)
			return nil
		}
		return fmt.Errorf("%s; if the reader change is deliberate, label the pull request `%s`", msg, Label)
	}
	moved := movedReadings(head, baseReading)
	if len(moved) == 0 {
		fmt.Fprintf(o.out, "the %d edited corpus file(s) read the same with the base's reader and the head's: the change moves no reading the golden does not see\n", len(files))
		return nil
	}
	if o.accepted {
		fmt.Fprintf(o.out, "ACCEPTED (the `%s` label): the reader change moves the reading of %d edited file(s) — review them: %s\n", Label, len(moved), strings.Join(moved, ", "))
		return nil
	}
	return fmt.Errorf("the reader change moves the reading of %d file(s) this pull request edits, which the golden does not check: %s — if that is the change's point, label the pull request `%s` and review those files' reading; otherwise it is the regression the golden cannot see", len(moved), strings.Join(moved, ", "), Label)
}

// isReaderCode says whether a path under internal/mdcode is the reader's code:
// a Go file that is neither a test nor test data.
func isReaderCode(p string) bool {
	return strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") && !slices.Contains(strings.Split(p, "/"), "testdata")
}

// movedReadings lists, in order, the files whose two readings differ.
func movedReadings(head, base map[string]string) []string {
	var moved []string
	for p, r := range head {
		if base[p] != r {
			moved = append(moved, p)
		}
	}
	slices.Sort(moved)
	return moved
}

// extractBase writes into dir what the base's reader needs to build the
// probe: the module files, the internal tree and the probe itself, the head's
// copy of it. It reads them from git, so the working tree is never touched.
func extractBase(ctx context.Context, root, base, dir string) error {
	var archive bytes.Buffer
	if _, err := git(ctx, root, &archive, "archive", "--format=tar", base, "--", "go.mod", "go.sum", "internal"); err != nil {
		return err
	}
	tr := tar.NewReader(&archive)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the base's archive: %w", err)
		}
		name := path.Clean(h.Name)
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("the base's archive holds %q, outside its root", h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("write %s: %w", name, err)
			}
		}
	}
	probeFile := filepath.Join(dir, filepath.FromSlash(probeDir), "main.go")
	if err := os.MkdirAll(filepath.Dir(probeFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(probeFile, probeSource, 0o644)
}

// probe runs the probe built in tree on the files of root, and returns each
// file's reading. modFlag is go's -mod for that tree: none for the head's,
// which builds as the repository does (its vendor directory), readonly for
// the base's, which holds no vendor directory and needs none — the reader
// imports the standard library and the module's own packages.
func probe(ctx context.Context, tree, root string, files []string, modFlag string) (map[string]string, error) {
	args := []string{"run"}
	if modFlag != "" {
		args = append(args, modFlag)
	}
	cmd := exec.CommandContext(ctx, "go", append(args, "./"+probeDir, root)...)
	cmd.Dir = tree
	cmd.Env = append(gitlib.SanitizeEnv(os.Environ()), "GOFLAGS=")
	cmd.Stdin = strings.NewReader(strings.Join(files, "\n") + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go run %s in %s: %v: %s", probeDir, tree, err, strings.TrimSpace(stderr.String()))
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n") {
		p, reading, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("the probe in %s printed %q, not a path and a reading", tree, line)
		}
		out[p] = reading
	}
	for _, p := range files {
		if _, ok := out[p]; !ok {
			return nil, fmt.Errorf("the probe in %s printed no reading for %s", tree, p)
		}
	}
	return out, nil
}

func git(ctx context.Context, dir string, stdout io.Writer, args ...string) (string, error) {
	// core.quotePath off: a path with a non-ASCII byte is printed as is,
	// not quoted and escaped.
	cmd := exec.CommandContext(ctx, "git", gitlib.NoRunHooks(append([]string{"-c", "core.quotePath=false", "-C", dir}, args...)...)...)
	cmd.Env = gitlib.SanitizeEnv(os.Environ())
	var out, stderr bytes.Buffer
	if stdout != nil {
		cmd.Stdout = stdout
	} else {
		cmd.Stdout = &out
	}
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), nil
}

func gitLines(ctx context.Context, dir string, args ...string) ([]string, error) {
	out, err := git(ctx, dir, nil, args...)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

func short(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}
