package repomap

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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
// else in the bullet's paragraph — by name, `./`, or a path through an
// `adr/` directory, a URL of this repository through one, markdown, HTML or
// a bare URL — is refused, so a record the line names is a record it checks;
// a link quoted in a code span is text, and reference-style links and a
// later paragraph of the bullet are not read.
// A status or a relation in any other spelling — another key spelling, a key
// with words inside it (`Superseded in part by`), another marker or several,
// emphasis, inside a sentence or the status's note — is refused; text
// quoted in a code span and the page's `# ` title, its first `# ` line, are
// not fields. A `-` or `*` bullet opening with a relation's verb is read as
// a relation; other prose that merely opens with the verb is not a field.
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
	// line: a markdown destination — bare, `./`-prefixed, a path through an
	// `adr/` directory or a URL of this repository through one, in angle
	// brackets or spaced, with a query, an anchor or a title, `.md` in any
	// case — an HTML `href`, or a URL of this repository as an autolink or
	// bare, which GitHub renders as a link.
	adrRecordLinkRe = regexp.MustCompile(`\]\(\s*<?` + adrRecordPathRe + `[?#)\s>]|(?i:href)\s*=\s*["']?` + adrRecordPathRe + `(?:["'?#>\s]|$)|` +
		adrRepoURLRe + `[^)\s>"']*/adr/` + adrRecordNameRe + `(?:[^A-Za-z0-9_/-]|$)`)

	// adrStatusWordRe reads the status word at the start of a status value.
	adrStatusWordRe = regexp.MustCompile(`^[A-Za-z]+`)

	// adrStatusLikeRe is any other spelling of a status declaration:
	// `Status: x`, `- Status: x`, `**Status:** x`, `_Status_: x`, an inline
	// `Status: x`. An identifier ending in `status` (`job_status:`) is not
	// one.
	adrStatusLikeRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[*_]*status[*_]*\s*:`)

	// adrStatusLeadRe is a status declaration that opens its line, after
	// list or blockquote markers or none.
	adrStatusLeadRe = regexp.MustCompile(`(?i)^(?:` + adrMarkerRe + `)*[*_]*\s*status[*_]*\s*:`)

	// adrRelationLikeRe is any other spelling of a relation line that opens
	// its line, alone or after list or blockquote markers, stacked or not
	// (`> - x`, `1. x`, `>x`): the key on a `-` or `*` bullet, where header
	// fields live (`- Supersedes: x`, `- _Amends_ [x](y)`), or a key shaped
	// as a field — an emphasised key followed by anything but a letter, by
	// a record number or by nothing (`**Amends:** x`, `*Amends*: x`,
	// `_Superseded by_ [x](y)`, `**Supersedes** — [x](y)`,
	// `**Amended by** ADR-9`, `**Superseded by** → [x](y)`,
	// `**Superseded by**` alone), a bare key followed by a colon
	// (`Amends: x`), or a `Superseded … by` or `Amended … by` key with words
	// inside it, followed by a colon, bare or emphasised
	// (`Superseded in part by: x`, `**Superseded in part by**: x`). An
	// `Amended` key without `by` is free metadata, and prose that merely
	// opens with the verb, emphasised, in a quote or a numbered item, is not
	// a field.
	adrRelationLikeRe = regexp.MustCompile(`(?i)^(?:` + adrMarkerRe + `)*(?:[-*]\s+[*_]*\s*` + adrRelationKeyRe +
		`|[*_]+\s*` + adrRelationKeyRe + `[*_]*\s*(?:[^\s\p{L}*_]|adr-?[0-9]|$)` +
		`|` + adrRelationKeyRe + `[*_]*\s*:` +
		`|(?:[*_]+[^*_:\[]*\b)?(?:superseded|amended)\b[^*_:\[]*\bby[*_]*\s*:)`)

	// adrRelationInlineRe is a relation declared inside a line, the key
	// followed by a colon: `Date: 2026-10-06. Supersedes: [x](y).`.
	adrRelationInlineRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[*_]*` + adrRelationKeyRe + `[*_]*\s*:`)
)

