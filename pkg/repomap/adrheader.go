package repomap

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/SocialGouv/iterion/internal/mdcode"
)

// The ADR header grammar (docs/adr/README.md, "Header grammar").
//
// A record's header is everything above its first `## ` section. It carries
// exactly one status line, `- **Status**: <Word>`, where Word is one of
// adrStatuses, written as listed and followed by nothing or by a non-letter
// (a note: a date, a dash, a parenthesis). It may carry relation lines,
// `- **<Relation>**: [ADR-NNN](NNN-slug.md)`, whose targets open the line as
// links to a record's FILE: eight ADR numbers are used twice, so a number
// alone names no record, and every relation is keyed on the file name.
// Several targets are joined by `, `, ` and ` or `, and `, and a link after
// one of them is read as a target. An inline link to a record's file anywhere
// else in the bullet's paragraph — by name, `./`, or a path or URL through an
// `adr/` directory, markdown or HTML — is refused, so a record the line names
// is a record it checks; a link quoted in a code span is text, and
// reference-style links and a later paragraph of the bullet are not read.
// A status or a relation in any other spelling — another key spelling,
// another marker, emphasis, inside a sentence — is refused. A `-` or `*`
// bullet opening with a relation's verb is read as a relation; other prose
// that merely opens with the verb is not a field.
//
// Relations come in reciprocal pairs (Supersedes ↔ Superseded by, Amends ↔
// Amended by): each side names the other, so a reader standing on either
// record finds the link. A record is Superseded exactly when it carries a
// Superseded by line; a record that stays in force in part is Amended by.
//
// A header the grammar cannot read is refused with the file and line, and the
// map is not generated: a status column that silently shows a dash for a
// record whose status line is misspelled is the defect this grammar exists to
// close.

// adrStatuses is the closed set of status words, in the order the refusal
// lists them.
var adrStatuses = []string{"Proposed", "Accepted", "Deprecated", "Superseded"}

// adrRelation is the key of a relation line.
type adrRelation string

const (
	adrSupersedes   adrRelation = "Supersedes"
	adrSupersededBy adrRelation = "Superseded by"
	adrAmends       adrRelation = "Amends"
	adrAmendedBy    adrRelation = "Amended by"
)

// adrRelations lists the relation keys in the order checks report them.
var adrRelations = []adrRelation{adrSupersedes, adrSupersededBy, adrAmends, adrAmendedBy}

// inverse is the key the target of a relation carries back.
func (r adrRelation) inverse() adrRelation {
	switch r {
	case adrSupersedes:
		return adrSupersededBy
	case adrSupersededBy:
		return adrSupersedes
	case adrAmends:
		return adrAmendedBy
	case adrAmendedBy:
		return adrAmends
	}
	panic(fmt.Sprintf("repomap: unknown ADR relation %q", string(r)))
}

func (r adrRelation) prefix() string { return "- **" + string(r) + "**:" }

const adrStatusPrefix = "- **Status**:"

