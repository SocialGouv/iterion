package repomap

import (
	"fmt"
	"path"
	"regexp"
	"strings"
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
// else in the bullet's paragraph is refused, so a record the line names is a
// record it checks; reference-style links and a later paragraph of the bullet
// are not read.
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
	// line: bare, `./`-prefixed or in angle brackets, with an anchor or a
	// title, `.md` in any case.
	adrRecordLinkRe = regexp.MustCompile(`\]\(<?(?:\./)?[0-9]{3,}-[^)\s/>]*\.(?i:md)[#)\s>]`)

	// adrStatusWordRe reads the status word at the start of a status value.
	adrStatusWordRe = regexp.MustCompile(`^[A-Za-z]+`)

	// adrStatusLikeRe is any other spelling of a status declaration:
	// `Status: x`, `- Status: x`, `**Status:** x`, an inline `Status: x`.
	adrStatusLikeRe = regexp.MustCompile(`(?i)\bstatus\**\s*:`)

	// adrStatusLeadRe is a status declaration that opens its line.
	adrStatusLeadRe = regexp.MustCompile(`(?i)^(?:[-*]\s+)?\**\s*status\**\s*:`)

	// adrRelationLikeRe is any other spelling of a relation line, shaped as
	// a field — a bullet or emphasis before the key, or a colon after it,
	// emphasis around the key included: `**Amends:** x`,
	// `- **Amended by** [x](y): z`, `- Supersedes: x`, `Amends: x`,
	// `*Amends*: x`, `_Superseded by_ x`. Prose that merely opens with the
	// verb is not a field.
	adrRelationLikeRe = regexp.MustCompile(`(?i)^(?:[-*]\s+[*_]*\s*` + adrRelationKeyRe + `|[*_]+\s*` + adrRelationKeyRe + `|[*_]*` + adrRelationKeyRe + `[*_]*\s*:)`)
)

// adrRelationKeyRe is a relation key as a word: `_` ends it too, so an
// emphasised key (`_Amends_`) is one.
const adrRelationKeyRe = `(?:supersedes|superseded\s+by|amends|amended\s+by)(?:\b|_)`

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
		h.refuseMisspelled(n, line, adrStatusLeadRe)
		if h.inRelation && adrRecordLinkRe.MatchString(line) {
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
		h.refuseMisspelled(n, line, adrStatusLikeRe)
	}
	h.inBullet = topBullet
	return topBullet
}

// refuseMisspelled refuses a header line that declares a status or a
// relation outside the grammar.
func (h *adrHeader) refuseMisspelled(n int, line string, status *regexp.Regexp) {
	switch {
	case status.MatchString(line):
		h.refuse(n, "a status written outside the grammar (%q) — the one form is `%s <Word>`, Word one of %s",
			clip(line), adrStatusPrefix, strings.Join(adrStatuses, ", "))
	case adrRelationLikeRe.MatchString(line):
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
	if !strings.HasPrefix(value, " ") {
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
		if !strings.HasPrefix(value, " ") {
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
		if adrRecordLinkRe.MatchString(rest) {
			h.refuse(n, "%s names a record after its targets (%q) — every target opens the line, joined by `, `, ` and ` or `, and `",
				string(rel), clip(rest))
			return true
		}
		h.relations[rel] = append(h.relations[rel], targets...)
		return true
	}
	return false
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
