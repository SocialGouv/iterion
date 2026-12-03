package store

// The filesystem run store's layout as a read-only census reads it, through
// an fs.FS confined to the store root (pkg/migrate/preflight). These are the
// names the store itself writes: census_layout_test.go pins each one to a
// file the store produced.
const (
	// FSRunsDir holds one directory per run, named by the run id.
	FSRunsDir = "runs"
	// FSRunDocument is the run document inside a run directory.
	FSRunDocument = "run.json"
	// FSRunDeletionMarker tombstones the directory of a deleted run.
	FSRunDeletionMarker = deletionMarkerName
	// FSScratchBank is the parked scratch bank of a run whose data lives
	// in its run directory (the legacy run-data protocol): one gzip'd tar.
	FSScratchBank = "scratch-bank.tgz"
	// FSRunDataDir holds the data of the runs of the incarnation protocol,
	// outside runs/: FSRunDataDir/f<format>/<run id>/<birth id>/.
	FSRunDataDir = ".run-data-v1"
)

// FSRunDeletionKeeps reports whether the directory of a deleted run keeps
// an entry named name once its delete is done: the tombstone, or a lock
// file an open handle held through the delete. Any other entry is a record
// of the deleted run its delete did not remove.
func FSRunDeletionKeeps(name string) bool {
	return name == deletionMarkerName || isLockFileName(name)
}
