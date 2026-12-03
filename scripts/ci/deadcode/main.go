// Command deadcode is the repository's dead-code gate (`task deadcode`, a
// member of `task check`). It runs the vendored golang.org/x/tools deadcode
// analyser over the whole module, test executables, generated files and the
// live, integration and clilive build tags included, and judges its report
// against two committed files:
//
//   - allowlist.tsv — `package-pattern<TAB>reason`. A pattern is an import
//     path, or an import path ending in `/...` for the whole tree under it.
//     Every function the analyser reports in a matching package is accepted.
//     An entry that matches nothing any more is STALE and fails the gate, so
//     the allowlist never outlives what it excuses.
//   - baseline.tsv — `package-path<TAB>function`, the dead functions the
//     repository carried when the gate was introduced, outside the allowlist.
//     It is a ratchet: a reported function absent from the baseline is NEW
//     dead code and fails the gate; a baseline entry the analyser no longer
//     reports is FIXED and fails the gate until it leaves the baseline, so the
//     baseline only ever shrinks and never hides a removed defect.
//
// Usage, from the repository root:
//
//	go run -mod=vendor ./scripts/ci/deadcode          # run the analyser and judge
//	go run -mod=vendor ./scripts/ci/deadcode -prune   # also drop FIXED entries from the baseline
//	go run -mod=vendor ./scripts/ci/deadcode -report r.json  # judge a saved `deadcode -json` report
//
// -prune only removes entries; nothing in this command ever adds one. A new
// dead function is deleted, or used, or its package earns a reasoned
// allowlist entry — the baseline does not grow.
//
// Exit status: 0 nothing outside the allowlist and the baseline, and neither
// carries a stale entry; 1 the gate refuses (the findings are printed); 2 the
// gate could not judge — a usage error, an unreadable or malformed list, or an
// analyser that failed to load the program. These are the helper's own codes:
// `go run`, which `task deadcode` uses, prints `exit status 2` and then exits
// 1 for any failure, so `task -x deadcode` exits 1 for both outcomes (plain
// `task deadcode` exits 201, go-task's code for a failed command) and the printed
// line tells them apart.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// toolArgs is the analysis the gate certifies: the `go tool` invocation of
// the analyser pinned by go.mod's `tool` directive, with -test so a function
// only a test reaches is live, -generated so a file headed `// Code
// generated ... DO NOT EDIT.` is judged like any other, and the build tags
// that compile the live, integration and clilive layers so their callers
// count too.
var toolArgs = []string{"tool", "deadcode", "-test", "-generated", "-tags", "live,integration,clilive", "-json", "./..."}

const (
	defaultAllowlist = "scripts/ci/deadcode/allowlist.tsv"
	defaultBaseline  = "scripts/ci/deadcode/baseline.tsv"
)

// exitError carries the process exit status out of run.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func cannotJudge(format string, args ...any) error {
	return &exitError{code: 2, err: fmt.Errorf(format, args...)}
}

func main() {
	allowlist := flag.String("allowlist", defaultAllowlist, "the reasoned allowlist (package-pattern TAB reason)")
	baseline := flag.String("baseline", defaultBaseline, "the ratchet baseline (package-path TAB function)")
	report := flag.String("report", "", "judge this saved `deadcode -json` report instead of running the analyser")
	prune := flag.Bool("prune", false, "remove FIXED entries from the baseline file before judging")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "deadcode: unexpected arguments %q\n", flag.Args())
		os.Exit(2)
	}

	err := run(options{
		allowlist: *allowlist,
		baseline:  *baseline,
		report:    *report,
		prune:     *prune,
		analyse:   runAnalyser,
	}, os.Stdout)
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "deadcode:", err)
	var e *exitError
	if errors.As(err, &e) {
		os.Exit(e.code)
	}
	os.Exit(2)
}

type options struct {
	allowlist, baseline, report string
	prune                       bool
	// analyse produces the analyser's JSON report when no saved report is
	// given.
	analyse func() ([]byte, error)
}

// runAnalyser runs the pinned analyser with toolArgs. Its stderr passes
// through, so a load error reaches the reader verbatim.
func runAnalyser() ([]byte, error) {
	cmd := exec.Command("go", toolArgs...)
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=vendor")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go %s: %w", strings.Join(toolArgs, " "), err)
	}
	return out.Bytes(), nil
}