var (
	// adrFileRe names a decision record: a numbered file directly under
	// docs/adr/. The directory's README is a page, not a record.
	adrFileRe = regexp.MustCompile(`^docs/adr/[0-9]{3,}-[^/]+\.md$`)

	// adrTargetFileRe is a relation target: a record's file name, in the
	// same directory.
	adrTargetFileRe = regexp.MustCompile(`^[0-9]{3,}-[^/]+\.md$`)

	// adrLinkRe is one link at the start of a relation value.
	adrLinkRe = regexp.MustCompile(`^\[[^\]]*\]\(([^)\s#]*)(#[^)\s]*)?\)`)

	// adrLinkSepRe joins the links of a relation value that names several.
	adrLinkSepRe = regexp.MustCompile(`^(, and |, | and )`)

	// adrRecordLinkRe is an inline link to a record's file, anywhere in a
	// line: a markdown destination — bare, `./`-prefixed, a path or URL
	// through an `adr/` directory, in angle brackets or spaced, with a query,
	// an anchor or a title, `.md` in any case — or an HTML `href`.
	adrRecordLinkRe = regexp.MustCompile(`\]\(\s*<?` + adrRecordPathRe + `[?#)\s>]|(?i:href)\s*=\s*["']?` + adrRecordPathRe + `(?:["'?#>\s]|$)`)

	// adrStatusWordRe reads the status word at the start of a status value.
	adrStatusWordRe = regexp.MustCompile(`^[A-Za-z]+`)

	// adrStatusLikeRe is any other spelling of a status declaration:
	// `Status: x`, `- Status: x`, `**Status:** x`, `_Status_: x`, an inline
	// `Status: x`. An identifier ending in `status` (`job_status:`) is not
	// one.
	adrStatusLikeRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[*_]*status[*_]*\s*:`)

	// adrStatusLeadRe is a status declaration that opens its line, after a
	// list or blockquote marker or none.
	adrStatusLeadRe = regexp.MustCompile(`(?i)^(?:` + adrMarkerRe + `)?[*_]*\s*status[*_]*\s*:`)

	// adrRelationLikeRe is any other spelling of a relation line that opens
	// its line: the key on a `-` or `*` bullet, where header fields live
	// (`- Supersedes: x`, `- _Amends_ [x](y)`), or a key shaped as a field
	// — an emphasised key followed by a colon or a link (`**Amends:** x`,
	// `*Amends*: x`, `_Superseded by_ [x](y)`), a bare key followed by a
	// colon (`Amends: x`) — alone or after a `+`, ordered-list or blockquote
	// marker (`+ **Amends**: x`, `1. **Supersedes**: x`, `> Amends: x`).
	// Prose that merely opens with the verb, emphasised, in a quote or a
	// numbered item, is not a field.
	adrRelationLikeRe = regexp.MustCompile(`(?i)^(?:[-*]\s+[*_]*\s*` + adrRelationKeyRe + `|(?:(?:\+|[0-9]+[.)]|>)\s+)?(?:[*_]+\s*` + adrRelationKeyRe + `[*_]*\s*(?::|\[)|` + adrRelationKeyRe + `[*_]*\s*:))`)

	// adrRelationInlineRe is a relation declared inside a line, the key
	// followed by a colon: `Date: 2026-10-06. Supersedes: [x](y).`.
	adrRelationInlineRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[*_]*` + adrRelationKeyRe + `[*_]*\s*:`)
)

const (
	// adrMarkerRe is a list item or blockquote marker opening a line.
	adrMarkerRe = `(?:[-*+]|[0-9]+[.)]|>)\s+`

	// adrRelationKeyRe is a relation key as a word, in any spelling of the
	// two-word keys (`Superseded by`, `Superseded-by`, `superseded_by`,
	// `SupersededBy`): `_` ends it too, so an emphasised key (`_Amends_`)
	// is one.
	adrRelationKeyRe = `(?:supersedes|superseded[\s_-]*by|amends|amended[\s_-]*by)(?:\b|_)`

	// adrRecordPathRe is a link destination naming a record's file: its
	// name, `./` and the name, or a path or URL whose last directory is
	// `adr/`.
	adrRecordPathRe = `(?:\./|(?:[^)\s>"']*/)?adr/)?[0-9]{3,}-[^)\s/>?#"']*\.(?i:md)`
)

// isADRFile reports whether a docs path is a decision record.
func isADRFile(rel string) bool { return adrFileRe.MatchString(rel) }

// adrTarget is one record a relation line names, by file name.
type adrTarget struct {
	file string
	line int
}

// adrHeader is what the grammar read from one record's header.
type adrHeader struct {
	file       string // the record's file name, its key
	rel        string // the record's path, for messages
	status     string
	statusLine int
	relations  map[adrRelation][]adrTarget
	problems   []string

	done       bool // the first `## ` section has been reached
	inBullet   bool // the previous line belongs to a top-level header bullet
	inRelation bool // that bullet is a relation line
}

func newADRHeader(rel string) *adrHeader {
	return &adrHeader{file: path.Base(rel), rel: rel, relations: map[adrRelation][]adrTarget{}}
}

func (h *adrHeader) refuse(line int, format string, args ...any) {
	h.problems = append(h.problems, fmt.Sprintf("%s:%d: ", h.rel, line)+fmt.Sprintf(format, args...))
}

