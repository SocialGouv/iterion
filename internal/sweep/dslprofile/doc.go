// Package dslprofile guards that the repository's own DSL is written in
// syntax profile 2: every tracked `.bot` file opens with `dsl: 2`, and every
// DSL code fence of the tracked markdown (tagged `iter`, `bot` or `iterion`)
// that a reader copies as a program — an untagged `iter` fence, or any fence
// declaring a workflow — carries the header too. A fragment fence carries it
// when its text reads differently under the two profiles (a quoted literal
// holding a backslash, a prompt body holding a blank line), read as the docs
// harness assembles it, so the documentation never shows text whose meaning
// depends on a header the reader does not see.
//
// The file set is git's: every tracked `.bot` and `.md`, so a fixture or a
// page added tomorrow is judged without anyone listing it. A path that must
// stay headerless for now is named in testdata/headerless.txt with the number
// of findings it exempts and its reason: a path holding more findings than
// its entry fails the guard, and so does an entry exempting more than its
// path holds, so the list only shrinks.
//
// The guard reads the whole tracked tree and lives in a package of its own:
// a test selector that picks a package by what its tests reach selects this
// one on a change to any `.bot`, any markdown page or the DSL packages.
package dslprofile
