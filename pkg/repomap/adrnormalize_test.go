package repomap

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/mdcode"
)

// The ADR corpus was written in five status spellings before the header
// grammar existed. normalizeADRCorpus is the mechanical rewrite that brought
// it into the grammar: run once with -normalize-adr-headers, it rewrote the
// headers in place, explicit edits included; run without it, it asserts the
// committed corpus is the fixed point of its generic rules (the status
// rewrite and the reciprocal fill), so a record merged in a legacy spelling
// is named here as well as by the map's refusal. The explicit edits are
// replayed only when migrating, and the records they touched move on as any
// record may: an edit whose record holds neither its old nor its new text is
// skipped when that record reads under the grammar, and refused otherwise.
//
//	go test ./pkg/repomap/ -run TestTheADRCorpusIsTheNormalizersFixedPoint -args -normalize-adr-headers
var normalizeADRHeaders = flag.Bool("normalize-adr-headers", false,
	"rewrite docs/adr headers into the status grammar, in place")

// adrLegacyStatusForms are the status spellings the corpus carried, each
// with the value it captures. The first is the grammar's own prefix, which
// the rewrite still visits to map a word outside the closed set.
var adrLegacyStatusForms = []struct {
	name string
	re   *regexp.Regexp
}{
	{"- **Status**:", regexp.MustCompile(`^- \*\*Status\*\*: (.*)$`)},
	{"Status:", regexp.MustCompile(`^Status: (.*)$`)},
	{"- Status:", regexp.MustCompile(`^- Status: (.*)$`)},
	{"**Status:**", regexp.MustCompile(`^\*\*Status:\*\* (.*)$`)},
}

// adrLegacyStatusWords maps the words the corpus used to the grammar's.
// Arbitrated (ADR-121, ADR-129) records an operator's decision on a design:
// it is Accepted.
var adrLegacyStatusWords = map[string]string{
	"accepted":   "Accepted",
	"proposed":   "Proposed",
	"arbitrated": "Accepted",
}

// adrHeaderEdit is one record no generic rule reads. When migrating it
// applies once: its old text is replaced, its new text is already there, or
// the record has moved on and reads under the grammar.
type adrHeaderEdit struct {
	file, old, new, why string
}

// adrHeaderEdits are the corpus's: a header that has no status line, an
// inline one, and the relation lines whose spelling or target the grammar
// refuses.
var adrHeaderEdits = []adrHeaderEdit{
	{
		file: "002-editor-runview-separation.md",
		old:  "# ADR-002: Separating the Run console from the Workflow editor\n\n## Context",
		new:  "# ADR-002: Separating the Run console from the Workflow editor\n\n- **Status**: Accepted\n\n## Context",
		why:  "no header at all; the record documents a shipped design (its Decision: the run console \"is implemented as a separate page\")",
	},
	{
		file: "123-run-bundle-dek-in-envelope.md",
		old:  "Date: 2026-10-06. Status: accepted (operator decision, sovereign pools P4-b / D13).\n",
		new:  "Date: 2026-10-06.\n- **Status**: Accepted (operator decision, sovereign pools P4-b / D13).\n",
		why:  "the status is inline in the date sentence",
	},
	{
		file: "061-per-backend-system-prompt-composition-mode.md",
		old:  "- **Amended by** [119-ambient-context-policy.md](119-ambient-context-policy.md): the\n",
		new:  "- **Amended by**: [119-ambient-context-policy.md](119-ambient-context-policy.md) — the\n",
		why:  "the key's colon sits after the target",
	},
	{
		file: "085-pi-as-execution-backend.md",
		old:  "- **Supersedes nothing; extends** [ADR-065]",
		new:  "- **Extends**: [ADR-065]",
		why:  "a relation key that states no relation; the extension it records keeps the key ADR-089 uses",
	},
	{
		file: "087-cross-backend-model-fallback-chain.md",
		old:  "- **Supersedes**: the deferral recorded in\n  [ADR-004](004-provider-fallback-chain.md) §Decision (5) and Alternative #1\n",
		new:  "- **Amends**: [ADR-004](004-provider-fallback-chain.md) — supersedes the deferral recorded in its §Decision (5) and Alternative #1\n",
		why:  "a partial supersession: ADR-004 stays in force, so the relation is Amends",
	},
	{
		file: "089-session-persist.md",
		old:  "- **Supersedes**: nothing\n",
		new:  "",
		why:  "a relation line naming no record",
	},
	{
		file: "099-public-contracts.md",
		old:  "**Amends:** ADR-098 § 16 (the reserved `runtime_semantics` axis)\n",
		new:  "- **Amends**: [ADR-098](098-dsl-versioning-and-authoring-surface.md) § 16 (the reserved `runtime_semantics` axis)\n",
		why:  "a bare number two records share; § 16 and `runtime_semantics` are 098-dsl-versioning-and-authoring-surface.md's",
	},
}

