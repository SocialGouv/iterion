package bots

import (
	"path/filepath"
	"testing"
)

// pagesAReaderAndAModelRead is the page class the prose guards scan: every
// bundle README, every verify skill, every bot source and every shared node
// library — the texts a human reads to decide, and the texts a model is
// handed as mission.
//
// `*/*.bot`, not `*/main.bot`: a bundle may carry sibling entrypoints
// (golden-master ships extend.bot, reanchor.bot and sync-harness.bot) and may
// have no main.bot at all (smoke ships board_smoke.bot), so naming main.bot
// makes four shipped sources invisible to every class claim.
//
// One list for every guard over this class. A copied list drifts, and a claim
// that travels by copy-paste is exactly what these guards exist to catch.
func pagesAReaderAndAModelRead(t *testing.T) []string {
	t.Helper()
	var pages []string
	for _, pattern := range []string{"*/README.md", "*/skills/*.md", "*/*.bot", "*/lib/*.bot"} {
		matched, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if len(matched) == 0 {
			t.Fatalf("pattern %q matched nothing — the glob is stale", pattern)
		}
		pages = append(pages, matched...)
	}
	// A floor, because a scanner that reads nothing passes everything.
	if len(pages) < 200 {
		t.Fatalf("scanned %d pages, want >= 200 — the globs no longer cover the class", len(pages))
	}
	return pages
}
