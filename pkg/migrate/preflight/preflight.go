// Package preflight holds the census items of the v8 cut (v8 L6-02): the
// read-only counts an operator reads, at T-weeks, T-7, T-1 and in the
// window, of what the store still holds that the cut must drain, answer
// or carry. Each item is a migrate.CensusItem, run by `iterion migrate
// epoch --census` beside the steps' censuses, on the same read-only
// Source: a filesystem store through an fs.FS confined to its root, the
// cloud database through migrate.ReadDB. Nothing here writes.
//
// What the census does not reach is named, never counted as zero: an item
// with nothing to count on a backend reports that it does not apply and
// why, naming the read that counts it; a source that is not a run store (a
// root without runs/, a database without a runs collection) fails the
// census. The queue's dead-letter streams, the fleet registry and the
// bucket (scratch banks, the per-run key spaces) are read by the operator
// steps of the runbook (docs/agents/ops/migration-runner.md).
package preflight

import (
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Items returns the v8 cut's census items in report order. An item's id
// never changes once shipped; its version moves when what it counts does.
func Items() []migrate.CensusItem {
	return []migrate.CensusItem{
		runsToDrain{},
		humanQueue{},
		forgeGatedRuns{},
		dlqParkedRuns{},
		runReferences{},
		untenantedDocuments{},
		preLineageSessions{},
		orgsAndTeams{},
		memoryEntries{},
		scratchBanks{},
		fleetRegistry{},
	}
}

// The operator reads the report names for what the census handle does not
// reach. Each runs as written in a POSIX shell: cmd/iterion runs them
// against a test server and checks the route they reach.
const (
	// DLQReadCommand reads the first page of the shared dead-letter stream:
	// 200 messages, the largest page the queue answers (pkg/queue/nats pages
	// a larger limit by 50). The server answers one page and the cursor of
	// the next (next_cursor, 0 once the stream is read): the stream is read
	// by running it again with cursor=<next_cursor> until next_cursor is 0.
	// DLQPoolQuery appended to the query reads a dedicated pool's stream.
	DLQReadCommand = "iterion remote api GET '/api/admin/dlq?limit=200&cursor=0'"
	// DLQPoolQuery names a dedicated pool's stream in the DLQ read's query.
	DLQPoolQuery = "&pool=<name>"
	// FleetReadCommand lists the fleet registry.
	FleetReadCommand = "iterion remote api GET /api/admin/fleet"
)

// drains reports whether the cut must drain a run in status s: every
// status that is not terminal, an unknown one included, and
// failed_resumable, which is terminal for polling but resumable by an
// operator, and which the cut's pre-epoch refusal would strand.
func drains(s store.RunStatus) bool {
	return !s.IsTerminal() || s == store.RunStatusFailedResumable
}

// humanQueueStatuses are the statuses of the human queue (plan amendment
// A5): runs waiting on a person, an answer or an operator resume, which
// must reach zero, be exported or carry a named exemption before the cut.
var humanQueueStatuses = []store.RunStatus{store.RunStatusPausedWaitingHuman, store.RunStatusFailedResumable}

func inHumanQueue(s store.RunStatus) bool {
	for _, h := range humanQueueStatuses {
		if s == h {
			return true
		}
	}
	return false
}

// notDrainedStatuses are the known statuses drains refuses: what a Mongo
// filter leaves out, so the database applies the same predicate the
// filesystem walk does, unknown statuses included.
func notDrainedStatuses() []string {
	var out []string
	for _, s := range store.AllRunStatuses {
		if !drains(s) {
			out = append(out, string(s))
		}
	}
	return out
}

// statusKey is the breakdown key of a run status.
func statusKey(s store.RunStatus) string {
	if s == "" {
		return "status:(none)"
	}
	return "status:" + string(s)
}

func notApplicable(reason string) migrate.ItemCensus {
	return migrate.ItemCensus{Reason: reason}
}