// normalizeADRStatusValue writes one status value in the grammar: an opening
// bold span is unwrapped, a word outside the grammar mapped, the note after
// it kept. A word already in the grammar stays as written.
func normalizeADRStatusValue(value string) (string, error) {
	if strings.HasPrefix(value, "**") {
		end := strings.Index(value[2:], "**")
		if end < 0 {
			return "", fmt.Errorf("unclosed bold span in %q", value)
		}
		value = value[2:2+end] + value[4+end:]
	}
	word := adrStatusWordRe.FindString(value)
	if isADRStatus(word) {
		return adrStatusPrefix + " " + value, nil
	}
	mapped, ok := adrLegacyStatusWords[strings.ToLower(word)]
	if !ok {
		return "", fmt.Errorf("status word %q has no mapping into %v", word, adrStatuses)
	}
	return adrStatusPrefix + " " + mapped + value[len(word):], nil
}

// normalizeADRStatus rewrites the status line of one record's header. It
// skips front matter and fenced code the way the map's reader does, so a
// record the map reads is its fixed point.
func normalizeADRStatus(text string) (string, error) {
	lines := strings.Split(text, "\n")
	var fence mdcode.FenceScanner
	var front mdcode.FrontMatterScanner
	for i, line := range lines {
		if front.Skip(line) || fence.Code(line) {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			break
		}
		for _, form := range adrLegacyStatusForms {
			m := form.re.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			out, err := normalizeADRStatusValue(m[1])
			if err != nil {
				return "", fmt.Errorf("line %d: %w", i+1, err)
			}
			lines[i] = out
			return strings.Join(lines, "\n"), nil
		}
	}
	return text, nil
}

// normalizeADRCorpus rewrites every record's header into the grammar —
// explicit edits, then the status line, then the reciprocal relation line a
// record's target is missing — and returns the corpus the map reads without
// a problem.
func normalizeADRCorpus(corpus map[string]string, edits []adrHeaderEdit) (map[string]string, error) {
	out := make(map[string]string, len(corpus))
	for file, text := range corpus {
		out[file] = text
	}
	for _, e := range edits {
		text, ok := out[e.file]
		switch {
		case !ok:
			return nil, fmt.Errorf("edit for %s: no such record", e.file)
		case strings.Contains(text, e.old):
			out[e.file] = strings.Replace(text, e.old, e.new, 1)
		case e.new == "" || strings.Contains(text, e.new):
		default:
			row, err := readDocRowFrom(strings.NewReader(text), "docs/adr/"+e.file)
			if err != nil {
				return nil, err
			}
			if len(row.ADR.problems) > 0 {
				return nil, fmt.Errorf("edit for %s (%s) matches neither its old nor its new text, and the record does not read under the grammar:\n  %s",
					e.file, e.why, strings.Join(row.ADR.problems, "\n  "))
			}
		}
	}
	files := make([]string, 0, len(out))
	for file := range out {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		text, err := normalizeADRStatus(out[file])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		out[file] = text
	}

	headers, err := readADRHeaders(out, files)
	if err != nil {
		return nil, err
	}
	byFile := map[string]*adrHeader{}
	for _, h := range headers {
		byFile[h.file] = h
	}
	missing := map[string][]string{}
	for _, h := range headers {
		for _, rel := range adrRelations {
			for _, t := range h.relations[rel] {
				target, ok := byFile[t.file]
				if !ok || names(target.relations[rel.inverse()], h.file) {
					continue
				}
				number, _, _ := strings.Cut(h.file, "-")
				missing[t.file] = append(missing[t.file],
					fmt.Sprintf("%s [ADR-%s](%s)", rel.inverse().prefix(), number, h.file))
			}
		}
	}
	for file, add := range missing {
		sort.Strings(add)
		text, err := insertAfterStatus(out[file], add)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		out[file] = text
	}

	headers, err = readADRHeaders(out, files)
	if err != nil {
		return nil, err
	}
	if problems := checkADRCorpus(headers); len(problems) > 0 {
		return nil, fmt.Errorf("the normalized corpus is still refused:\n  %s", strings.Join(problems, "\n  "))
	}
	return out, nil
}

