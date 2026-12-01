package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

// FSLedgerFile is the ledger's file name under a filesystem store root.
const FSLedgerFile = "schema_migrations.json"

// fsLedgerFormat is the on-disk format this binary writes and reads.
const fsLedgerFormat = 1

// fsLedgerLockWait bounds the wait for the cross-process lock. A swap
// holds it for one read and one atomic write.
const fsLedgerLockWait = 10 * time.Second

// FSLedger is the filesystem twin of the ledger: one JSON file under the
// store root. Every swap re-reads the file under the cross-process lock
// and replaces it by an atomic rename, so a reader sees the whole old
// file or the whole new one and a killed writer leaves the old one.
type FSLedger struct {
	path string
	mu   sync.Mutex
}

// NewFSLedger returns the ledger of the store rooted at root.
func NewFSLedger(root string) *FSLedger {
	return &FSLedger{path: filepath.Join(root, FSLedgerFile)}
}

// Path is the ledger file's path.
func (l *FSLedger) Path() string { return l.path }

type fsLedgerDoc struct {
	Format  int     `json:"format"`
	Entries []Entry `json:"entries"`
}

// Entries implements Ledger. It reads without the lock: writes are atomic
// renames, so the file read is always a whole one.
func (l *FSLedger) Entries(_ context.Context) ([]Entry, error) {
	doc, err := l.read()
	if err != nil {
		return nil, err
	}
	return doc.Entries, nil
}

// Entry implements Ledger.
func (l *FSLedger) Entry(_ context.Context, stepID string) (Entry, bool, error) {
	doc, err := l.read()
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range doc.Entries {
		if e.StepID == stepID {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// Swap implements Ledger.
func (l *FSLedger) Swap(ctx context.Context, prev, next Entry) (Entry, error) {
	if err := CheckSwap(prev, next); err != nil {
		return Entry{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, err := l.lock(ctx)
	if err != nil {
		return Entry{}, err
	}
	defer func() { _ = lock.Unlock() }()

	doc, err := l.read()
	if err != nil {
		return Entry{}, err
	}
	i := slices.IndexFunc(doc.Entries, func(e Entry) bool { return e.StepID == next.StepID })
	switch {
	case prev.Revision == 0 && i >= 0:
		return Entry{}, fmt.Errorf("%w: %s already recorded at revision %d", ErrLedgerConflict, next.StepID, doc.Entries[i].Revision)
	case prev.Revision > 0 && i < 0:
		return Entry{}, fmt.Errorf("%w: %s is no longer recorded", ErrLedgerConflict, next.StepID)
	case prev.Revision > 0 && !Matches(doc.Entries[i], prev):
		s := doc.Entries[i]
		return Entry{}, fmt.Errorf("%w: %s is at revision %d state %s, expected revision %d state %s",
			ErrLedgerConflict, next.StepID, s.Revision, s.State, prev.Revision, prev.State)
	}
	stored := next.Clone()
	stored.Revision = prev.Revision + 1
	if i >= 0 {
		doc.Entries[i] = stored
	} else {
		doc.Entries = append(doc.Entries, stored)
	}
	slices.SortFunc(doc.Entries, func(a, b Entry) int { return strings.Compare(a.StepID, b.StepID) })
	doc.Format = fsLedgerFormat
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return Entry{}, fmt.Errorf("migrate: encode ledger %s: %w", l.path, err)
	}
	if err := store.WriteFileAtomic(l.path, append(b, '\n'), 0o600); err != nil {
		return Entry{}, fmt.Errorf("migrate: write ledger %s: %w", l.path, err)
	}
	return stored.Clone(), nil
}

func (l *FSLedger) read() (fsLedgerDoc, error) {
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return fsLedgerDoc{Format: fsLedgerFormat}, nil
	}
	if err != nil {
		return fsLedgerDoc{}, fmt.Errorf("migrate: read ledger %s: %w", l.path, err)
	}
	var doc fsLedgerDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return fsLedgerDoc{}, fmt.Errorf("migrate: decode ledger %s: %w", l.path, err)
	}
	if doc.Format != fsLedgerFormat {
		return fsLedgerDoc{}, fmt.Errorf("migrate: ledger %s is format %d, this binary reads format %d", l.path, doc.Format, fsLedgerFormat)
	}
	return doc, nil
}

func (l *FSLedger) lock(ctx context.Context) (store.RunLock, error) {
	deadline := time.Now().Add(fsLedgerLockWait)
	for {
		lk, err := store.AcquireFileLock(l.path+".lock", "migration ledger")
		if err == nil {
			return lk, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("migrate: ledger %s: lock still held after %s: %w", l.path, fsLedgerLockWait, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("migrate: ledger %s: waiting for the lock: %w", l.path, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
