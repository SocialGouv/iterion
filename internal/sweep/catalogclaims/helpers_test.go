package catalogclaims

import (
	"path/filepath"
	"testing"
)

// pagesAReaderAndAModelRead is the page class the prose guards scan: every
// bundle README, every verify skill, every bot source and every shared node
// library under root/bots — the texts a human reads to decide, and the texts
// a model is handed as mission. It is bots' list of the same name, rooted.
func pagesAReaderAndAModelRead(t *testing.T, root string) []string {
	t.Helper()
	botsDir := filepath.Join(root, "bots")
	var pages []string
	for _, pattern := range []string{"*/README.md", "*/skills/*.md", "*/*.bot", "*/lib/*.bot"} {
		matched, err := filepath.Glob(filepath.Join(botsDir, pattern))
		if err != nil {
			t.Fatal(err)
		}
		if len(matched) == 0 {
			t.Fatalf("pattern %q matched nothing under %s — the glob is stale", pattern, botsDir)
		}
		pages = append(pages, matched...)
	}
	// A floor, because a scanner that reads nothing passes everything.
	if len(pages) < 200 {
		t.Fatalf("scanned %d pages, want >= 200 — the globs no longer cover the class", len(pages))
	}
	return pages
}
