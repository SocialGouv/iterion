// Package migratetest is the contract suite of pkg/migrate: the ledger
// contract both twins pass, the runner contract run on each backend, and
// the kill -9 witness of a resumable apply. It is test support that lives
// in a normal package so pkg/migrate (filesystem) and pkg/store/mongo
// (Mongo, where the CI's Mongo job runs it) import the same assertions;
// nothing in production links it. A backend brings its own fixture
// records (Records), so the Mongo fixture stays in pkg/store/mongo's test
// files and this package reaches no collection.
package migratetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/store"
)

// WrittenInCensus is the version a census write would leave behind.
const WrittenInCensus = 99

// Records are a backend's fixture records: a version number per id, v1
// before the fixture step and v2 after. The step reads them through the
// read-only Source and changes them through the Target; the suite seeds and
// inspects them through the Target.
type Records interface {
	// V1 lists the ids at v1 through the read-only source, sorted.
	V1(ctx context.Context, src migrate.Source) ([]string, error)
	// WriteThroughSource attempts to set a record to WrittenInCensus with
	// the read-only source, the way a census that breaks its contract
	// would. It returns the handle's refusal; nil means the write went
	// through.
	WriteThroughSource(ctx context.Context, src migrate.Source) error
	// Versions reads every record's version through the target.
	Versions(ctx context.Context, dst migrate.Target) (map[string]int, error)
	// Move moves one record from version from to version to; a record not
	// at from is left alone, which keeps a replayed apply idempotent.
	Move(ctx context.Context, dst migrate.Target, id string, from, to int) error
	// Write creates or overwrites a record at version v.
	Write(ctx context.Context, dst migrate.Target, id string, v int) error
}

// RecordsStep is the fixture step: it moves every v1 record to v2. Its
// knobs reach each guard of the runner on its own.
type RecordsStep struct {
	StepID  string
	Records Records
	Caps    []string
	Boot    bool
	// FixedFingerprint makes the census fingerprint ignore the records,
	// so the count guard is reachable without the fingerprint guard.
	FixedFingerprint bool
	// WriteInCensus makes the census attempt a write through its handle
	// before counting; a census that succeeds wrote it.
	WriteInCensus bool
	// FailAfter > 0 makes Apply return an error after that many records.
	FailAfter int
	// PauseAfter > 0 makes Apply call Paused after that many records and
	// block until its context ends.
	PauseAfter int
	Paused     func()
	// Midway, when set, runs once after Apply's first record, then Apply
	// goes on: what an operation started meanwhile sees of a running
	// apply.
	Midway func()
	// Censused, when set, runs after each census, before it returns: what
	// an operation started meanwhile sees of an apply still re-taking its
	// census.
	Censused func()
}

func (s *RecordsStep) ID() string      { return s.StepID }
func (s *RecordsStep) Summary() string { return "move every fixture record from v1 to v2" }
func (s *RecordsStep) Requirements() migrate.Requirements {
	return migrate.Requirements{Capabilities: s.Caps, Boot: s.Boot}
}

// Census implements migrate.Step on the read-only source.
func (s *RecordsStep) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if s.WriteInCensus {
		if err := s.Records.WriteThroughSource(ctx, src); err != nil {
			return migrate.Census{}, err
		}
	}
	ids, err := s.Records.V1(ctx, src)
	if err != nil {
		return migrate.Census{}, err
	}
	fp := migrate.NewFingerprint(s.StepID)
	if !s.FixedFingerprint {
		for _, id := range ids {
			fp.Add(id)
		}
	}
	if s.Censused != nil {
		s.Censused()
	}
	return migrate.Census{Fingerprint: fp.Sum(), Count: int64(len(ids))}, nil
}

