package docsguard

import (
	"regexp"
	"strings"
	"testing"
)

// ADR-178 records the operator's decision D1: claw is the only harness, and
// claude_code is a frozen bridge until v9. The two doctrine surfaces every
// session reads — AGENTS.md and the backend addendum of docs/philosophy.md —
// called claw and claude_code interchangeable, and a revert or a stale merge
// would put the sentence back without anyone deciding it. This guard keeps the
// two surfaces saying the decision, in both directions:
//
//   - no paragraph of either that names `claude_code` calls it
//     interchangeable (clawOnlyInterchangeableClaim);
//   - each still states claw as the only harness and claude_code as frozen,
//     and links the record, so the decision cannot be quietly dropped either.
//
// A paragraph is read with its line breaks joined, so a sentence wrapped over
// two lines is still the sentence it is. The other teaching pages
// (docs/backends.md and its siblings) are out of reach here: their sweep is
// plan unit L0-03, with its own guard.
var clawOnlyInterchangeableClaim = regexp.MustCompile(`(?i)\binterchangeab(?:le|ility)\b`)

// clawOnlyRecord is the record the doctrine surfaces link.
const clawOnlyRecord = "178-claw-is-the-only-harness.md"

// clawOnlyDoctrinePages are the doctrine surfaces and the statements each must
// keep: the decision, the freeze, the link to the record.
var clawOnlyDoctrinePages = []struct {
	path []string
	must []string
}{
	{
		path: []string{"AGENTS.md"},
		must: []string{"`claw` is the only harness", "`claude_code` is a frozen", "(docs/adr/" + clawOnlyRecord + ")"},
	},
	{
		path: []string{"docs", "philosophy.md"},
		must: []string{"is the **only harness**", "`claude_code` is a **frozen bridge**", "(adr/" + clawOnlyRecord + ")"},
	},
}

// clawOnlyParagraphs splits markdown into paragraphs, each with its line
// breaks joined by a space. A table row is a unit of its own: a table is one
// block, and a claim is a row's, not its neighbour's.
func clawOnlyParagraphs(md string) []string {
	var out []string
	add := func(lines []string) {
		if p := strings.TrimSpace(strings.Join(strings.Fields(strings.Join(lines, " ")), " ")); p != "" {
			out = append(out, p)
		}
	}
	for _, block := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n\n") {
		var prose []string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "|") {
				add([]string{line})
				continue
			}
			prose = append(prose, line)
		}
		add(prose)
	}
	return out
}

// clawOnlyLinkDestination is a link's target: a file name is not a sentence
// (`049-forge-as-interchangeable-substrate.md` claims nothing about backends).
var clawOnlyLinkDestination = regexp.MustCompile(`\]\([^)]*\)`)

// clawOnlyClaims returns the paragraphs of md that call claude_code
// interchangeable.
func clawOnlyClaims(md string) []string {
	var out []string
	for _, p := range clawOnlyParagraphs(md) {
		if strings.Contains(p, "claude_code") && clawOnlyInterchangeableClaim.MatchString(clawOnlyLinkDestination.ReplaceAllString(p, "]")) {
			out = append(out, p)
		}
	}
	return out
}

func TestTheDoctrineSaysClawIsTheOnlyHarness(t *testing.T) {
	// The matcher must still read the sentence it exists to refuse, wrapped as
	// AGENTS.md wrapped it, or every page below is unchecked.
	old := "**Backend parity:** `claw` ↔ `claude_code` are interchangeable; a capability\nwired for one is wired, or typed-refused, for the other.\n"
	if len(clawOnlyClaims(old)) != 1 {
		t.Fatalf("the matcher no longer reads the interchangeability claim it exists to refuse — every doctrine page below is unchecked")
	}

	record := forgeProseSource(t, "docs", "adr", clawOnlyRecord)
	if !strings.Contains(record, "\n- **Status**: Accepted") {
		t.Fatalf("docs/adr/%s is not Accepted — the doctrine pages state a decision the record no longer carries; change the pages with the record", clawOnlyRecord)
	}

	for _, page := range clawOnlyDoctrinePages {
		name := strings.Join(page.path, "/")
		src := forgeProseSource(t, page.path...)
		for _, claim := range clawOnlyClaims(src) {
			t.Errorf("%s: %q\n\tcalls claude_code interchangeable with claw: ADR-178 makes claw the only harness and claude_code a frozen bridge until v9 — state that, and keep the typed-refusal rule", name, claim)
		}
		joined := strings.Join(clawOnlyParagraphs(src), "\n")
		for _, want := range page.must {
			if !strings.Contains(joined, want) {
				t.Errorf("%s no longer says %q: the doctrine of ADR-178 (claw the only harness, claude_code frozen, the record linked) was dropped from it", name, want)
			}
		}
	}
}
