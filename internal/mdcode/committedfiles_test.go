package mdcode_test

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/SocialGouv/iterion/internal/corpusreading"
)

// The four first-party readers of this package — the catalogue generator
// (pkg/botregistry), the docs map (pkg/repomap), the link checker
// (internal/docsguard) and the artefact gate (bots) — all walk the committed
// tree through the same two calls: Mask, and FenceScanner.Code over Lines.
// Whatever this package reads differently, they all read differently, so a
// change to the reading must be decided on the corpus the readers serve.
// This is that witness: every tracked .md, .yaml and .yml outside vendor/ that
// git does not mark linguist-generated (the regenerated maps),
// hashed under the reading — the docs and ADRs, and the bots' own skills,
// presets and manifest.yaml under bots/. The walk is internal/corpusreading's,
// the one the release cut and `task corpus:reading` write the golden with:
// it reads only what the index carries, so a build or a local draft run
// before the test does not change what the corpus pins.
//
// Each pin is keyed by the hash of the content it was read from. A file whose
// content still hashes to its pin must read exactly as pinned: a moved
// reading there is a reader change, never an edit, and the review decides
// whether that is the change's point (`task corpus:reading -- --write
// --accept-moved`, then review the moved lines) or its regression. A file edited since the pin, a
// new file and a departed one are not checked, so a doc edit moves no golden
// line and needs no re-pin; a reader change that moves only such files is
// scripts/ci/readerchange's to see (#3979). The release cut re-pins the whole corpus; the
// floor (corpusreading.MinCheckedPercent of the walk read against an
// unchanged pin) keeps a long stretch without a re-pin from decaying into a
// vacuous pass. A walk that finds too few files is a green gate over an
// unread tree — its floor is the walk's own count at the time of writing,
// well under the tracked total.
func TestTheCommittedCorpusKeepsItsReading(t *testing.T) {
	pins := readGolden(t)
	entries, err := corpusreading.Read(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("read the corpus: %v", err)
	}
	var md, yaml int
	for _, e := range entries {
		if path.Ext(e.Path) == ".md" {
			md++
		} else {
			yaml++
		}
	}
	if md < 600 || yaml < 100 {
		t.Fatalf("the walk found %d .md and %d .yaml — it is not reaching the tree", md, yaml)
	}
	inTree, err := corpusreading.TrackedInTree(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("list the index: %v", err)
	}
	v := corpusreading.Compare(pins, entries, inTree)
	t.Log(v.Summary())
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
}

// The cut and `--write` rewrite the whole golden, so the committed golden
// must already be in the generator's form — three hashes and a path per
// line, each path once, in walk order, newline-terminated — or a re-pin
// would also move lines no pin changed and its diff would stop saying which
// pins it moved. It is no longer the generator's output for today's tree:
// files edited since the last re-pin keep their old pin until the next one.
func TestTheGoldenIsInTheGeneratorsForm(t *testing.T) {
	golden := goldenBytes(t)
	pins, err := corpusreading.Parse(golden)
	if err != nil {
		t.Fatalf("parse the golden: %v — a conflict in it: take main's side (`git checkout --ours` in a rebase onto main), then `task corpus:reading`; a branch that is itself a reader change re-pins with `task corpus:reading -- --write --accept-moved`", err)
	}
	if written := corpusreading.Format(pins); !bytes.Equal(written, golden) {
		t.Fatalf("the golden parses but is not the bytes the generator writes for its own pins — re-pin it: task corpus:reading -- --write")
	}
}

func goldenBytes(t *testing.T) []byte {
	t.Helper()
	golden, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(corpusreading.Golden)))
	if err != nil {
		t.Fatalf("read the golden: %v", err)
	}
	return golden
}

func readGolden(t *testing.T) []corpusreading.Entry {
	t.Helper()
	pins, err := corpusreading.Parse(goldenBytes(t))
	if err != nil {
		t.Fatalf("parse the golden: %v", err)
	}
	return pins
}