// consume reads one line of the record (outside front matter and fences)
// and reports whether it is header metadata — a top-level header bullet or
// a line continuing one — which is never the page's opening sentence.
func (h *adrHeader) consume(n int, raw string) bool {
	if h.done {
		return false
	}
	line := strings.TrimSpace(raw)
	if strings.HasPrefix(line, "## ") {
		h.finish(n)
		return false
	}
	if line == "" {
		h.inBullet, h.inRelation = false, false
		return false
	}
	topBullet := strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "* ")
	if !topBullet && h.inBullet {
		// A line continuing a bullet is that bullet's prose, where "status:"
		// may be quoted; only a line that OPENS as a field is a misspelled
		// one.
		h.refuseMisspelled(n, line, false)
		if h.inRelation && adrRecordLinkRe.MatchString(maskCodeSpans(line)) {
			h.refuse(n, "a record link on a line continuing a relation — every target opens the relation line, joined by `, `, ` and ` or `, and `")
		}
		return true
	}
	h.inRelation = false
	switch {
	case strings.HasPrefix(raw, adrStatusPrefix):
		h.readStatus(n, strings.TrimPrefix(raw, adrStatusPrefix))
	case h.readRelation(n, raw):
		h.inRelation = true
	default:
		h.refuseMisspelled(n, line, true)
	}
	h.inBullet = topBullet
	return topBullet
}

// refuseMisspelled refuses a header line that declares a status or a
// relation outside the grammar: anywhere in the line when inline is set,
// only as the line's opening field otherwise — a line continuing a bullet
// is that bullet's prose, where "status:" may be quoted.
func (h *adrHeader) refuseMisspelled(n int, line string, inline bool) {
	status, relation := adrStatusLeadRe.MatchString(line), adrRelationLikeRe.MatchString(line)
	if inline {
		status = adrStatusLikeRe.MatchString(line)
		relation = relation || adrRelationInlineRe.MatchString(line)
	}
	switch {
	case status:
		h.refuse(n, "a status written outside the grammar (%q) — the one form is `%s <Word>`, Word one of %s",
			clip(line), adrStatusPrefix, strings.Join(adrStatuses, ", "))
	case relation:
		h.refuse(n, "a relation written outside the grammar (%q) — the one form is `- **<Relation>**: [ADR-NNN](NNN-slug.md)`, Relation one of %s",
			clip(line), relationList())
	}
}

// finish closes the header: at the first section, or at the end of a record
// that has none.
func (h *adrHeader) finish(n int) {
	if h.done {
		return
	}
	h.done = true
	if h.statusLine == 0 {
		h.refuse(n, "no `%s <Word>` line above the first section — every record states its status, one of %s",
			adrStatusPrefix, strings.Join(adrStatuses, ", "))
	}
}

func (h *adrHeader) readStatus(n int, value string) {
	if h.statusLine != 0 {
		h.refuse(n, "a second status line (the first is line %d) — a record has one status", h.statusLine)
		return
	}
	h.statusLine = n
	if !afterOneSpace(value) {
		h.refuse(n, "the status word must follow `%s` after one space", adrStatusPrefix)
		return
	}
	word := adrStatusWordRe.FindString(value[1:])
	if !isADRStatus(word) {
		h.refuse(n, "status %q is not one of %s (written exactly so)", firstWord(value[1:]), strings.Join(adrStatuses, ", "))
		return
	}
	h.status = word
}