// insertAfterStatus places lines after a header's status bullet and the
// lines continuing it. Front matter and fenced code are skipped, as the
// map's reader skips them.
func insertAfterStatus(text string, add []string) (string, error) {
	lines := strings.Split(text, "\n")
	var fence mdcode.FenceScanner
	var front mdcode.FrontMatterScanner
	for i, line := range lines {
		if front.Skip(line) || fence.Code(line) || !strings.HasPrefix(line, adrStatusPrefix) {
			continue
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) != "" &&
			!strings.HasPrefix(lines[j], "- ") && !strings.HasPrefix(lines[j], "## ") {
			j++
		}
		out := append(append(append([]string{}, lines[:j]...), add...), lines[j:]...)
		return strings.Join(out, "\n"), nil
	}
	return "", fmt.Errorf("no status line to place %v after", add)
}

func readADRHeaders(corpus map[string]string, files []string) ([]*adrHeader, error) {
	headers := make([]*adrHeader, 0, len(files))
	for _, file := range files {
		row, err := readDocRowFrom(strings.NewReader(corpus[file]), "docs/adr/"+file)
		if err != nil {
			return nil, err
		}
		headers = append(headers, row.ADR)
	}
	return headers, nil
}

// adrStatusFormCounts counts the header lines in each status spelling,
// plus the records with none of them.
func adrStatusFormCounts(corpus map[string]string) map[string]int {
	counts := map[string]int{}
	for _, text := range corpus {
		found := false
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "## ") {
				break
			}
			for _, form := range adrLegacyStatusForms {
				if form.re.MatchString(line) {
					counts[form.name]++
					found = true
				}
			}
		}
		if !found {
			counts["none or inline"]++
		}
	}
	return counts
}

func readADRCorpus(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	corpus := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !isADRFile("docs/adr/"+e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		corpus[e.Name()] = string(b)
	}
	if len(corpus) == 0 {
		t.Fatalf("no record read from %s", dir)
	}
	return corpus
}

// normalizeADRCorpusChanges normalizes a corpus — with the explicit edits
// only when migrating — and lists the records the rewrite changed.
func normalizeADRCorpusChanges(corpus map[string]string, migrating bool) (map[string]string, []string, error) {
	var edits []adrHeaderEdit
	if migrating {
		edits = adrHeaderEdits
	}
	normalized, err := normalizeADRCorpus(corpus, edits)
	if err != nil {
		return nil, nil, err
	}
	var changed []string
	for file, text := range normalized {
		if text != corpus[file] {
			changed = append(changed, file)
		}
	}
	sort.Strings(changed)
	return normalized, changed, nil
}

