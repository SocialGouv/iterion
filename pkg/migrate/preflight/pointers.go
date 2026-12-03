package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/pkg/store"
)

// fsRecords is a set of records a local server keeps under the store root:
// the members of one object of a JSON file (file and member), or one JSON
// document per file of a directory (dir).
type fsRecords struct {
	file, member string
	dir          string
}

// The platform's records a local server keeps under the store root, where
// their owners write them.
var (
	// runwatch.NewFSStore(root).
	fsRunWatches       = &fsRecords{file: "assistant-run-watches.json", member: "watches"}
	fsRunWatchEpisodes = &fsRecords{file: "assistant-run-watches.json", member: "episodes"}
	// assistantmission.NewFSStore(root).
	fsAssistantMissions = &fsRecords{file: "assistant-missions.json", member: "missions"}
	// trigger.SubscriptionJournalPath(root).
	fsTriggerSubscriptions = &fsRecords{file: "dispatcher/trigger-subscriptions.json", member: "subscriptions"}
	// The connector intake store the local server opens (pkg/cli/studio.go).
	fsConnectorPairs = &fsRecords{file: "connector/intakes.json", member: "pairs"}
	// The native board the local server opens under dispatcher/, one file
	// per card (pkg/dispatcher/native).
	fsBoardIssues = &fsRecords{dir: "dispatcher/issues"}
)

// fsEach is the path step that reads every element of a JSON array.
const fsEach = "[]"

// fsRecordReader reads each record set once per census.
type fsRecordReader struct {
	fsys fs.FS
	read map[fsRecords][]any
}

func (r fsRecordReader) records(ctx context.Context, set fsRecords) ([]any, error) {
	if recs, ok := r.read[set]; ok {
		return recs, nil
	}
	recs, err := readFSRecords(ctx, r.fsys, set)
	if err != nil {
		return nil, err
	}
	r.read[set] = recs
	return recs, nil
}

// readFSRecords decodes a record set. A file or directory that is not
// there holds no record: the local server creates it on its first write.
func readFSRecords(ctx context.Context, fsys fs.FS, set fsRecords) ([]any, error) {
	if set.dir != "" {
		entries, err := fs.ReadDir(fsys, set.dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", set.dir, err)
		}
		var out []any
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if e.IsDir() || path.Ext(e.Name()) != ".json" {
				continue
			}
			rec, err := readJSONFile(fsys, path.Join(set.dir, e.Name()))
			if errors.Is(err, fs.ErrNotExist) {
				// Removed after the listing: the record is gone, as the
				// owner's own scan reads it (pkg/dispatcher/native).
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, rec)
		}
		return out, nil
	}
	doc, err := readJSONFile(fsys, set.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	obj, ok := doc.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a JSON object", set.file)
	}
	members, ok := obj[set.member].(map[string]any)
	if !ok {
		if obj[set.member] == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %s is not a JSON object", set.file, set.member)
	}
	keys := make([]string, 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, members[k])
	}
	return out, nil
}

func readJSONFile(fsys fs.FS, name string) (any, error) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("decode %s: %w", name, err)
	}
	return v, nil
}

// jsonPathValues returns the values at p in a decoded JSON document. An
// fsEach step reads every element of an array, and reads a value that is
// not an array as its one element, as Mongo's $unwind does.
func jsonPathValues(v any, p []string) []any {
	if len(p) == 0 {
		return []any{v}
	}
	if p[0] == fsEach {
		elems, ok := v.([]any)
		if !ok {
			if v == nil {
				return nil
			}
			elems = []any{v}
		}
		var out []any
		for _, e := range elems {
			out = append(out, jsonPathValues(e, p[1:])...)
		}
		return out
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	child, ok := obj[p[0]]
	if !ok {
		return nil
	}
	return jsonPathValues(child, p[1:])
}

// fsRunKeyedDir is a directory under the store root that holds one
// subdirectory per run id.
type fsRunKeyedDir struct {
	dir string
	// skipDot skips the dot-prefixed entries, which hold no run.
	skipDot bool
}

// fsRunKeyedDirs are the per-run directories a local server keeps under the
// store root, outside the run store: a run's git worktree
// (pkg/runtime/worktree.go setupWorktree; the dot-prefixed entries are the
// pool's store state, pkg/worktreepool) and its merge clone
// (pkg/runview/merge_remote.go repoTargetedMergeRoot).
var fsRunKeyedDirs = []fsRunKeyedDir{
	{dir: "worktrees", skipDot: true},
	{dir: "merges"},
}

// fsRunDirs reads the run ids of a directory that holds one subdirectory
// per run id, one record each. A directory that is not there holds none.
func fsRunDirs(ctx context.Context, fsys fs.FS, d fsRunKeyedDir) ([]runRefGroup, error) {
	entries, err := fs.ReadDir(fsys, d.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", d.dir, err)
	}
	var out []runRefGroup
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !e.IsDir() || (d.skipDot && strings.HasPrefix(e.Name(), ".")) {
			continue
		}
		out = append(out, runRefGroup{RunID: e.Name(), N: 1})
	}
	return out, nil
}

// fsRunDataRuns reads the run ids that hold incarnation run data, one
// record per run id and format: store.FSRunDataDir/f<format>/<run id>/.
func fsRunDataRuns(ctx context.Context, fsys fs.FS) ([]runRefGroup, error) {
	formats, err := fs.ReadDir(fsys, store.FSRunDataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", store.FSRunDataDir, err)
	}
	var out []runRefGroup
	for _, f := range formats {
		if !f.IsDir() {
			continue
		}
		runs, err := fsRunDirs(ctx, fsys, fsRunKeyedDir{dir: path.Join(store.FSRunDataDir, f.Name())})
		if err != nil {
			return nil, err
		}
		out = append(out, runs...)
	}
	return out, nil
}
