package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

var _ RunValueFormatCreator = (*FilesystemRunStore)(nil)

func (s *FilesystemRunStore) CreateRunWithValueFormat(ctx context.Context, spec RunCreateSpec) (*Run, error) {
	// The store lock spans the birth policy read (newRunFromSpec) and the
	// exclusive create. A refusal leaves the store untouched: the run's write
	// lock file is created after it.
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.newRunFromSpec(ctx, spec)
	if err != nil {
		return nil, err
	}
	if err = s.writeRunNewContext(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// newRunFromSpec resolves canonical birth metadata against this store's real
// parent namespace. Staged publication uses it without constructing a second
// store rooted at its private staging directory. It is the filesystem's
// creation boundary (ResolveBirth). CreateRunWithValueFormat calls it under
// the store lock. A staged Publish calls it under its per-ID reservation,
// before it takes the store lock, so a ledger transition between this read
// and the publication is not excluded (an open window of the birth policy).
func (s *FilesystemRunStore) newRunFromSpec(ctx context.Context, spec RunCreateSpec) (*Run, error) {
	spec, err := spec.Normalize(ctx)
	if err != nil {
		return nil, err
	}
	if err = sanitizePathComponent("run ID", spec.ID); err != nil {
		return nil, err
	}
	if len(spec.ID) > 255 {
		// The same bound the stream open enforces: a run this store cannot
		// stream must never be created.
		return nil, errors.Join(ErrInvalidRunDataIdentity, fmt.Errorf("run id is %d bytes", len(spec.ID)))
	}
	if spec.Status == "" {
		spec.Status = RunStatusRunning
	}
	spec, parent, err := ResolveBirth(ctx, s, spec)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r := &Run{ID: spec.ID, WorkflowName: spec.WorkflowName, ParentRunID: spec.ParentRunID, FilePath: spec.FilePath, BotID: spec.BotID, Inputs: spec.Inputs, Status: spec.Status, FormatVersion: int(spec.Format), DataProtocol: spec.DataProtocol, CreatedAt: now, UpdatedAt: now, LaunchEnv: CaptureLaunchEnv(), IterionVersion: appinfo.FullVersion()}
	// Match the cloud birth: an authenticated local server still needs the
	// principal that owns a run. With no identity (ordinary CLI), both stay empty.
	r.TenantID, _ = TenantFromContext(ctx)
	r.OwnerID, _ = OwnerFromContext(ctx)
	ChildTrustFromParent(r, parent)
	if spec.Status == RunStatusQueued {
		r.QueuedAt = &now
	}
	return r, nil
}

// Exact births cannot reinterpret legacy payloads written before run.json.
// Logs, PID/control files and empty directories carry no exact-value records.
func (s *FilesystemRunStore) checkExactBirthNamespace(id string) error {
	if _, err := os.Stat(s.runJSONPath(id)); err == nil {
		return fmt.Errorf("store: run %s already exists: %w", id, fs.ErrExist)
	} else if !os.IsNotExist(err) {
		return err
	}
	eventPath := filepath.Join(s.runDir(id), "events.jsonl")
	if info, err := os.Stat(eventPath); err == nil {
		if info.Size() != 0 {
			return fmt.Errorf("%w: preexisting events", ErrInvalidValueFormat)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, name := range []string{"artifacts", "interactions"} {
		root := filepath.Join(s.runDir(id), name)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) && path == root {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if name == "interactions" && path == filepath.Join(root, ".answer.lock") {
				return nil
			}
			return fmt.Errorf("%w: preexisting %s payload", ErrInvalidValueFormat, name)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
func marshalRunValueJSON(ctx context.Context, r *Run) ([]byte, error) {
	if err := RequireRunDataStorage(r.DataProtocol); err != nil {
		return nil, err
	}
	raw, err := EncodeValueRecordJSON(ctx, ValueFormat(r.FormatVersion), ExactRun, r)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err = json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), ctx.Err()
}