const (
	// adrMarkerRe is a list item marker opening a line, or a blockquote
	// marker, which needs no space after it (`>x`, `>> x`).
	adrMarkerRe = `(?:(?:[-*+]|[0-9]+[.)])\s+|>\s*)`

	// adrRelationKeyRe is a relation key as a word, in any spelling of the
	// two-word keys (`Superseded by`, `Superseded-by`, `superseded_by`,
	// `SupersededBy`): `_` ends it too, so an emphasised key (`_Amends_`)
	// is one.
	adrRelationKeyRe = `(?:supersedes|superseded[\s_-]*by|amends|amended[\s_-]*by)(?:\b|_)`

	// adrRecordPathRe is a link destination naming a record's file: its
	// name, `./` and the name, or a path or a URL of this repository whose
	// last directory is `adr/`. Another repository's `docs/adr/` is not this
	// tree's.
	adrRecordPathRe = `(?:\./|(?:` + adrRepoURLRe + `[^)\s>"']*/|[^:)\s>"']*/)?adr/)?` + adrRecordNameRe

	// adrRecordNameRe is a record's file name, `.md` in any case.
	adrRecordNameRe = `[0-9]{3,}-[^)\s/>?#"']*\.(?i:md)`

	// adrRepoURLRe opens a URL into this repository, on any host that serves
	// it by owner and name (github.com, raw.githubusercontent.com), with a
	// scheme or as a `www.` autolink, dot segments read as the browser
	// resolves them (`/./`, `/x/../`).
	adrRepoURLRe = `(?i:(?:https?://[^/\s)>"']+|www\.[^/\s)>"']+)/` + adrDotSegmentsRe + `socialgouv/` + adrDotSegmentsRe + `iterion/)`

	// adrDotSegmentsRe is a run of path segments that resolve to nothing:
	// `./`, `../` and a segment followed by `../`.
	adrDotSegmentsRe = `(?:\.\.?/|[^/\s)>"']+/\.\./)*`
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
	titleSeen  bool // the page's `# ` title has been read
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
		// The page's `# ` title — its first `# ` line — is not a field: only
		// a field opening it is read there. A later `# ` line is header prose.
		title := !h.titleSeen && strings.HasPrefix(raw, "# ")
		h.titleSeen = h.titleSeen || title
		h.refuseMisspelled(n, line, !title)
	}
	h.inBullet = topBullet
	return topBullet
}

// refuseMisspelled refuses a header line that declares a status or a
// relation outside the grammar: anywhere in the line when inline is set,
// only as the line's opening field otherwise — a line continuing a bullet
// is that bullet's prose, where "status:" may be quoted. Text a code span
// quotes is not a declaration.
func (h *adrHeader) refuseMisspelled(n int, line string, inline bool) {
	text := maskCodeSpans(line)
	status, relation := adrStatusLeadRe.MatchString(text), adrRelationLikeRe.MatchString(text)
	if inline {
		status = adrStatusLikeRe.MatchString(text)
		relation = relation || adrRelationInlineRe.MatchString(text)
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
	// The status's note is prose, where a relation declared with a colon or
	// a second status is a field written outside the grammar.
	h.refuseMisspelled(n, value[1+len(word):], true)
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
// space: none, two, a tab or any other space (a no-break space) before the
// word is outside the grammar.
func afterOneSpace(value string) bool {
	if !strings.HasPrefix(value, " ") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(value[1:])
	return !unicode.IsSpace(r)
}

// maskCodeSpans blanks a line's inline code spans, byte for byte: a link a
// span quotes is text, not a link the header makes. Spans are read as
// CommonMark reads them: a backtick run opens a span closed by the next run
// of the same width, a run with no closer is literal, and a backtick escaped
// by a backslash opens nothing — so an escaped pair around a link hides no
// link. Inside a span a backslash is literal. Read left to right, an HTML
// tag, an autolink or a link destination that opens before a backtick binds
// tighter than the span: a backtick inside one opens nothing.
func maskCodeSpans(line string) string {
	b := []byte(line)
	for i := 0; i < len(line); {
		switch line[i] {
		case '\\':
			i += 2
		case '<':
			i += max(1, angleSpan(line, i))
		case ']':
			i += 1 + linkDestinationSpan(line, i+1)
		case '`':
			width := backtickRun(line, i)
			end := -1
			for j := i + width; j < len(line); {
				if line[j] != '`' {
					j++
					continue
				}
				w := backtickRun(line, j)
				if w == width {
					end = j + w
					break
				}
				j += w
			}
			if end < 0 {
				i += width
				continue
			}
			for k := i; k < end; k++ {
				b[k] = ' '
			}
			i = end
		default:
			i++
		}
	}
	return string(b)
}

// angleSpan is the width of the HTML tag or autolink opening at i — `<`
// followed by a letter, `/`, `!` or `?`, up to the `>` outside quotes that
// closes it — or 0 when none opens there.
func angleSpan(line string, i int) int {
	if i+1 >= len(line) {
		return 0
	}
	if c := line[i+1]; !(c == '/' || c == '!' || c == '?' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
		return 0
	}
	var quote byte
	for j := i + 1; j < len(line); j++ {
		switch c := line[j]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			return j + 1 - i
		}
	}
	return 0
}

// linkDestinationSpan is the width of the parenthesised link destination
// opening at i, right after a `]` — up to the `)` that balances its `(`,
// backslash escapes read — or 0 when none opens there.
func linkDestinationSpan(line string, i int) int {
	if i >= len(line) || line[i] != '(' {
		return 0
	}
	depth := 0
	for j := i; j < len(line); j++ {
		switch line[j] {
		case '\\':
			j++
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return j + 1 - i
			}
		}
	}
	return 0
}

// backtickRun is the width of the backtick run starting at i.
func backtickRun(line string, i int) int {
	j := i
	for j < len(line) && line[j] == '`' {
		j++
	}
	return j - i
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