// readRelation parses a canonical relation line and reports whether the
// line was one.
func (h *adrHeader) readRelation(n int, raw string) bool {
	for _, rel := range adrRelations {
		if !strings.HasPrefix(raw, rel.prefix()) {
			continue
		}
		value := strings.TrimPrefix(raw, rel.prefix())
		if !afterOneSpace(value) {
			h.refuse(n, "the targets of %q must follow its colon after one space", string(rel))
			return true
		}
		rest := value[1:]
		var targets []adrTarget
		for {
			m := adrLinkRe.FindStringSubmatch(rest)
			if m == nil {
				break
			}
			if !adrTargetFileRe.MatchString(m[1]) {
				h.refuse(n, "%s target %q is not a record's file name in docs/adr — a link opening the value or following `, `, ` and ` or `, and ` is a target, and numbers are used twice, so a relation names the FILE (`NNN-slug.md`)",
					string(rel), m[1])
				return true
			}
			targets = append(targets, adrTarget{file: m[1], line: n})
			rest = rest[len(m[0]):]
			sep := adrLinkSepRe.FindString(rest)
			if sep == "" || !adrLinkRe.MatchString(rest[len(sep):]) {
				break
			}
			rest = rest[len(sep):]
		}
		if len(targets) == 0 {
			h.refuse(n, "%s names no record — its value opens with `[ADR-NNN](NNN-slug.md)` (numbers are used twice, the file name is the key)",
				string(rel))
			return true
		}
		if adrRecordLinkRe.MatchString(maskCodeSpans(raw)[len(raw)-len(rest):]) {
			h.refuse(n, "%s names a record after its targets (%q) — every target opens the line, joined by `, `, ` and ` or `, and `",
				string(rel), clip(rest))
			return true
		}
		h.relations[rel] = append(h.relations[rel], targets...)
		return true
	}
	return false
}

// afterOneSpace reports whether a field's value opens with exactly one
// space: none, two or a tab before the word is outside the grammar.
func afterOneSpace(value string) bool {
	return strings.HasPrefix(value, " ") && strings.TrimLeft(value[1:], " \t") == value[1:]
}

// maskCodeSpans blanks a line's inline code spans, byte for byte: a link a
// span quotes is text, as docsmap's reanchor reads it, not a link the
// header makes.
func maskCodeSpans(line string) string {
	b := []byte(line)
	for _, sp := range mdcode.Spans(line) {
		for i := sp[0]; i < sp[1]; i++ {
			b[i] = ' '
		}
	}
	return string(b)
}

func isADRStatus(word string) bool {
	for _, s := range adrStatuses {
		if word == s {
			return true
		}
	}
	return false
}

func relationList() string {
	names := make([]string, len(adrRelations))
	for i, r := range adrRelations {
		names[i] = string(r)
	}
	return strings.Join(names, ", ")
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

func clip(s string) string {
	const max = 80
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// checkADRCorpus runs the checks that span records — a relation's target
// exists, it names the record back, and Superseded agrees with Superseded
// by — after every record's own problems. Headers come in path order, so the
// report is stable.
func checkADRCorpus(headers []*adrHeader) []string {
	byFile := make(map[string]*adrHeader, len(headers))
	for _, h := range headers {
		byFile[h.file] = h
	}
	var problems []string
	for _, h := range headers {
		problems = append(problems, h.problems...)
	}
	for _, h := range headers {
		refuse := func(line int, format string, args ...any) {
			problems = append(problems, fmt.Sprintf("%s:%d: ", h.rel, line)+fmt.Sprintf(format, args...))
		}
		for _, rel := range adrRelations {
			for _, t := range h.relations[rel] {
				target, ok := byFile[t.file]
				if !ok {
					refuse(t.line, "%s %s, which is not a record in docs/adr", string(rel), t.file)
					continue
				}
				if !names(target.relations[rel.inverse()], h.file) {
					refuse(t.line, "%s %s, but %s has no `%s [ADR-NNN](%s)` line — relations are reciprocal",
						string(rel), t.file, target.rel, rel.inverse().prefix(), h.file)
				}
			}
		}
		superseded := len(h.relations[adrSupersededBy]) > 0
		switch {
		case h.status == "Superseded" && !superseded:
			refuse(h.statusLine, "status Superseded with no `%s` line naming the record that replaces it", adrSupersededBy.prefix())
		case superseded && h.status != "" && h.status != "Superseded":
			refuse(h.relations[adrSupersededBy][0].line, "Superseded by a record while the status says %s — a record replaced whole is Superseded, one that stays in force in part is Amended by",
				h.status)
		}
	}
	return problems
}

func names(targets []adrTarget, file string) bool {
	for _, t := range targets {
		if t.file == file {
			return true
		}
	}
	return false
}
