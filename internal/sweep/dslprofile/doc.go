// Package dslprofile guards that the repository's own DSL is written in
// syntax profile 2: every tracked `.bot` file opens with `dsl: 2`, and every
// iter code fence of the tracked markdown that a reader copies as a program —
// an untagged fence, or any fence declaring a workflow — carries the header
// too. A fragment fence carries it when its text reads differently under the
// two profiles (a quoted literal holding a backslash, a prompt body holding
// a blank line), so the documentation never shows text whose meaning
// depends on a header the reader does not see.
//
// The file set is git's: every tracked `.bot` and `.md`, so a fixture or a
// page added tomorrow is judged without anyone listing it. A path that must
// stay headerless for now is named, with its reason, in
// testdata/headerless.txt; an entry the tree no longer needs fails the guard,
// so the list only shrinks.
//
// The guard reads the whole tracked tree and lives in a package of its own:
// a test selector that picks a package by what its tests reach selects this
// one on a change to any `.bot`, any markdown page or the DSL packages.
package dslprofile
