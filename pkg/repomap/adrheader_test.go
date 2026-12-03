package repomap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/gittest"
)

// writeDocsTree writes a git repository holding the given docs pages and
// returns its root.
func writeDocsTree(t *testing.T, pages map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range pages {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "init")
	gittest.Run(t, root, "add", ".")
	return root
}

const adrSection = "\n## Context\n\nBecause of the reason.\n"

// The self-bite: a tree carrying one record the grammar cannot read fails
// the docs map, and the refusal names that record's file. One case per rule,
// each isolated, so every refusal is seen to fire on its own.
func TestAnUnreadableADRHeaderFailsTheMap(t *testing.T) {
	good := "# ADR-001: A decision\n\n- **Status**: Accepted\n" + adrSection
	for _, tc := range []struct {
		name  string
		pages map[string]string
		file  string
		want  string
	}{
		{
			name:  "legacy status spelling",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\nStatus: accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a status written outside the grammar",
		},
		{
			name:  "bold-colon status spelling",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n**Status:** Accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a status written outside the grammar",
		},
		{
			name:  "status inline in the date sentence",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\nDate: 2026-10-06. Status: accepted.\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a status written outside the grammar",
		},
		{
			name:  "status spelled on a line continuing a bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Date**: 2026-12-01\nStatus: accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "no status line",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Date**: 2026-12-01\n" + adrSection},
			file:  "docs/adr/002-b.md:",
			want:  "no `- **Status**: <Word>` line above the first section",
		},
		{
			name:  "no status line and no section",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\nBecause.\n"},
			file:  "docs/adr/002-b.md:",
			want:  "no `- **Status**: <Word>` line above the first section",
		},
		{
			name:  "status word outside the closed set",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Implemented (2026-12-01)\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  `status "Implemented" is not one of`,
		},
		{
			name:  "status word in the wrong case",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  `status "accepted" is not one of`,
		},
		{
			name:  "two status lines",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Status**: Proposed\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a second status line",
		},
		{
			name:  "a second status with an underscore-emphasised key",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- _Status_: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "a second status with a double-underscore key",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n__Status__: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a status written outside the grammar",
		},
		{
			name:  "a second status in a blockquote right after the status bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n> **Status:** Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "a second status as an ordered item nested under the status bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  1. Status: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "the status word after two spaces",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**:  Accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "the status word must follow `- **Status**:` after one space",
		},
		{
			name:  "relation targets after two spaces",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**:  [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  `the targets of "Amends" must follow its colon after one space`,
		},
		{
			name:  "relation naming a bare number",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: ADR-001\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "Amends names no record",
		},
		{
			name:  "relation naming a path, not a file name",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-001](../adr/001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  `Amends target "../adr/001-a.md" is not a record's file name`,
		},
		{
			name:  "relation in another spelling",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n**Amends:** [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation as a plain bullet with a colon",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- Supersedes: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation as a bare key with a colon",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\nAmends: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key in italic with a colon",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n*Amends*: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key in bold italic with a colon",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n***Supersedes***: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key in italic with no colon",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n*Superseded by* [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key in underscore italic on a bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- _Amends_ [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key hyphenated",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Superseded-by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key with an underscore",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Superseded_by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation key in camel case",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **AmendedBy**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation on a plus bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n+ **Superseded by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation as an ordered item",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n1. **Supersedes**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation in a blockquote",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n> **Amends**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation on a plus bullet nested under the status bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  + **Supersedes**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation in a blockquote right after the status bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n> **Amends**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation as an ordered item nested under the status bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  1. **Supersedes**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "relation inline in the date sentence",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\nDate: 2026-10-06. Supersedes: [ADR-009](009-gone.md).\n\n- **Status**: Accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a no-break space after the one space before the status word",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: \u00a0Accepted\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "the status word must follow `- **Status**:` after one space",
		},
		{
			name:  "a second status under stacked markers on a status continuation",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  > - **Status**: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "a relation under stacked markers on a status continuation",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  - > **Supersedes**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key followed by a dash and a link",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n**Supersedes** — [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key followed by a parenthesised link",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n**Superseded by** ([ADR-009](009-gone.md))\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key followed by a bare record number",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n**Superseded by** ADR-009\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key followed by a dash on a status continuation",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted (2026-12-01)\n  *Amended by* — [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation key with words inside it",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Superseded in part by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation key with a parenthesis inside it",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amended (in part) by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation key with words inside it on a plain bullet",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- Date: 2026-12-01\n- **Status**: Accepted\n- Superseded in part by: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation key with words inside it on a status continuation",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted (2026-12-01)\n  amended in part by: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation after a blockquote marker with no space",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  >**Superseded by**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a second status after a double blockquote marker",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n  >> **Status**: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a status written outside the grammar",
		},
		{
			name:  "an emphasised key followed by an arrow",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted → implemented (2026-12-01)\n  **Superseded by** → [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key followed by a middle dot",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n**Amends** · [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "an emphasised key alone on its line",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n**Superseded by**\n[ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a relation declared in the status's note",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted — Superseded by: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a second status declared in the status's note",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted. Status: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "a status written outside the grammar",
		},
		{
			name:  "a relation on a second `# ` line",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n# Superseded by: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a relation written outside the grammar",
		},
		{
			name:  "a status between HTML tags whose attributes hold a backtick",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n\n<span title=\"`\"></span> Status: Superseded <span title=\"`\"></span>\n" + adrSection},
			file:  "docs/adr/002-b.md:5",
			want:  "a status written outside the grammar",
		},
		{
			name: "a record link after a target whose destination holds a backtick",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md#`x) — also [ADR-009](009-gone.md), see ` here\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Amends names a record after its targets",
		},
		{
			name: "a record link after a destination whose balanced parentheses hold a backtick",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md) — see [n](x_(y).md`z) and [ADR-009](009-gone.md), ` here\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Amends names a record after its targets",
		},
		{
			name:  "relation to a record that does not exist",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-009](009-gone.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "Amends 009-gone.md, which is not a record in docs/adr",
		},
		{
			name:  "relation the target does not name back",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "but docs/adr/001-a.md has no `- **Amended by**: [ADR-NNN](002-b.md)` line",
		},
		{
			name:  "an amended record whose amender does not name it back",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amended by**: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "Amended by 001-a.md, but docs/adr/001-a.md has no `- **Amends**: [ADR-NNN](002-b.md)` line",
		},
		{
			name:  "a superseding record whose predecessor does not name it back",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Supersedes**: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "Supersedes 001-a.md, but docs/adr/001-a.md has no `- **Superseded by**: [ADR-NNN](002-b.md)` line",
		},
		{
			name:  "a superseded record whose successor does not name it back",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Superseded\n- **Superseded by**: [ADR-001](001-a.md)\n" + adrSection},
			file:  "docs/adr/002-b.md:4",
			want:  "Superseded by 001-a.md, but docs/adr/001-a.md has no `- **Supersedes**: [ADR-NNN](002-b.md)` line",
		},
		{
			name: "the second target of a line, joined by a comma, does not name back",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md), [ADR-004](004-d.md)\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
				"docs/adr/004-d.md": "# ADR-004\n\n- **Status**: Accepted\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Amends 004-d.md, but docs/adr/004-d.md has no",
		},
		{
			name: "the last target of a line, after an Oxford comma, does not exist",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md), [ADR-004](004-d.md), and [ADR-009](009-gone.md)\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
				"docs/adr/004-d.md": "# ADR-004\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Amends 009-gone.md, which is not a record in docs/adr",
		},
		{
			name: "a record named after the targets, past a separator the grammar does not read",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md); [ADR-009](009-gone.md)\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Amends names a record after its targets",
		},
		{
			name: "a doc link after a separator is read as a target",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md), and [the guide](../guide.md) explains why\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "a link opening the value or following `, `, ` and ` or `, and ` is a target",
		},
		{
			name: "a record named on a line continuing a relation",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md),\n  [ADR-009](009-gone.md)\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:5",
			want: "a record link on a line continuing a relation",
		},
		{
			name:  "Superseded with no successor",
			pages: map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Superseded\n" + adrSection},
			file:  "docs/adr/002-b.md:3",
			want:  "status Superseded with no",
		},
		{
			name: "a successor while the status says Accepted",
			pages: map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Superseded by**: [ADR-003](003-c.md)\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Supersedes**: [ADR-002](002-b.md)\n" + adrSection,
			},
			file: "docs/adr/002-b.md:4",
			want: "Superseded by a record while the status says Accepted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := map[string]string{"docs/adr/001-a.md": good}
			for rel, body := range tc.pages {
				pages[rel] = body
			}
			_, err := docsPages{}.Extract(writeDocsTree(t, pages))
			if err == nil {
				t.Fatal("the map was generated over an unreadable ADR header")
			}
			if !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the refusal does not name %s with %q:\n%v", tc.file, tc.want, err)
			}
			if strings.Contains(err.Error(), "docs/adr/001-a.md:") {
				t.Fatalf("the readable record was refused too:\n%v", err)
			}
		})
	}
}