func TestTheADRCorpusIsTheNormalizersFixedPoint(t *testing.T) {
	dir := filepath.Join("..", "..", "docs", "adr")
	corpus := readADRCorpus(t, dir)
	normalized, changed, err := normalizeADRCorpusChanges(corpus, *normalizeADRHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if *normalizeADRHeaders {
		t.Logf("%d records, status forms before: %v", len(corpus), adrStatusFormCounts(corpus))
		for _, file := range changed {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(normalized[file]), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("rewrote %d records, status forms after: %v", len(changed), adrStatusFormCounts(normalized))
		return
	}
	if len(changed) > 0 {
		t.Fatalf("%d record(s) are not written in the header grammar — run with -args -normalize-adr-headers, then review the diff: %v",
			len(changed), changed)
	}
}

// The corpus moves on under the grammar: a record turned Deprecated or
// Proposed, a status note edited after the date sentence, and a Superseded /
// Superseded by pair are all fixed points, not refusals.
func TestTheFixedPointAcceptsEveryGrammarValidEdit(t *testing.T) {
	corpus := map[string]string{
		"995-proposed.md":   "# ADR-995\n\n- **Status**: Proposed\n\n## Context\n",
		"996-moved-on.md":   "# ADR-996\n\nDate: 2026-10-06.\n- **Status**: Accepted (operator decision, P4-b / D13; implemented).\n\n## Context\n",
		"997-deprecated.md": "# ADR-997\n\n- **Status**: Deprecated (2026-12-01)\n\n## Context\n",
		"998-old.md":        "# ADR-998\n\n- **Status**: Superseded (2026-12-01)\n- **Superseded by**: [ADR-999](999-new.md)\n\n## Context\n",
		"999-new.md":        "# ADR-999\n\n- **Status**: Accepted\n- **Supersedes**: [ADR-998](998-old.md)\n\n## Context\n",
	}
	_, changed, err := normalizeADRCorpusChanges(corpus, false)
	if err != nil {
		t.Fatalf("a grammar-valid corpus is refused by the fixed-point check: %v", err)
	}
	if len(changed) > 0 {
		t.Fatalf("a grammar-valid corpus is rewritten: %v", changed)
	}
}

// Migrating over a corpus that has moved on: an edit whose record no longer
// holds its old or new text is skipped when the record reads under the
// grammar, so the run still rewrites the record merged in a legacy spelling;
// the same edit over a record the grammar cannot read is refused.
func TestTheMigrationSkipsAnEditWhoseRecordMovedOnUnderTheGrammar(t *testing.T) {
	edits := []adrHeaderEdit{{
		file: "010-moved-on.md",
		old:  "Date: 2026-10-06. Status: accepted (operator decision).\n",
		new:  "Date: 2026-10-06.\n- **Status**: Accepted (operator decision).\n",
		why:  "the status is inline in the date sentence",
	}}
	legacy := "# ADR-011\n\n- Status: proposed — superseded in part on 2026-12-01\n\n## Context\n"
	corpus := map[string]string{
		"010-moved-on.md": "# ADR-010\n\nDate: 2026-10-06.\n- **Status**: Accepted (operator decision; implemented).\n\n## Context\n",
		"011-legacy.md":   legacy,
	}
	out, err := normalizeADRCorpus(corpus, edits)
	if err != nil {
		t.Fatalf("an edit whose record moved on under the grammar stops the migration: %v", err)
	}
	if out["010-moved-on.md"] != corpus["010-moved-on.md"] {
		t.Fatalf("the moved-on record was rewritten:\n%s", out["010-moved-on.md"])
	}
	if want := "# ADR-011\n\n- **Status**: Proposed — superseded in part on 2026-12-01\n\n## Context\n"; out["011-legacy.md"] != want {
		t.Fatalf("the legacy record is not rewritten:\n%s", out["011-legacy.md"])
	}

	corpus["010-moved-on.md"] = "# ADR-010\n\nDate: 2026-10-07. Status: accepted (operator decision).\n\n## Context\n"
	_, err = normalizeADRCorpus(corpus, edits)
	if err == nil || !strings.Contains(err.Error(), "the record does not read under the grammar") {
		t.Fatalf("an edit over a record the grammar cannot read is not refused: %v", err)
	}
}

// Each legacy spelling the corpus carried comes out in the grammar, and the
// map's own reader then reads it.
func TestTheNormalizerWritesEveryLegacyStatusFormInTheGrammar(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Status: accepted", "- **Status**: Accepted"},
		{"Status: **accepted** (2026-07-03). Supersedes the lineage +", "- **Status**: Accepted (2026-07-03). Supersedes the lineage +"},
		{"Status: **accepted (partial)** (2026-06-23) — the quad", "- **Status**: Accepted (partial) (2026-06-23) — the quad"},
		{"Status: proposed · 2026-07-17", "- **Status**: Proposed · 2026-07-17"},
		{"- Status: accepted (2026-09-05)", "- **Status**: Accepted (2026-09-05)"},
		{"**Status:** Accepted (2026-09-17)", "- **Status**: Accepted (2026-09-17)"},
		{"- **Status**: Arbitrated (2026-10-02 — the operator's decisions)", "- **Status**: Accepted (2026-10-02 — the operator's decisions)"},
		{"- **Status**: Proposed", "- **Status**: Proposed"},
		{"- **Status**: Deprecated (2026-12-01)", "- **Status**: Deprecated (2026-12-01)"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := normalizeADRStatus("# ADR-001: A decision\n\n" + tc.in + "\n\n## Context\n\nBecause.\n")
			if err != nil {
				t.Fatal(err)
			}
			want := "# ADR-001: A decision\n\n" + tc.want + "\n\n## Context\n\nBecause.\n"
			if got != want {
				t.Fatalf("got\n%s\nwant\n%s", got, want)
			}
			row, err := readDocRowFrom(strings.NewReader(got), "docs/adr/001-a-decision.md")
			if err != nil {
				t.Fatal(err)
			}
			if p := checkADRCorpus([]*adrHeader{row.ADR}); len(p) > 0 {
				t.Fatalf("the rewrite is refused by the map's reader: %v", p)
			}
		})
	}
	if _, err := normalizeADRStatus("# ADR-001\n\nStatus: implemented\n"); err == nil {
		t.Fatal("a word outside the mapping was rewritten instead of refused")
	}
}