func run(opts options, stdout io.Writer) error {
	allow, err := readAllowlist(opts.allowlist)
	if err != nil {
		return cannotJudge("%w", err)
	}
	base, err := readBaseline(opts.baseline)
	if err != nil {
		return cannotJudge("%w", err)
	}
	if err := allow.refuseOverlap(base); err != nil {
		return cannotJudge("%w", err)
	}

	var raw []byte
	if opts.report != "" {
		raw, err = os.ReadFile(opts.report)
	} else {
		raw, err = opts.analyse()
	}
	if err != nil {
		return cannotJudge("the analyser did not produce a report: %w", err)
	}
	reported, err := parseReport(raw)
	if err != nil {
		return cannotJudge("%w", err)
	}

	v := judge(reported, allow, base)
	if opts.prune && len(v.fixed) > 0 {
		if err := writeBaseline(opts.baseline, base.without(v.fixed)); err != nil {
			return cannotJudge("%w", err)
		}
		fmt.Fprintf(stdout, "deadcode: pruned %d fixed entr%s from %s\n", len(v.fixed), plural(len(v.fixed), "y", "ies"), opts.baseline)
		v.fixed = nil
	}
	v.print(stdout, opts.allowlist, opts.baseline)
	if v.refuses() {
		return &exitError{code: 1, err: errors.New("refused: see the findings above")}
	}
	return nil
}

// key identifies a dead function across edits: its package import path and
// its receiver-qualified name. Positions move with every edit above them, so
// they are reported, never compared.
type key struct{ pkg, fn string }

func (k key) String() string { return k.pkg + "\t" + k.fn }

type deadFunc struct {
	key
	position string
}

// reportJSON mirrors the analyser's -json Package records.
type reportJSON []struct {
	Name  string
	Path  string
	Funcs []struct {
		Name     string
		Position struct {
			File      string
			Line, Col int
		}
		Generated bool
		Marker    bool
	}
}

func parseReport(raw []byte) ([]deadFunc, error) {
	var rep reportJSON
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	// The analyser prints `null` for an empty report.
	if err := dec.Decode(&rep); err != nil {
		return nil, fmt.Errorf("parse the analyser report: %w", err)
	}
	if dec.More() {
		return nil, errors.New("parse the analyser report: data after the JSON array")
	}
	seen := map[key]bool{}
	var out []deadFunc
	for _, p := range rep {
		if p.Path == "" {
			return nil, errors.New("the analyser report holds a package with no path")
		}
		for _, f := range p.Funcs {
			if f.Name == "" {
				return nil, fmt.Errorf("the analyser report holds a function with no name in %s", p.Path)
			}
			k := key{p.Path, f.Name}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, deadFunc{key: k, position: fmt.Sprintf("%s:%d:%d", f.Position.File, f.Position.Line, f.Position.Col)})
		}
	}
	return out, nil
}

type allowEntry struct {
	pattern, reason string
	line            int
}

// matches reports whether an import path falls under the entry: the exact
// path, or for a `/...` pattern the path and everything below it.
func (e allowEntry) matches(pkg string) bool {
	if prefix, ok := strings.CutSuffix(e.pattern, "/..."); ok {
		return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
	}
	return pkg == e.pattern
}

type allowlist []allowEntry

func (a allowlist) match(pkg string) int {
	for i, e := range a {
		if e.matches(pkg) {
			return i
		}
	}
	return -1
}

// refuseOverlap fails a baseline entry an allowlist entry already covers: the
// ratchet would then count it twice and the allowlist's staleness check would
// read it as live.
func (a allowlist) refuseOverlap(b baseline) error {
	for _, k := range b.keys {
		if i := a.match(k.pkg); i >= 0 {
			return fmt.Errorf("baseline entry %q is inside allowlist pattern %q (line %d): drop it from the baseline", k.String(), a[i].pattern, a[i].line)
		}
	}
	return nil
}

