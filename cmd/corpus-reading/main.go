// Command corpus-reading checks, or rewrites, the committed corpus reading
// internal/mdcode's witness pins. Each pin is keyed by its file's content
// hash, so a doc edit or a rename needs nothing here. The check refuses a
// reading that moved on a file whose content is unchanged (a reader change),
// a golden whose unchanged pins fell under the floor, a pinned file git
// tracks and the tree holds that the walk no longer reads, and a golden that
// does not parse. `task corpus:reading -- --write` re-pins the whole corpus
// for a decayed golden or a shrunken walk, and refuses a moved reading
// unless -accept-moved says the reader change is deliberate; over a golden
// that does not parse (a merge conflict) it judges the readings against
// HEAD's golden. release-it runs it with -cut from its
// before:git:beforeRelease hook, after release-floors, so every release
// commit re-pins the corpus and refuses — aborting the cut — a reader change
// main carries without its re-pin, a shrunken walk, or a golden that does
// not parse.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/SocialGouv/iterion/internal/corpusreading"
)

func main() {
	var opts corpusreading.Options
	flag.StringVar(&opts.Root, "root", ".", "repository root")
	flag.BoolVar(&opts.Write, "write", false, "re-pin the whole corpus (a golden under the floor, or a walk that shrank; a doc edit does not need it); a moved reading also needs -accept-moved. Without -write or -cut, check only")
	flag.BoolVar(&opts.AcceptMoved, "accept-moved", false, "with -write alone, re-pin a reading that moved on a file whose content the golden pins unchanged (a deliberate reader change); without it -write refuses, naming those files")
	flag.BoolVar(&opts.Cut, "cut", false, "re-pin the whole corpus, refusing a reading that moved on a file whose content the golden pins unchanged, a pinned file the walk no longer reads, and a golden that does not parse (release-it's before:git:beforeRelease hook)")
	flag.Parse()
	opts.Stdout = os.Stdout
	if err := corpusreading.Run(opts); err != nil {
		fmt.Fprintf(os.Stderr, "corpus-reading: %v\n", err)
		os.Exit(1)
	}
}