// A record link after a relation's targets is refused in every inline
// spelling, so no target the line names goes unchecked: each spelling is
// its own case, against a target that does not exist.
func TestARecordLinkAfterTheTargetsIsRefusedInEverySpelling(t *testing.T) {
	for _, link := range []string{
		"[ADR-009](009-gone.md)",
		"[ADR-009](009-gone.md#x)",
		"[ADR-009](./009-gone.md)",
		"[ADR-009](<009-gone.md>)",
		`[ADR-009](009-gone.md "title")`,
		"[ADR-009](009-gone.MD)",
		"[ADR-009](../adr/009-gone.md)",
		"[ADR-009](/docs/adr/009-gone.md)",
		"[ADR-009](009-gone.md?plain=1)",
		"[ADR-009]( 009-gone.md )",
		"[ADR-009](https://github.com/SocialGouv/iterion/blob/main/docs/adr/009-gone.md)",
		`<a href="009-gone.md">ADR-009</a>`,
		`<a href=../adr/009-gone.md>ADR-009</a>`,
		"\\`[ADR-009](009-gone.md)\\`",
		"<https://github.com/SocialGouv/iterion/blob/main/docs/adr/009-gone.md>",
		"https://github.com/SocialGouv/iterion/blob/main/docs/adr/009-gone.md",
		"www.github.com/SocialGouv/iterion/blob/main/docs/adr/009-gone.md",
		"[ADR-009](https://github.com/SocialGouv/./iterion/blob/main/docs/adr/009-gone.md)",
		"[ADR-009](https://github.com/acme/../SocialGouv/iterion/blob/main/docs/adr/009-gone.md)",
	} {
		t.Run(link, func(t *testing.T) {
			_, err := docsPages{}.Extract(writeDocsTree(t, map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md); " + link + "\n" + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			}))
			if err == nil || !strings.Contains(err.Error(), "docs/adr/002-b.md:4: Amends names a record after its targets") {
				t.Fatalf("a record link after the targets went unchecked: %v", err)
			}
		})
	}
}

// A record link on a line continuing a relation is refused in a path
// spelling too.
func TestARecordPathOnALineContinuingARelationIsRefused(t *testing.T) {
	_, err := docsPages{}.Extract(writeDocsTree(t, map[string]string{
		"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md),\n  [ADR-009](../adr/009-gone.md)\n" + adrSection,
		"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
	}))
	if err == nil || !strings.Contains(err.Error(), "docs/adr/002-b.md:5: a record link on a line continuing a relation") {
		t.Fatalf("a record path continuing a relation went unchecked: %v", err)
	}
}

// Header text that is not a field reads: each case is one line the grammar
// must leave alone, isolated, in a record that is otherwise well formed.
func TestHeaderProseThatIsNotAFieldReads(t *testing.T) {
	amends := "- **Status**: Accepted\n- **Amends**: [ADR-001](001-a.md)"
	for _, tc := range []struct{ name, header string }{
		{"italic prose opening with a relation verb", "*Amends nothing; extends the earlier design.*\n\n- **Status**: Accepted\n"},
		{"underscore-emphasised verb in prose", "_Supersedes_ is a word this record avoids.\n\n- **Status**: Accepted\n"},
		{"bold prose opening with a relation verb", "**Superseded by events, this record keeps its history.**\n\n- **Status**: Accepted\n"},
		{"a quoted note opening with a relation verb", "- **Status**: Accepted\n\n> Amended by [ADR-001](001-a.md) (the unit of\n> work) and kept for its machinery.\n"},
		{"a numbered note opening with a relation verb", "- **Status**: Accepted\n\n1. Supersedes the manual flow in `x.go`.\n"},
		{"a record link quoted in a code span of a relation note", amends + " — the `[x](004-d.md)` link form\n"},
		{"a numbered page outside docs/adr linked in a relation note", amends + " — see [the plan](../plans/001-plan.md)\n"},
		{"an identifier ending in status", "- **Status**: Accepted\n- **Code**: the `job_status: done` field\n"},
		{"a relation key quoted in a code span of a header bullet", "- **Status**: Accepted\n- **Code**: the `supersedes:` key of `adr.yaml`\n"},
		{"a relation key quoted in a code span of header prose", "- **Status**: Accepted\n\nThe `amended_by:` field of the record index is generated.\n"},
		{"a status quoted in a code span of a header bullet", "- **Status**: Accepted\n- **Code**: the `Status: x` field of `adr.yaml`\n"},
		{"a record link inside a code span that holds a backslash", amends + " — the `\\` char, then `[x](004-d.md)` quoted\n"},
		{"another repository's record linked in a relation note", amends + " — after [MADR 0042](https://github.com/acme/handbook/blob/main/docs/adr/0042-use-madr.md)\n"},
		{"another repository's record as a bare URL in a relation note", amends + " — after https://github.com/acme/handbook/blob/main/docs/adr/0042-use-madr.md\n"},
		{"an amendment date field", "- **Status**: Accepted\n- **Amended**: 2026-11-14, by the intake lot of #3271\n"},
		{"an emphasised status note naming an issue, not a record", "- **Status**: Accepted\n  **Superseded in part on 2026-12-01 by [#3757](https://github.com/SocialGouv/iterion/issues/3757):** the queue is gone.\n"},
		{"an emphasised relation verb in prose on a status note", "- **Status**: Accepted → implemented (2026-07-01); **amended by ADR-169** (2026-11-18).\n"},
		{"an emphasised amendment key followed by a word", "- **Status**: Accepted\n  **Amended** 2026-11-14 by the intake lot\n"},
		{"prose opening with an emphasised relation verb on a line of its own", "- **Status**: Accepted\n\n**Amends** the flow of the earlier design.\n"},
		{"a link quoted in a code span after a destination holding parentheses", amends + " — see [the note](../a_(b).md) and the `[x](004-d.md)` form\n"},
		{"a record link quoted in a code span after an HTML tag", amends + " — <b>the</b> `[x](004-d.md)` form\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := "# ADR-001: A decision\n\n- **Status**: Accepted\n" + adrSection
			if strings.Contains(tc.header, amends) {
				first = "# ADR-001: A decision\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection
			}
			_, err := docsPages{}.Extract(writeDocsTree(t, map[string]string{
				"docs/adr/001-a.md": first,
				"docs/adr/002-b.md": "# ADR-002\n\n" + tc.header + adrSection,
			}))
			if err != nil {
				t.Fatalf("header prose was refused as a field: %v", err)
			}
		})
	}
}