// A status spelled in front matter or in a fenced block is not the record's
// status line: the map's reader skips both, and so does the rewrite, so the
// record stays its fixed point.
func TestTheNormalizerSkipsFrontMatterAndFences(t *testing.T) {
	for _, text := range []string{
		"---\nStatus: accepted\n---\n# ADR-990\n\n- **Status**: Accepted\n\n## Context\n",
		"# ADR-990\n\n```\nStatus: accepted\n```\n\n- **Status**: Accepted\n\n## Context\n",
		"# ADR-990\n\n```\nStatus: draft\n```\n\n- **Status**: Accepted\n\n## Context\n",
	} {
		got, err := normalizeADRStatus(text)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if got != text {
			t.Fatalf("a status outside the header text was rewritten:\n%s", got)
		}
	}
}

// The reciprocal goes after the record's status bullet, not after a status
// line a fenced example in the header quotes.
func TestTheReciprocalSkipsAFencedStatusExample(t *testing.T) {
	text := "# ADR-990\n\n```markdown\n- **Status**: Accepted\n```\n\n- **Status**: Accepted\n\n## Context\n"
	got, err := insertAfterStatus(text, []string{"- **Amended by**: [ADR-991](991-y.md)"})
	if err != nil {
		t.Fatal(err)
	}
	want := "# ADR-990\n\n```markdown\n- **Status**: Accepted\n```\n\n- **Status**: Accepted\n- **Amended by**: [ADR-991](991-y.md)\n\n## Context\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A relation one side declares gains its reciprocal line on the other,
// after the status bullet and its continuation, naming the record by file.
func TestTheNormalizerWritesTheMissingReciprocal(t *testing.T) {
	corpus := map[string]string{
		"004-provider-fallback-chain.md":            "# ADR-004\n\n- **Status**: Accepted (amended, see\n  below)\n- **Date**: 2026-05-26\n\n## Context\n",
		"087-cross-backend-model-fallback-chain.md": "# ADR-087\n\n- **Status**: Accepted\n- **Amends**: [ADR-004](004-provider-fallback-chain.md) — in part\n\n## Context\n",
		"098-connector-catalog.md":                  "# ADR-098\n\n- **Status**: Proposed\n\n## Context\n",
		"098-dsl-versioning.md":                     "# ADR-098\n\n- **Status**: Accepted\n\n## Context\n",
		"099-public-contracts.md":                   "# ADR-099\n\n- **Status**: Accepted\n- **Amended by**: [ADR-100](100-next.md)\n\n## Context\n",
		"100-next.md":                               "# ADR-100\n\n- **Status**: Accepted\n- **Amends**: [ADR-098](098-dsl-versioning.md), [ADR-099](099-public-contracts.md)\n\n## Context\n",
	}
	out, err := normalizeADRCorpus(corpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "# ADR-004\n\n- **Status**: Accepted (amended, see\n  below)\n- **Amended by**: [ADR-087](087-cross-backend-model-fallback-chain.md)\n- **Date**: 2026-05-26\n\n## Context\n"
	if out["004-provider-fallback-chain.md"] != want {
		t.Fatalf("the reciprocal is not placed after the status bullet:\n%s", out["004-provider-fallback-chain.md"])
	}
	if !strings.Contains(out["098-dsl-versioning.md"], "- **Amended by**: [ADR-100](100-next.md)\n") {
		t.Fatalf("the reciprocal is missing on the record the file names:\n%s", out["098-dsl-versioning.md"])
	}
	if out["098-connector-catalog.md"] != corpus["098-connector-catalog.md"] || out["099-public-contracts.md"] != corpus["099-public-contracts.md"] {
		t.Fatal("a record the relations do not name, or one already reciprocal, was rewritten")
	}
}
