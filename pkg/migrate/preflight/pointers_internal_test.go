package preflight

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// vanishingFS lists every file of its map, but a read of a name in gone
// fails with err: the file was removed, or became unreadable, between the
// listing and the read.
type vanishingFS struct {
	fstest.MapFS
	gone map[string]error
}

func (v vanishingFS) Open(name string) (fs.File, error) {
	if err, ok := v.gone[name]; ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return v.MapFS.Open(name)
}

func (v vanishingFS) ReadFile(name string) ([]byte, error) {
	if err, ok := v.gone[name]; ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return v.MapFS.ReadFile(name)
}

func cardsFS(gone map[string]error) vanishingFS {
	return vanishingFS{
		MapFS: fstest.MapFS{
			"dispatcher/issues/a.json":        {Data: []byte(`{"issue":{"lastrunid":"r1"}}`)},
			"dispatcher/issues/vanished.json": {Data: []byte(`{}`)},
		},
		gone: gone,
	}
}

// A card removed after the listing is gone, as the board reads it: the
// census reads the cards that are still there.
func TestReadFSRecordsSkipsACardRemovedAfterTheListing(t *testing.T) {
	fsys := cardsFS(map[string]error{"dispatcher/issues/vanished.json": fs.ErrNotExist})
	recs, err := readFSRecords(context.Background(), fsys, *fsBoardIssues)
	if err != nil {
		t.Fatalf("read the cards: %v, want the vanished one skipped", err)
	}
	if len(recs) != 1 {
		t.Fatalf("read %d cards (%v), want the one still there", len(recs), recs)
	}
}

// Any other failure to read a listed card, and a card that is not JSON,
// fail the census.
func TestReadFSRecordsFailsOnAnyOtherReadOrDecodeError(t *testing.T) {
	denied := cardsFS(map[string]error{"dispatcher/issues/vanished.json": fs.ErrPermission})
	if _, err := readFSRecords(context.Background(), denied, *fsBoardIssues); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read a card the census may not open: err = %v, want the permission error", err)
	}
	garbled := cardsFS(nil)
	garbled.MapFS["dispatcher/issues/vanished.json"] = &fstest.MapFile{Data: []byte("not json")}
	if _, err := readFSRecords(context.Background(), garbled, *fsBoardIssues); err == nil || !strings.Contains(err.Error(), "decode dispatcher/issues/vanished.json") {
		t.Fatalf("read a card that is not JSON: err = %v, want the decode error naming it", err)
	}
}