// The page's `# ` title is not a field: a relation's verb and a colon in it
// read.
func TestARelationVerbInTheTitleReads(t *testing.T) {
	_, err := docsPages{}.Extract(writeDocsTree(t, map[string]string{
		"docs/adr/002-b.md": "# ADR-002: What supersedes: the queue\n\n- **Status**: Accepted\n" + adrSection,
	}))
	if err != nil {
		t.Fatalf("the title was refused as a field: %v", err)
	}
}

// The whole grammar, read: notes after the word, continuation lines (one
// quoting a `status:` field, one opening with a relation's verb), header
// prose wrapped onto a relation's verb, several targets on one line, both
// reciprocal pairs, a Superseded record — and the header metadata never
// becomes the page's opening sentence.
func TestTheADRGrammarReadsAWellFormedCorpus(t *testing.T) {
	root := writeDocsTree(t, map[string]string{
		"docs/adr/README.md": "# Architecture decision records\n\nThe index.\n",
		"docs/adr/001-a.md": "# ADR-001: First\n\n- **Status**: Superseded (2026-12-01) — see\n  the record that replaced it\n" +
			"- **Superseded by**: [ADR-003](003-c.md)\n- **Code**: [x.go](../../x.go)\n  (`Symbol`), where the API's status: field stays,\n" +
			"  amended by hand.\n" + adrSection,
		"docs/adr/002-b.md": "# ADR-002: Second\n\nDate: 2026-11-30.\n- **Status**: Accepted (2026-07-03).\n  Amends the improve-loop lineage of ADR-055.\n" +
			"- **Amended by**: [ADR-003](003-c.md) (in part)\n- **Amended by**: [ADR-004](004-d.md)\n" + adrSection,
		"docs/adr/003-c.md": "# ADR-003: Third\n\n- **Status**: Proposed. Lands with its PR.\n" +
			"- **Supersedes**: [ADR-001](001-a.md)\n- **Amends**: [ADR-002](002-b.md) — its clause 2\n" + adrSection,
		"docs/adr/004-d.md": "# ADR-004: Fourth\n\n- **Status**: Accepted\n- **Amends**: [ADR-002](002-b.md), and [ADR-005](005-e.md)\n\n" +
			"This record keeps ADR-002 in force and\namends its deferral only.\n" + adrSection,
		"docs/adr/005-e.md": "# ADR-005: Fifth\n\n- **Status**: Accepted\n- **Amended by**: [ADR-004](004-d.md)\n" + adrSection,
	})
	out, err := docsPages{}.Extract(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| ADR-001: First | Because of the reason. | Superseded (2026-12-01) — see |",
		"| ADR-002: Second | Date: 2026-11-30. | Accepted (2026-07-03). |",
		"| ADR-003: Third | Because of the reason. | Proposed. |",
		"| ADR-004: Fourth | This record keeps ADR-002 in force and | Accepted |",
		"| Architecture decision records | The index. | — |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing row cells %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "the record that replaced it") || strings.Contains(out, "(`Symbol`)") || strings.Contains(out, "improve-loop") {
		t.Fatalf("a header bullet's continuation became a page's opening sentence:\n%s", out)
	}
}

// Acceptance over the real tree: every record under docs/adr reads under the
// grammar, with its status, and the corpus-wide checks pass.
func TestEveryRecordInTheTreeReadsUnderTheGrammar(t *testing.T) {
	dir := filepath.Join("..", "..", "docs", "adr")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var headers []*adrHeader
	for _, e := range entries {
		rel := "docs/adr/" + e.Name()
		if e.IsDir() || !isADRFile(rel) {
			continue
		}
		row, err := readDocRow(filepath.Join(dir, e.Name()), rel)
		if err != nil {
			t.Fatal(err)
		}
		if row.ADR == nil || row.ADR.status == "" {
			t.Errorf("%s: no status read", rel)
		}
		headers = append(headers, row.ADR)
	}
	if len(headers) < 175 {
		t.Fatalf("read %d records, the tree holds at least 175", len(headers))
	}
	if problems := checkADRCorpus(headers); len(problems) > 0 {
		t.Fatalf("%d problem(s):\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	t.Logf("%d/%d records readable", len(headers), len(headers))
}