func readLines(path string, fn func(line int, fields []string) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		text := sc.Text()
		if strings.TrimSpace(text) == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if err := fn(n, strings.Split(text, "\t")); err != nil {
			return fmt.Errorf("%s:%d: %w", path, n, err)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

func readAllowlist(path string) (allowlist, error) {
	var out allowlist
	err := readLines(path, func(line int, fields []string) error {
		if len(fields) != 2 {
			return fmt.Errorf("want `package-pattern<TAB>reason`, got %d field(s)", len(fields))
		}
		pattern, reason := fields[0], strings.TrimSpace(fields[1])
		if pattern == "" || strings.ContainsAny(pattern, " *") || strings.Contains(strings.TrimSuffix(pattern, "/..."), "...") {
			return fmt.Errorf("pattern %q is neither an import path nor an import path with a /... suffix", pattern)
		}
		if reason == "" {
			return fmt.Errorf("pattern %q gives no reason: an allowlist entry is an argument, not a mute", pattern)
		}
		for _, e := range out {
			if e.pattern == pattern {
				return fmt.Errorf("pattern %q is listed twice (first at line %d)", pattern, e.line)
			}
		}
		out = append(out, allowEntry{pattern: pattern, reason: reason, line: line})
		return nil
	})
	return out, err
}

type baseline struct {
	keys []key
	has  map[key]bool
}

func (b baseline) without(drop []key) []key {
	gone := map[key]bool{}
	for _, k := range drop {
		gone[k] = true
	}
	var out []key
	for _, k := range b.keys {
		if !gone[k] {
			out = append(out, k)
		}
	}
	return out
}

func readBaseline(path string) (baseline, error) {
	b := baseline{has: map[key]bool{}}
	err := readLines(path, func(line int, fields []string) error {
		if len(fields) != 2 || fields[0] == "" || fields[1] == "" {
			return errors.New("want `package-path<TAB>function`")
		}
		k := key{fields[0], fields[1]}
		if b.has[k] {
			return fmt.Errorf("entry %q is listed twice", k.String())
		}
		b.has[k] = true
		b.keys = append(b.keys, k)
		return nil
	})
	return b, err
}

const baselineHeader = `# The dead-code ratchet of scripts/ci/deadcode: package-path<TAB>function.
# Every line is a function the analyser reports today, outside allowlist.tsv.
# The list only shrinks: delete the function, then its line (task deadcode:prune).
# A new dead function is never added here.
`

func writeBaseline(path string, keys []key) error {
	var buf bytes.Buffer
	buf.WriteString(baselineHeader)
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b key) int { return strings.Compare(a.String(), b.String()) })
	for _, k := range sorted {
		buf.WriteString(k.String())
		buf.WriteByte('\n')
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

type verdict struct {
	fresh   []deadFunc   // reported, outside the allowlist, absent from the baseline
	fixed   []key        // in the baseline, no longer reported
	stale   []allowEntry // allowlist entries matching no reported function
	allowed int          // reported functions an allowlist entry accepts
	ratchet int          // reported functions the baseline holds
}

func (v verdict) refuses() bool { return len(v.fresh)+len(v.fixed)+len(v.stale) > 0 }

func judge(reported []deadFunc, allow allowlist, base baseline) verdict {
	var v verdict
	used := make([]bool, len(allow))
	live := map[key]bool{}
	for _, f := range reported {
		if i := allow.match(f.pkg); i >= 0 {
			used[i] = true
			v.allowed++
			continue
		}
		live[f.key] = true
		if base.has[f.key] {
			v.ratchet++
			continue
		}
		v.fresh = append(v.fresh, f)
	}
	for _, k := range base.keys {
		if !live[k] {
			v.fixed = append(v.fixed, k)
		}
	}
	for i, e := range allow {
		if !used[i] {
			v.stale = append(v.stale, e)
		}
	}
	return v
}

func (v verdict) print(w io.Writer, allowPath, basePath string) {
	for _, f := range v.fresh {
		fmt.Fprintf(w, "NEW dead code: %s: %s.%s — delete it or use it; the baseline does not grow\n", f.position, f.pkg, f.fn)
	}
	for _, k := range v.fixed {
		fmt.Fprintf(w, "FIXED, still in %s: %s.%s — remove its line (task deadcode:prune)\n", basePath, k.pkg, k.fn)
	}
	for _, e := range v.stale {
		fmt.Fprintf(w, "STALE allowlist entry %s:%d: %s matches no dead function any more — remove it\n", allowPath, e.line, e.pattern)
	}
	fmt.Fprintf(w, "deadcode: %d allowlisted, %d in the baseline, %d new, %d fixed, %d stale allowlist entr%s\n",
		v.allowed, v.ratchet, len(v.fresh), len(v.fixed), len(v.stale), plural(len(v.stale), "y", "ies"))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