// Apply implements migrate.Step on the writable target.
func (s *RecordsStep) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	vs, err := s.Records.Versions(ctx, dst)
	if err != nil {
		return 0, err
	}
	var ids []string
	for id, v := range vs {
		if v == 1 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if int64(len(ids)) != expected {
		return 0, &migrate.CountMismatchError{StepID: s.StepID, Expected: expected, Live: int64(len(ids))}
	}
	var changed int64
	for i, id := range ids {
		if s.FailAfter > 0 && i == s.FailAfter {
			return changed, fmt.Errorf("fixture failure after %d records", i)
		}
		if err := s.Records.Move(ctx, dst, id, 1, 2); err != nil {
			return changed, err
		}
		changed++
		if s.Midway != nil && i == 0 {
			s.Midway()
		}
		if s.PauseAfter > 0 && i+1 == s.PauseAfter {
			s.Paused()
			<-ctx.Done()
			return changed, ctx.Err()
		}
	}
	return changed, nil
}

// Verify implements migrate.Step on the read-only source.
func (s *RecordsStep) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	ids, err := s.Records.V1(ctx, src)
	return int64(len(ids)), err
}

// Seed writes each id as a v1 record, through the writable target.
func Seed(t *testing.T, env Env, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := env.Records.Write(context.Background(), env.Handles.Target(), id, 1); err != nil {
			t.Fatalf("seed record %s: %v", id, err)
		}
	}
}

// Versions reads every record's version.
func Versions(t *testing.T, env Env) map[string]int {
	t.Helper()
	vs, err := env.Records.Versions(context.Background(), env.Handles.Target())
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	return vs
}

// FSRecords are the fixture records of a filesystem store: one JSON file
// per id under fsRecordsDir.
type FSRecords struct{}

const fsRecordsDir = "migratetest/records"

type fsRecord struct {
	V int `json:"v"`
}

// V1 implements Records.
func (FSRecords) V1(_ context.Context, src migrate.Source) ([]string, error) {
	entries, err := fs.ReadDir(src.FS, fsRecordsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		b, err := fs.ReadFile(src.FS, path.Join(fsRecordsDir, e.Name()))
		if err != nil {
			return nil, err
		}
		var r fsRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("record %s: %w", e.Name(), err)
		}
		if r.V == 1 {
			ids = append(ids, strings.TrimSuffix(e.Name(), ".json"))
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// WriteThroughSource implements Records: it opens a record through the
// census FS and writes to the file it got.
func (FSRecords) WriteThroughSource(_ context.Context, src migrate.Source) error {
	entries, err := fs.ReadDir(src.FS, fsRecordsDir)
	if err != nil || len(entries) == 0 {
		return fmt.Errorf("census write fixture: no record to write to: %v", err)
	}
	f, err := src.FS.Open(path.Join(fsRecordsDir, entries[0].Name()))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	w, ok := f.(io.Writer)
	if !ok {
		return fmt.Errorf("census write fixture: %w: the file handle has no Write", migrate.ErrReadOnly)
	}
	b, _ := json.Marshal(fsRecord{V: WrittenInCensus})
	if _, err := w.Write(b); err != nil {
		return fmt.Errorf("census write fixture: write refused: %w", err)
	}
	return nil
}

// Versions implements Records.
func (FSRecords) Versions(_ context.Context, dst migrate.Target) (map[string]int, error) {
	out := map[string]int{}
	dir := filepath.Join(dst.StoreRoot, filepath.FromSlash(fsRecordsDir))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var r fsRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("record %s: %w", e.Name(), err)
		}
		out[strings.TrimSuffix(e.Name(), ".json")] = r.V
	}
	return out, nil
}

// Move implements Records.
func (FSRecords) Move(_ context.Context, dst migrate.Target, id string, from, to int) error {
	p := filepath.Join(dst.StoreRoot, filepath.FromSlash(fsRecordsDir), id+".json")
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var r fsRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("record %s: %w", id, err)
	}
	if r.V != from {
		return nil
	}
	out, _ := json.Marshal(fsRecord{V: to})
	return store.WriteFileAtomic(p, out, 0o600)
}

// Write implements Records.
func (FSRecords) Write(_ context.Context, dst migrate.Target, id string, v int) error {
	p := filepath.Join(dst.StoreRoot, filepath.FromSlash(fsRecordsDir), id+".json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(fsRecord{V: v})
	return store.WriteFileAtomic(p, b, 0o600)
}
