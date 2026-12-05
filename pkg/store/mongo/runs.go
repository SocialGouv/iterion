package mongo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/internal/mongoutil"
	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/blob"
)

// CreateRun inserts a new run document with status=queued. Cloud
// runs always start queued; the runner pod transitions them to
// running on pickup (plan §F T-31).
func (s *Store) CreateRun(ctx context.Context, id, workflowName string, inputs map[string]any) (*store.Run, error) {
	return s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: workflowName, Inputs: inputs, Format: store.LegacyValueFormat})
}

var _ store.ParentedRunCreator = (*Store)(nil)

// CreateChildRun inserts a new run document (status=queued, like
// CreateRun) with ParentRunID stamped in the same insert, so the cloud
// launch path persists the parent link without a follow-up SaveRun.
// Implements store.ParentedRunCreator.
//
// The filesystem twin's rule, in the same change: the parent is read and the
// child inherits its workspace provenance (store.ChildTrustFromParent); a
// parent this store cannot read is refused, typed
// (store.ErrChildParentUnreadable). The read is tenant-scoped like every read
// here, so a parent in another tenant is not found and the child is refused by
// the same rule — which is why a caller hands this method the launch's
// tenant rather than this method bypassing its own filter.
func (s *Store) CreateChildRun(ctx context.Context, id, workflowName, parentRunID string, inputs map[string]any) (*store.Run, error) {
	if parentRunID == "" {
		return nil, fmt.Errorf("%w: child run %s names an empty parent", store.ErrChildParentUnreadable, id)
	}
	return s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: workflowName, ParentRunID: parentRunID, Inputs: inputs, Format: store.LegacyValueFormat})
}

// LoadRun fetches the run document by _id. The query is implicitly
// scoped by tenant_id when the ctx carries one — a tenant-scoped
// caller asking for a run that belongs to another tenant gets a
// not-found, never a leak. Refuses documents written by a future
// schema version (plan §D.5).
func (s *Store) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	return s.loadRunFrom(ctx, s.runs, id)
}

// loadRunFrom is LoadRun on a clone of the runs collection — the ledger's
// judgments read the primary (primaryRuns) whatever the URI prefers.
func (s *Store) loadRunFrom(ctx context.Context, runs *mongo.Collection, id string) (*store.Run, error) {
	r, err := s.loadRunValueRecordFrom(ctx, runs, id, options.FindOne().SetProjection(bson.M{codemodeScratchField: 0}))
	if err != nil {
		return nil, err
	}
	if r.DeletedAt != nil {
		return nil, fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunDeleted)
	}
	if r.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("store/mongo: run %s schema version %d unknown, upgrade required: %w", id, r.SchemaVersion, store.ErrRunMetadataUndecodable)
	}
	return &r, nil
}

var _ store.RunListingStore = (*Store)(nil)

// LoadRunForListing is LoadRun with the recorded workflow source projected
// away server-side (store.RunListingStore), so the text of the unit a run
// executed neither crosses the wire nor is held by a listing that never reads
// it. Same tenant filter and the same deleted / schema-version refusals as
// LoadRun: a projection must not become a second, laxer door.
func (s *Store) LoadRunForListing(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.loadRunValueRecord(ctx, id, options.FindOne().SetProjection(listingProjection()))
	if err != nil {
		return nil, err
	}
	return listingRecord(id, r)
}

// listingProjection leaves out of a listing read the fields no listing reads:
// the recorded workflow source and the codemode scratch.
func listingProjection() bson.M {
	return bson.M{"workflow_source": 0, "workflow_sources": 0, codemodeScratchField: 0}
}

// listingRecord applies LoadRun's deleted / schema-version refusals to a
// decoded listing record and marks it projected. Shared by the per-id and the
// window listing, so neither is a laxer door than LoadRun.
func listingRecord(id string, r store.Run) (*store.Run, error) {
	if r.DeletedAt != nil {
		return nil, fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunDeleted)
	}
	if r.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("store/mongo: run %s schema version %d unknown, upgrade required: %w", id, r.SchemaVersion, store.ErrRunMetadataUndecodable)
	}
	r.SourceOmitted = true
	return &r, nil
}

// DeleteRun permanently removes a run and all of its data: the run
// document, its events, seq counter, interactions, queued user-messages
// (Mongo), and every artifact + attachment blob. Tenant-scoped when the
// ctx carries a tenant, so a tenant can only delete its own runs.
// Idempotent — a gone run is a no-op. A delete bound to a run no document
// holds any more is refused instead (boundDeletionAbsence).
//
// Order: retain the original format, write its pending tombstone, sweep only
// its namespaces, then remove child metadata and mark cleanup complete under
// that same tombstone. Pending tombstones cannot be pruned or recreated.
func (s *Store) DeleteRun(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("store/mongo: DeleteRun requires a run id")
	}
	original, _, err := s.readRunFormatMetadata(ctx, id)
	if err != nil {
		return err
	}
	if original == nil {
		original = &store.Run{ID: id, FormatVersion: 1}
	}
	ctx, objects, err := s.runObjectsFromRun(ctx, original)
	if err != nil {
		return err
	}
	// Both exact byte capabilities must exist before the pending tombstone.
	// A missing backend capability is a refusal, not a partially started delete.
	if original.FormatVersion == int(store.ExactValueFormat) {
		if _, ok := s.blob.(blob.ValueFormatArtifacts); !ok {
			return store.ErrValueFormatCapability
		}
	}
	var scratchRoot string
	var scratchDir *store.IncarnationDirectory
	if s.runFilesScratch != "" {
		format, e := store.ValueFormatForWrite(ctx, id)
		if e != nil {
			return e
		}
		if original.DataProtocol == store.IncarnationRunData {
			scratchDir, _, err = s.openRunFilesNamespace(ctx, id, format, false)
			if err != nil {
				return err
			}
			if scratchDir != nil {
				defer scratchDir.Close()
			}
		} else {
			scratchRoot, err = s.runFilesScratchForBinding(ctx, id, format)
			if err != nil {
				return err
			}
		}

	}
	target, pending, err := s.beginValueDeletion(ctx, id)
	if err != nil {
		return err
	}
	if !pending {
		return nil
	}
	if err = s.deleteValueArtifacts(ctx, target.Format, id); err != nil {
		return fmt.Errorf("store/mongo: artifact cleanup: %w", err)
	}
	if err := objects.DeleteRunAttachments(ctx, id); err != nil {
		return fmt.Errorf("store/mongo: blob delete attachments %s: %w", id, err)
	}
	if err := objects.DeleteRunToolBlobs(ctx, id); err != nil {
		return fmt.Errorf("store/mongo: blob delete tool blobs %s: %w", id, err)
	}
	if err := objects.DeleteRunFiles(ctx, id); err != nil {
		return fmt.Errorf("store/mongo: blob delete run files %s: %w", id, err)
	}
	if err := s.blob.DeleteRunIR(ctx, id); err != nil {
		return fmt.Errorf("store/mongo: blob delete IR blob %s: %w", id, err)
	}
	if err := objects.DeleteRunBackendSessions(ctx, id); err != nil {
		return fmt.Errorf("store/mongo: blob delete backend sessions %s: %w", id, err)
	}
	// Also sweep the runner-local scratch dir if this store owns one (a
	// runner-side store; server-side stores leave runFilesScratch empty
	// so the join is harmless but the tree never exists).
	if original.DataProtocol == store.IncarnationRunData {
		if scratchDir != nil {
			if err := removeRunFilesNamespace(ctx, scratchDir); err != nil {
				return err
			}
		}
	} else if s.runFilesScratch != "" {
		if err := os.RemoveAll(scratchRoot); err != nil {
			return fmt.Errorf("store/mongo: remove run files scratch %s: %w", id, err)
		}
	}
	streamNS, err := s.streamNamespace(ctx, id, original)
	if err != nil {
		return err
	}
	return s.completeValueDeletion(ctx, id, target, func(ctx context.Context) error {
		if streamNS.namespace != "" {
			for _, coll := range []*mongo.Collection{streamNS.events, streamNS.logs, streamNS.plans, streamNS.notes} {
				if _, err := coll.DeleteMany(ctx, streamNS.filter(ctx, nil)); err != nil {
					return err
				}
			}
			if _, err := streamNS.seq.DeleteMany(ctx, bson.M{"_id": streamNS.counterKey(ctx)}); err != nil {
				return err
			}
		}
		inbox, err := s.inboxNamespace(ctx, id, original)
		if err != nil {
			return err
		}
		if _, err = inbox.collection.DeleteMany(ctx, inbox.filter(ctx, bson.M{"run_id": id})); err != nil {
			return fmt.Errorf("store/mongo: delete inbox for run %s: %w", id, err)
		}
		// run_seq is keyed by the COMPOUND _id {tenant_id, run_id} (events.go) and
		// carries no top-level run_id, so the run_id sweep below never matched it:
		// every deleted run left its sequence counter behind, for the lifetime of
		// the database. Deleted here, by the key the counter is actually written
		// under. The legacy plain-string _id (the pre-compound cohort named in
		// events.go) is included: it is the same counter under its old key, and a
		// counter is self-healing — seedStreamSeqField re-seeds it from the persisted
		// tail — so the one shape this cannot distinguish costs a re-seed, not
		// data.
		if streamNS.namespace == "" {
			compoundSeq := bson.M{"_id.run_id": id}
			if tenantID, ok := store.TenantFromContext(ctx); ok && tenantID != "" {
				compoundSeq["_id.tenant_id"] = tenantID
			}
			seqFilter := bson.M{"$or": bson.A{compoundSeq, bson.M{"_id": id}}}
			if _, err := s.runSeq.DeleteMany(ctx, seqFilter); err != nil {
				return fmt.Errorf("store/mongo: delete run_seq for run %s: %w", id, err)
			}
		}
		// The credential-slot ledger (cred_slots.go) is keyed by FINGERPRINT and
		// names the run inside its holders array, tenant-blind: a platform key's
		// row lists every tenant's runs. Pulled by that key, so a deleted run frees
		// its slot now rather than when a refusal's reconcile finds its document
		// gone past the grace.
		if _, err := s.credSlots.UpdateMany(ctx, bson.M{"holders.run_id": id},
			bson.M{"$pull": bson.M{"holders": bson.M{"run_id": id}}, "$set": bson.M{"updated_at": time.Now().UTC()}}); err != nil {
			return fmt.Errorf("store/mongo: release cred slots of run %s: %w", id, err)
		}
		children := []struct {
			name string
			coll *mongo.Collection
		}{
			{"events", s.events},
			{"interactions", s.interactions},
			{"run_gitmeta", s.runGitMeta},
			{"run_plans", s.runPlans},
			{"run_notes", s.runNotes},
			{"run_turns", s.runTurns},
			{"run_logs", s.runLogs},
			{"run_tags", s.runTags},
			{"run_route_decisions", s.routeDecisions},
		}
		for _, c := range children {
			if streamNS.namespace != "" && (c.name == "events" || c.name == "run_logs" || c.name == "run_plans" || c.name == "run_notes") {
				continue
			}
			if _, err := c.coll.DeleteMany(ctx, withTenantFilter(ctx, bson.M{"run_id": id})); err != nil {
				return fmt.Errorf("store/mongo: delete %s for run %s: %w", c.name, id, err)
			}
		}
		return nil
	})
}

// Prune waits for durable cleanup completion before allowing another birth.

func (s *Store) PruneDeletionMarkers(ctx context.Context, cutoff time.Time) (int, error) {
	return s.pruneValueDeletionMarkers(ctx, cutoff)
}

// runDeleted reports whether the run document carries the deletion
// tombstone. Used by the append-shaped writers (events, messages,
// interactions, attachments) whose inserts have no run-doc filter to
// piggyback the predicate on.
func (s *Store) runDeleted(ctx context.Context, id string) bool {
	var doc struct {
		DeletedAt *time.Time `bson:"deleted_at"`
	}
	err := s.runs.FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id}),
		options.FindOne().SetProjection(bson.M{"deleted_at": 1})).Decode(&doc)
	return err == nil && doc.DeletedAt != nil
}

// guardNotDeleted is the shared typed refusal for tombstoned runs.
func (s *Store) guardNotDeleted(ctx context.Context, id string) error {
	if s.runDeleted(ctx, id) {
		return fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunDeleted)
	}
	return nil
}

// notDeleted adds the tombstone-exclusion predicate to a runs-collection
// filter, so UpdateOne-shaped writers can never land on a skeleton doc.
func notDeleted(filter bson.M) bson.M {
	filter["deleted_at"] = bson.M{"$exists": false}
	return filter
}

// SaveRun replaces the run document atomically. Tenant-scoped
// callers can only overwrite documents belonging to their tenant.
// writeOnceString is the aggregation half of a WRITE-ONCE string field: a
// non-empty persisted value always wins, and an empty one is never
// materialised.
//
// Written as a $cond on emptiness rather than $ifNull on null, because
// $ifNull only shields against a MISSING field. `{$literal: ""}` is non-null,
// so the obvious `$ifNull` spelling MATERIALISES `""` on the first ordinary
// save — and every launcher alive today saves a run knowing nothing about
// trust. Once the field exists as `""`, `$ifNull` keeps it forever, so a lane
// that later marks the run fork cannot: the value reads back as
// RunTrustDefault, i.e. TRUSTED, and every capability keyed on the marker
// stays granted. Silent, and fail-OPEN — the worst direction.
//
// (It did NOT let a rival non-empty value overwrite a stored one; both
// spellings refuse that. Said explicitly because an earlier revision of this
// comment claimed otherwise.)
//
// The rule matches the filesystem twin exactly — there, `if persisted.X != ""
// { keep persisted }` — and the twins must agree, or the guarantee depends on
// which store a deployment runs.
func writeOnceString(field, incoming string) bson.M {
	if incoming == "" {
		// Nothing to write: keep what is stored, or leave the field absent.
		return bson.M{"$ifNull": bson.A{field, "$$REMOVE"}}
	}
	return bson.M{"$cond": bson.A{
		bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{field, ""}}, ""}},
		field,
		bson.M{"$literal": incoming},
	}}
}

func (s *Store) SaveRun(ctx context.Context, r *store.Run) error {
	return s.saveRun(ctx, r, nil)
}

// saveRun is SaveRun, and with a park SaveParkedLaunchRun: the same
// replacement with the park's retry armed and its continuation in a second
// stage of the one update.
func (s *Store) saveRun(ctx context.Context, r *store.Run, park *store.CapacityPark) error {
	if _, err := store.CheckRunFormatReplacement(ctx, r, r); err != nil {
		return err
	}
	if err := store.CheckRunDataReplacement(ctx, r, r); err != nil {
		return err
	}
	// preserveUnknownBSON keeps only fields this struct does NOT know, so a
	// blanked-but-known workflow_source is dropped rather than preserved: the
	// projection must not reach a whole-document replace.
	if err := store.GuardProjectedWrite(r); err != nil {
		return err
	}
	if r.Status != store.RunStatusRunning {
		r.AwaitAnswersWaits = nil
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		r.WarmHold = nil
	}
	if err := s.guardNotDeleted(ctx, r.ID); err != nil {
		return err
	}
	r.UpdatedAt = time.Now().UTC()
	r.SchemaVersion = SchemaVersion
	stampTenant(ctx, r)
	// The merge claim is owned by ClaimMerge/UpdateRunMergeIf. A caller
	// whose copy predates a live claim (rename, rewind bookkeeping)
	// must not disavow it through this full-document replace. Version-
	// checked at the final write: a claim landing after the caller loaded
	// its copy refuses the save, including inside this read/write window.
	// Keep the raw pre-image as well: an older writer cannot serialize fields
	// only a newer Run/Checkpoint struct knows. The final version CAS makes
	// this read and the replacement one optimistic transaction.
	var previous bson.M
	var formatPreimage *store.Run
	previousRaw, ferr := s.runs.FindOne(ctx, notDeleted(withTenantFilter(ctx, bson.M{"_id": r.ID})),
		options.FindOne().SetProjection(bson.M{codemodeScratchField: 0})).Raw()
	if ferr != nil && !errors.Is(ferr, mongo.ErrNoDocuments) {
		return fmt.Errorf("store/mongo: read run %s before replacement: %w", r.ID, ferr)
	}
	if ferr == nil {
		if _, err := store.RunValueFormatFromBSON(ctx, previousRaw); err != nil {
			return err
		}
		header, err := store.RunDataHeaderFromBSON(ctx, previousRaw)
		if err != nil {
			return err
		}
		if _, err := store.ValidateRunDataObservation(ctx, r.ID, header); err != nil {
			return err
		}
		if err := store.RequireRunDataStorage(header.Protocol); err != nil {
			return err
		}
		// Decode without the public payload registry: unknown values must
		// retain their BSON types too (its int32 -> int64 normalization is
		// useful to engine consumers, but this is a lossless storage copy).
		if err := bson.Unmarshal(previousRaw, &previous); err != nil {
			return err
		}
		var cur struct {
			BirthID        string            `bson:"birth_id"`
			FormatVersion  int               `bson:"format_version"`
			MergeStatus    store.MergeStatus `bson:"merge_status"`
			MergeClaimedAt time.Time         `bson:"merge_claimed_at"`
			SchemaVersion  int               `bson:"v"`
			RetryState     struct {
				Attempts int `bson:"attempts"`
			} `bson:"retry_state"`
		}
		if err := bson.Unmarshal(previousRaw, &cur); err != nil {
			return err
		}
		// The budget is read on the pre-image the final write is fenced to
		// (its version), so the check and the write are one decision.
		if park != nil && park.Charge && cur.RetryState.Attempts >= park.MaxAttempts {
			return fmt.Errorf("store/mongo: park run %s: %d of %d attempts spent: %w", r.ID, cur.RetryState.Attempts, park.MaxAttempts, store.ErrCapacityParkBudgetSpent)
		}
		formatPreimage = &store.Run{ID: r.ID, FormatVersion: cur.FormatVersion, BirthID: cur.BirthID, DataProtocol: header.Protocol}
		if r.BirthID != "" && r.BirthID != cur.BirthID {
			return fmt.Errorf("store/mongo: run %s birth identity: %w", r.ID, store.ErrRunConflict)
		}
		if cur.SchemaVersion > SchemaVersion {
			return fmt.Errorf("store/mongo: run %s schema version %d unknown, upgrade required: %w", r.ID, cur.SchemaVersion, store.ErrRunMetadataUndecodable)
		}
		if r.MergeStatus != store.MergeStatusMerging && cur.MergeStatus == store.MergeStatusMerging {
			r.MergeStatus = cur.MergeStatus
			r.MergeClaimedAt = cur.MergeClaimedAt
		}
	}
	preservedFormat, err := store.CheckRunFormatReplacement(ctx, formatPreimage, r)
	if err != nil {
		return err
	}
	if err := store.CheckRunDataReplacement(ctx, formatPreimage, r); err != nil {
		return err
	}
	r.FormatVersion = preservedFormat
	// The notDeleted predicate closes the guard's TOCTOU window: a
	// DeleteRun racing between the check above and this write leaves a
	// tombstoned doc the filter no longer matches, and the upsert then
	// trips the duplicate-_id error instead of resurrecting the run.
	// Best-effort guard: a copy whose STATUS is already non-failure
	// must not resurrect its failure code through this full-document
	// write. A copy stale on the status itself still rewrites
	// status+code together only when its loaded version still matches.
	// A concurrent write refuses the replacement.
	if !r.Status.CarriesFailureCode() {
		r.FailureCode = ""
		r.EndReason = ""
	}
	// Same discipline for the pause pointer: a full-document write on a
	// non-carrying status must not resurrect consumed interaction
	// evidence (mirrors the FS twin).
	if !r.Status.CarriesPausePointer() && r.Checkpoint != nil &&
		(r.Checkpoint.InteractionID != "" || len(r.Checkpoint.InteractionQuestions) > 0) {
		cp := *r.Checkpoint
		cp.InteractionID = ""
		cp.InteractionQuestions = nil
		r.Checkpoint = &cp
	}
	// Pipeline update instead of a plain ReplaceOne: the outcome
	// bookkeeping (outcome_seq / continuation_state) does not belong to
	// full-document savers — a caller replaying a stale in-memory Run
	// must not rewind the episode counter or resurrect a continuation a
	// status transition wrote meanwhile. Same persisted status ⇒ keep
	// the persisted values; a status change through SaveRun IS a
	// transition ⇒ new episode on terminal arrival, continuation
	// cleared (untyped). Mirrors FilesystemRunStore.
	raw, err := store.EncodeValueRecordBSON(ctx, store.ValueFormat(r.FormatVersion), store.ExactRun, r)
	if err != nil {
		return fmt.Errorf("store/mongo: marshal run %s: %w", r.ID, err)
	}
	var doc bson.M
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("store/mongo: remarshal run %s: %w", r.ID, err)
	}
	if err = setInputPRURLProjection(ctx, doc, store.ValueFormat(r.FormatVersion)); err != nil {
		return fmt.Errorf("store/mongo: project run PR URL: %w", err)
	}
	if previous != nil {
		merged, err := preserveUnknownBSON(previous, doc, reflect.TypeFor[store.Run]())
		if err != nil {
			return fmt.Errorf("store/mongo: preserve unknown fields of run %s: %w", r.ID, err)
		}
		doc = merged.(bson.M)
	}
	delete(doc, "outcome_seq")
	delete(doc, "continuation_state")
	delete(doc, "continuation_until")
	delete(doc, frozenProgramField)
	delete(doc, "failure_code")
	delete(doc, "pre_engine_refusal")
	delete(doc, resumePauseHandoffField)
	delete(doc, "error")
	delete(doc, "routing_policy")
	delete(doc, "spent_tool_approvals")
	delete(doc, "unresolved_tool_approval")
	delete(doc, "tool_approval_claim")
	delete(doc, "execution_epoch")
	delete(doc, "birth_id")
	// Removed from the literal half so the computed clause above decides
	// them; left in, the $literal document would overwrite what it preserves.
	delete(doc, "trust")
	delete(doc, "repo_sha_expected")
	delete(doc, "fork_author_subject")
	if park != nil {
		// The retry state is the armings' (retryArmingSet), never the
		// saver's: the persisted one is kept and the park's arming lands on
		// it.
		delete(doc, retryStateField)
	}
	doc["version"] = r.CASVersion + 1
	terminalInc := 0
	switch r.Status {
	case store.RunStatusFinished, store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusCancelled:
		terminalInc = 1
	}
	// $ifNull: an upsert-create has no $status; without the default a
	// brand-new document written directly in a terminal status would
	// count an episode on Mongo and none on FS.
	statusChanged := bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$status", r.Status}}, r.Status}}
	// A birth is the insert-only upsert below: no stored row, version 0. It
	// is not a transition (statusChanged stays false on it, so no episode is
	// counted and no continuation survives), but it owns what the run is
	// born with, as the FS twin's create branch does: the document's own
	// failure code and a fresh execution epoch. Every other computed field
	// already resolves on the empty pre-image to what that branch writes.
	birth := formatPreimage == nil && r.CASVersion == 0
	if birth {
		// A whole-document save that finds no run births one (SaveRun,
		// SaveParkedLaunchRun): the birth policy is read here, before the
		// insert-only upsert, never when the store was constructed.
		if err := store.RequireLegacyBirth(ctx, s); err != nil {
			return err
		}
	}
	bornOrChanged := bson.M{"$or": bson.A{birth, statusChanged}}
	seqBase := bson.M{"$ifNull": bson.A{"$outcome_seq", 0}}
	// The document's own (normalized) failure code lands on a status
	// CHANGE — a transition through SaveRun owns its cause (the
	// publisher rollback re-stamps the prior one this way) — and on a
	// birth: a launch parked on CRED_SLOT_WAIT, a run `iterion migrate
	// to-cloud` copies. On a same-status save the persisted value wins:
	// a stale copy must not erase what a park wrote meanwhile.
	var docCode any = "$$REMOVE"
	if r.FailureCode != "" {
		docCode = bson.M{"$literal": string(r.FailureCode)}
	}
	// The recorder owns its diagnostic across metadata saves of the same
	// publication and status. The incoming field has no authority, including
	// on upsert creation or a fresh-version copy carrying stale metadata.
	keepRefusal := bson.M{"$and": bson.A{
		bson.M{"$eq": bson.A{"$status", string(r.Status)}},
		bson.M{"$eq": bson.A{bson.M{"$ifNull": bson.A{"$queued_at", nil}}, r.QueuedAt}},
		bson.M{"$eq": bson.A{bson.M{"$type": "$pre_engine_refusal"}, "object"}},
	}}
	// Preserve the Run's omitempty contract when no owned refusal supplies
	// the message. Writing an empty string would resurrect a deliberately
	// removed error field during a metadata save.
	var docError any = "$$REMOVE"
	if r.Error != "" {
		docError = bson.M{"$literal": r.Error}
	}
	computed := bson.M{
		// The private bank is carried directly from the live document,
		// never through this ordinary saver or its public Run projection.
		codemodeScratchField:       bson.M{"$ifNull": bson.A{"$" + codemodeScratchField, "$$REMOVE"}},
		"spent_tool_approvals":     bson.M{"$ifNull": bson.A{"$spent_tool_approvals", "$$REMOVE"}},
		"unresolved_tool_approval": bson.M{"$ifNull": bson.A{"$unresolved_tool_approval", "$$REMOVE"}},
		"tool_approval_claim":      bson.M{"$cond": bson.A{bson.M{"$and": bson.A{bson.M{"$eq": bson.A{"$status", store.RunStatusRunning}}, r.Status == store.RunStatusRunning}}, bson.M{"$ifNull": bson.A{"$tool_approval_claim", "$$REMOVE"}}, "$$REMOVE"}},
		"pre_engine_refusal":       bson.M{"$cond": bson.A{keepRefusal, "$pre_engine_refusal", "$$REMOVE"}},
		"error":                    bson.M{"$cond": bson.A{keepRefusal, "$pre_engine_refusal.message", docError}},
		"execution_epoch": executionEpochExpr(bson.M{"$or": bson.A{bornOrChanged,
			bson.M{"$and": bson.A{bson.M{"$eq": bson.A{"$status", string(store.RunStatusQueued)}}, r.Status == store.RunStatusQueued,
				bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$queued_at", nil}}, bson.M{"$literal": r.QueuedAt}}}}},
		}}),
		"outcome_seq":        bson.M{"$cond": bson.A{statusChanged, bson.M{"$add": bson.A{seqBase, terminalInc}}, seqBase}},
		"continuation_state": bson.M{"$cond": bson.A{statusChanged, "$$REMOVE", bson.M{"$ifNull": bson.A{"$continuation_state", "$$REMOVE"}}}},
		// The transit instant is the continuation's: kept and cleared with it.
		"continuation_until": bson.M{"$cond": bson.A{statusChanged, "$$REMOVE", bson.M{"$ifNull": bson.A{"$continuation_until", "$$REMOVE"}}}},
		"failure_code":       bson.M{"$cond": bson.A{bornOrChanged, docCode, bson.M{"$ifNull": bson.A{"$failure_code", "$$REMOVE"}}}},
		// The frozen program is a park's (ParkRunOnCapacity,
		// SetRunFrozenProgram), bound to the attempt it parked: a saver's copy
		// never writes it, and the stored one survives the save whatever the
		// copy carries.
		frozenProgramField: bson.M{"$ifNull": bson.A{"$" + frozenProgramField, "$$REMOVE"}},
		// The launch-frozen contract is IMMUTABLE: once persisted it
		// wins over whatever the saver carries (a stale full-document
		// save, or a binary too old to know the field, must not drop
		// it). The first-write fallback only stays open while the run
		// has not started producing (absent/queued/running status):
		// fixing a contract onto ALREADY-TERMINAL work would decide
		// retroactively — the exact attack the snapshot exists to stop.
		// Trust and its commit pin are WRITE-ONCE, for the same reason and
		// with a stricter rule: a run's answer to "who wrote this code" never
		// legitimately changes, so once persisted it wins over any saver —
		// including a binary too old to know the field, and any stale
		// full-document save. There is no first-write window to reopen: a
		// marker that could be cleared is a marker an attacker only has to
		// race, and every capability this run is denied is read back from it.
		"trust":             writeOnceString("$trust", string(r.Trust)),
		"repo_sha_expected": writeOnceString("$repo_sha_expected", r.RepoSHAExpected),
		// The fork lane's metering subject holds the same contract as the
		// trust it travels with (the FS twin's write-once in SaveRun): a
		// saver carrying the zero value must not un-meter a run whose every
		// later re-entry — a resume, a retry, the runner's second charge —
		// reads the subject back from this document.
		"fork_author_subject": writeOnceString("$fork_author_subject", r.ForkAuthorSubject),
		"routing_policy": bson.M{"$cond": bson.A{
			bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$routing_policy", nil}}, nil}},
			"$routing_policy",
			bson.M{"$cond": bson.A{
				bson.M{"$in": bson.A{bson.M{"$ifNull": bson.A{"$status", string(store.RunStatusQueued)}}, bson.A{store.RunStatusQueued, store.RunStatusRunning}}},
				bson.M{"$literal": r.RoutingPolicy},
				nil,
			}},
		}},
	}
	if r.Status.CarriesResumePauseHandoff() {
		// Only the persisted marker has authority across metadata saves.
		computed[resumePauseHandoffField] = bson.M{"$ifNull": bson.A{"$" + resumePauseHandoffField, "$$REMOVE"}}
	}
	if park != nil {
		computed[retryStateField] = bson.M{"$ifNull": bson.A{"$" + retryStateField, "$$REMOVE"}}
	}
	// $literal shields the document from aggregation-expression
	// evaluation: without it, any string VALUE starting with "$" is
	// parsed as a field path (silently dropped or substituted by
	// another field's value) and any map key containing "." rejects
	// the write — an agent output like "$ ./gradlew build" or an input
	// keyed "config.path" is enough. The computed fields stay outside
	// the literal: they must resolve $status/$outcome_seq against the
	// stored pre-image.
	pipeline := mongo.Pipeline{
		{{Key: "$replaceWith", Value: bson.M{"$mergeObjects": bson.A{computed, bson.M{"$literal": doc}}}}},
	}
	if park != nil {
		// The park's arming reads the replaced document — its stamp is this
		// launch's — in the same write. The park states its code itself: the
		// computed failure_code above keeps a create's code only on a status
		// change, and a parked launch is born failed_resumable.
		armed := retryArmingSet(park.RetryAfter, time.Time{}, park.Reason, string(park.Code), park.Charge, r.UpdatedAt)
		armed["failure_code"] = bson.M{"$literal": string(park.Code)}
		pipeline = append(pipeline, bson.D{{Key: "$set", Value: armed}})
	}
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": r.ID}))
	f, err := store.NormalizeValueFormat(r.FormatVersion)
	if err != nil {
		return err
	}
	filter["$and"] = bson.A{valueFormatPredicate(f)}
	if r.CASVersion == 0 {
		filter["$or"] = bson.A{bson.M{"version": 0}, bson.M{"version": bson.M{"$exists": false}}}
	} else {
		filter["version"] = r.CASVersion
	}
	// The same preimage/version CAS owns birth identity preservation. Do not
	// backfill a historical absence, or accept an incoming caller identity.
	birthID := ""
	if birth {
		birthID = store.NewRunBirthID()
		computed["birth_id"] = bson.M{"$literal": birthID}
	} else if formatPreimage != nil {
		birthID = formatPreimage.BirthID
		computed["birth_id"] = bson.M{"$ifNull": bson.A{"$birth_id", "$$REMOVE"}}
		if birthID == "" {
			filter["birth_id"] = bson.M{"$in": bson.A{"", nil}}
		} else {
			filter["birth_id"] = birthID
		}
	}
	if birth {
		// The equality seeds the upsert's _id; the contradictory existence clause
		// makes this branch insert-only. A raced-in incumbent yields DuplicateKey.
		filter = notDeleted(withTenantFilter(ctx, bson.M{"_id": r.ID, "$and": bson.A{bson.M{"_id": bson.M{"$exists": false}}}}))
	}
	result, err := s.runs.UpdateOne(ctx, filter, pipeline, options.UpdateOne().SetUpsert(birth))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			if derr := s.guardNotDeleted(ctx, r.ID); derr != nil {
				return derr
			}
			return fmt.Errorf("store/mongo: run %s: %w", r.ID, errors.Join(store.ErrRunConflict, (runMetadataFormat{original: store.RunValueFormat{RunID: r.ID, Format: f}}).checkMiss(ctx, s)))
		}
		return fmt.Errorf("store/mongo: replace run %s: %w", r.ID, err)
	}
	if result.MatchedCount == 0 && result.UpsertedCount == 0 {
		if derr := s.guardNotDeleted(ctx, r.ID); derr != nil {
			return derr
		}
		return fmt.Errorf("store/mongo: run %s: %w", r.ID, errors.Join(store.ErrRunConflict, (runMetadataFormat{original: store.RunValueFormat{RunID: r.ID, Format: f}}).checkMiss(ctx, s)))
	}
	r.CASVersion++
	r.BirthID = birthID
	return nil
}

// PatchRunBudgetOverrides atomically replaces only the raw resume replay
// source, preserving concurrent status/checkpoint fields on the run document.
func (s *Store) PatchRunBudgetOverrides(ctx context.Context, runID string, overrides *store.RunBudgetOverrides) error {
	update := bson.M{
		"$set": bson.M{
			"budget_overrides": overrides,
			"updated_at":       time.Now().UTC(),
		},
		"$inc": bson.M{"version": 1},
	}
	res, err := s.updateRunMetadata(ctx, runID, notDeleted(withTenantFilter(ctx, bson.M{"_id": runID})), update)
	if err != nil {
		return fmt.Errorf("store/mongo: patch run budget overrides %s: %w", runID, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store/mongo: patch run budget overrides %s: %w", runID, store.ErrRunNotFound)
	}
	return nil
}

// AddWatchedIssues merges issueIDs into the run's watched_issue_ids set
// ($addToSet is atomic and dedups) and returns the resulting set.
func (s *Store) AddWatchedIssues(ctx context.Context, runID string, issueIDs []string) ([]string, error) {
	clean := make([]string, 0, len(issueIDs))
	for _, id := range issueIDs {
		if id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return s.watchedIssues(ctx, runID)
	}
	update := bson.M{
		"$addToSet": bson.M{"watched_issue_ids": bson.M{"$each": clean}},
		"$set":      bson.M{"updated_at": time.Now().UTC()},
		"$inc":      bson.M{"version": 1},
	}
	return s.updateWatched(ctx, runID, update)
}

// RemoveWatchedIssues drops issueIDs from the run's watched_issue_ids
// set ($pull) and returns the resulting set.
func (s *Store) RemoveWatchedIssues(ctx context.Context, runID string, issueIDs []string) ([]string, error) {
	if len(issueIDs) == 0 {
		return s.watchedIssues(ctx, runID)
	}
	update := bson.M{
		"$pull": bson.M{"watched_issue_ids": bson.M{"$in": issueIDs}},
		"$set":  bson.M{"updated_at": time.Now().UTC()},
		"$inc":  bson.M{"version": 1},
	}
	return s.updateWatched(ctx, runID, update)
}

// SetSubbotChild records childRunID under key in the parent run's
// subbot_children map. Per-key $set is atomic in Mongo, so concurrent
// fan-out branches writing distinct keys don't conflict. No-op when key
// is empty. key must be a Mongo-safe field name (no '.'/'$') — the engine
// sanitizes it at construction.
func (s *Store) SetSubbotChild(ctx context.Context, parentRunID, key, childRunID string) error {
	if key == "" {
		return nil
	}
	update := bson.M{
		"$set": bson.M{"subbot_children." + key: childRunID, "updated_at": time.Now().UTC()},
		"$inc": bson.M{"version": 1},
	}
	return s.updateSubbotChildren(ctx, parentRunID, update)
}

// ClearSubbotChild removes key from the parent run's subbot_children map.
// No-op when key is empty.
func (s *Store) ClearSubbotChild(ctx context.Context, parentRunID, key string) error {
	if key == "" {
		return nil
	}
	update := bson.M{
		"$unset": bson.M{"subbot_children." + key: ""},
		"$set":   bson.M{"updated_at": time.Now().UTC()},
		"$inc":   bson.M{"version": 1},
	}
	return s.updateSubbotChildren(ctx, parentRunID, update)
}

func (s *Store) updateSubbotChildren(ctx context.Context, runID string, update bson.M) error {
	res, err := s.updateRunMetadata(ctx, runID, withTenantFilter(ctx, bson.M{"_id": runID}), versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: update subbot children %s: %w", runID, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store/mongo: run %s not found", runID)
	}
	return nil
}

func (s *Store) updateWatched(ctx context.Context, runID string, update bson.M) ([]string, error) {
	var doc struct {
		Watched []string `bson:"watched_issue_ids"`
	}
	opts := options.FindOneAndUpdate().
		SetReturnDocument(options.After).
		SetProjection(bson.M{"watched_issue_ids": 1})
	metadataResult, err := s.findOneAndUpdateRunMetadata(ctx, runID, withTenantFilter(ctx, bson.M{"_id": runID}), versionRunUpdate(update), opts)
	if err == nil {
		err = metadataResult.Decode(&doc)
	}
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("store/mongo: run %s not found", runID)
		}
		return nil, fmt.Errorf("store/mongo: update watched issues %s: %w", runID, err)
	}
	return doc.Watched, nil
}

func (s *Store) watchedIssues(ctx context.Context, runID string) ([]string, error) {
	var doc struct {
		Watched []string `bson:"watched_issue_ids"`
	}
	err := s.runs.FindOne(
		ctx,
		withTenantFilter(ctx, bson.M{"_id": runID}),
		options.FindOne().SetProjection(bson.M{"watched_issue_ids": 1}),
	).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("store/mongo: run %s not found", runID)
		}
		return nil, fmt.Errorf("store/mongo: load watched issues %s: %w", runID, err)
	}
	return doc.Watched, nil
}

// ListRuns returns every run id sorted by created_at ascending. Tenant scope
// is enforced when ctx carries a tenant_id.
//
// Its cost follows the collection, not the answer: the tombstone predicate
// matches no index, so the read walks every run document — unscoped, through
// created_id_desc backwards, which hands the order back without an in-memory
// sort. That is why no periodic worker may call it (store.RunStore.ListRuns,
// #2636) — a sweep asks an indexed question instead (listRunIDsBy) — and why
// the run listings ask ObserveRunWindow, which answers a page with one
// bounded read.
func (s *Store) ListRuns(ctx context.Context) ([]string, error) {
	cur, err := s.runs.Find(
		ctx,
		notDeleted(withTenantFilter(ctx, bson.M{})),
		options.Find().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "created_at", Value: 1}}),
	)
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list runs: %w", err)
	}
	defer cur.Close(ctx)

	ids := []string{}
	for cur.Next(ctx) {
		var doc struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, fmt.Errorf("store/mongo: decode run id: %w", err)
		}
		ids = append(ids, doc.ID)
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: cursor: %w", err)
	}
	return ids, nil
}

// ListRunsBySourceIssue returns the ids of runs whose source.issue_id
// equals issueID (the card←run reverse edge), sorted by created_at
// ascending. Indexed by (tenant_id, source.issue_id, created_at); tenant
// scope is enforced when ctx carries a tenant_id. Refs #125 (T4b).
func (s *Store) ListRunsBySourceIssue(ctx context.Context, issueID string) ([]string, error) {
	if issueID == "" {
		return []string{}, nil
	}
	return s.listRunIDsBy(ctx, bson.M{"source.issue_id": issueID}, "list runs by source issue")
}

// ListRunsBySchedule returns the ids of runs whose source.schedule_id
// equals scheduleID (the schedule←run reverse edge used by the
// pkg/schedgate overlap gate), sorted by created_at ascending. Indexed
// by (tenant_id, source.schedule_id, created_at); tenant scope is
// enforced when ctx carries a tenant_id.
func (s *Store) ListRunsBySchedule(ctx context.Context, scheduleID string) ([]string, error) {
	if scheduleID == "" {
		return []string{}, nil
	}
	return s.listRunIDsBy(ctx, bson.M{"source.schedule_id": scheduleID}, "list runs by schedule")
}

// ListChildRuns returns the ids of runs whose parent_run_id equals
// parentRunID (a run's shard/child subtree), sorted by created_at
// ascending. Indexed by (tenant_id, parent_run_id, created_at); tenant
// scope is enforced when ctx carries a tenant_id. Refs #125 (T4b).
func (s *Store) ListChildRuns(ctx context.Context, parentRunID string) ([]string, error) {
	if parentRunID == "" {
		return []string{}, nil
	}
	return s.listRunIDsBy(ctx, bson.M{"parent_run_id": parentRunID}, "list child runs")
}

// deliverableWatchersFilter is the predicate ListDeliverableWatchers sends.
// watchers_status_created (EnsureSchema) serves it: a partial index over the
// runs that watch a card, keyed (status, created_at) so the status `$in`
// becomes one bound per live status merged in created_at order — the scan
// reads the live watchers alone, never every live run
// (runs_deliverable_watchers_plan_test.go reads that plan off a real mongod,
// over a population shaped like production).
//
// Two choices in it: the list's FIRST element rather than the field — a
// RemoveWatchedIssues is a $pull, which leaves an EMPTY array behind, and
// `$exists` on the field would keep every run that ever watched a card in
// the answer for good; and the deliverable statuses — WatchedIssueIDs is
// never cleared when a run ends, so without the status the answer would
// grow with history (every assistant that ever watched), not with the live
// watchers both consumers keep.
func deliverableWatchersFilter() bson.M {
	return bson.M{
		"watched_issue_ids.0": bson.M{"$exists": true},
		"status":              bson.M{"$in": store.WatchDeliverableStatuses()},
	}
}

// ListDeliverableWatchers returns the ids of runs carrying at least one
// watched card and in a status a notification can be delivered to
// (store.WatchDeliverableStatuses), sorted by created_at ascending. Served
// by watchers_status_created (see deliverableWatchersFilter), so the answer
// costs the live watchers, never the live runs nor the collection. Tenant
// scope is enforced when ctx carries a tenant_id. Refs #2636.
func (s *Store) ListDeliverableWatchers(ctx context.Context) ([]string, error) {
	return s.listRunIDsBy(ctx, deliverableWatchersFilter(), "list deliverable watchers")
}

// listRunIDsBy runs an indexed Find over the runs collection with the
// given (tenant-wrapped) filter, projecting _id and sorting by
// created_at ascending. Shared by the reverse-tree queries.
func (s *Store) listRunIDsBy(ctx context.Context, filter bson.M, what string) ([]string, error) {
	return s.findRunIDs(ctx, filter,
		options.Find().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "created_at", Value: 1}}), what)
}

// ListRunIDsForPurge returns the ids of the live (not deleted) runs of the
// tenant the context carries, in no particular order — the org purge's
// question (pkg/cloud/orgsweep), asked once per team of an org past its
// grace. Unsorted and projected on _id, its tenant_id equality is served by
// the tenant-prefixed run indexes rather than ListRuns' scan and in-memory
// sort. A context without a tenant is refused: the unscoped answer would hand
// every run of every tenant to a delete loop.
func (s *Store) ListRunIDsForPurge(ctx context.Context) ([]string, error) {
	if _, ok := store.TenantFromContext(ctx); !ok {
		return nil, fmt.Errorf("store/mongo: list runs for purge: no tenant in the context — refused, the answer feeds a delete loop")
	}
	return s.findRunIDs(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1}), "list runs for purge")
}

// findRunIDs runs a Find over the runs collection with the given
// (tenant-wrapped, tombstones excluded) filter and returns the ids.
func (s *Store) findRunIDs(ctx context.Context, filter bson.M, opts *options.FindOptionsBuilder, what string) ([]string, error) {
	cur, err := s.runs.Find(ctx, notDeleted(withTenantFilter(ctx, filter)), opts)
	if err != nil {
		return nil, fmt.Errorf("store/mongo: %s: %w", what, err)
	}
	defer cur.Close(ctx)

	ids := []string{}
	for cur.Next(ctx) {
		var doc struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, fmt.Errorf("store/mongo: decode run id: %w", err)
		}
		ids = append(ids, doc.ID)
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: cursor: %w", err)
	}
	return ids, nil
}

// StaleRunRef identifies one run the orphan sweeper should examine:
// id + tenant (the sweeper re-stamps per-run tenant ctx for the CAS
// status flip).
type StaleRunRef struct {
	ID       string `bson:"_id"`
	TenantID string `bson:"tenant_id"`
	Status   string `bson:"status"`
}

// ListStaleActiveRuns returns queued/running runs whose last update
// precedes `before` — orphan candidates (runner crashed pre-status-
// write, message purged, MaxDeliver exhausted without the DLQ
// bridge). Platform-level scan: callers pass a WithoutTenantFilter
// ctx; the per-run tenant comes back on the ref.
func (s *Store) ListStaleActiveRuns(ctx context.Context, statuses []store.RunStatus, before time.Time, limit int) ([]StaleRunRef, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	in := make([]string, 0, len(statuses))
	for _, st := range statuses {
		in = append(in, string(st))
	}
	cur, err := s.runs.Find(ctx,
		withTenantFilter(ctx, bson.M{
			"status":     bson.M{"$in": in},
			"updated_at": bson.M{"$lt": before},
		}),
		options.Find().
			SetProjection(bson.M{"_id": 1, "tenant_id": 1, "status": 1}).
			SetSort(bson.M{"updated_at": 1}).
			SetLimit(int64(limit)))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list stale runs: %w", err)
	}
	defer cur.Close(ctx)
	var out []StaleRunRef
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("store/mongo: decode stale runs: %w", err)
	}
	return out, nil
}

// NotifiableRunRef is one row of ListNotifiableRuns: run id + the fields
// the usernotify sweep needs to derive the notification episode key
// (status + pending interaction + updated_at) and to keyset-paginate,
// without loading the run.
type NotifiableRunRef struct {
	ID         string    `bson:"_id"`
	Status     string    `bson:"status"`
	UpdatedAt  time.Time `bson:"updated_at"`
	Checkpoint struct {
		InteractionID string `bson:"interaction_id"`
	} `bson:"checkpoint"`
	// RetryState carries the three fields store.UsageParkWall reads, so the
	// sweep can derive a usage park's wall-keyed episode without loading the
	// run — the whole point of this projection.
	RetryState *store.RunRetryState `bson:"retry_state"`
}

// UsageParkWall is the provider wall this row is parked on, zero when it is
// not parked on one.
func (r NotifiableRunRef) UsageParkWall() time.Time {
	return store.UsageParkWall(store.RunStatus(r.Status), r.RetryState)
}

// ListNotifiableRuns returns one page of the runs the usernotify
// reconciliation sweep should (re-)examine: every run currently paused on
// a human interaction (no time bound — it is still waiting, however old),
// plus runs that reached a terminal status since `since`; restricted to
// updated_at < `before` when non-zero (the sweep's keyset cursor, so a
// backlog beyond one page cannot starve the oldest rows). Platform-level
// scan: callers pass a WithoutTenantFilter ctx. The sent-notifications
// claim makes replays idempotent, so over-listing is cheap and
// under-listing is the only real failure.
func (s *Store) ListNotifiableRuns(ctx context.Context, since, before time.Time, limit int) ([]NotifiableRunRef, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	terminal := []string{
		string(store.RunStatusFinished),
		string(store.RunStatusFailed),
		string(store.RunStatusFailedResumable),
		string(store.RunStatusCancelled),
	}
	filter := bson.M{"$or": []bson.M{
		{"status": string(store.RunStatusPausedWaitingHuman)},
		{"status": bson.M{"$in": terminal}, "updated_at": bson.M{"$gte": since}},
	}}
	if !before.IsZero() {
		filter = bson.M{"$and": []bson.M{
			{"updated_at": bson.M{"$lt": before}},
			filter,
		}}
	}
	cur, err := s.runs.Find(ctx,
		withTenantFilter(ctx, filter),
		options.Find().
			SetProjection(bson.M{
				"_id": 1, "status": 1, "updated_at": 1, "checkpoint.interaction_id": 1,
				retryPath("retry_after"): 1, retryPath("reason"): 1, retryPath("wall"): 1,
			}).
			SetSort(bson.M{"updated_at": -1}).
			SetLimit(int64(limit)))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list notifiable runs: %w", err)
	}
	defer cur.Close(ctx)
	var out []NotifiableRunRef
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("store/mongo: decode notifiable runs: %w", err)
	}
	return out, nil
}

// CountActiveRunsByTenant counts the org's queued + running runs.
// Consumed by the server's launch gate (per-org concurrency cap) with
// an explicit tenant — deliberately NOT the ctx-derived tenant filter,
// because the gate evaluates a specific org and the parameter makes
// the scope auditable.
func (s *Store) CountActiveRunsByTenant(ctx context.Context, tenantID string) (int, error) {
	n, err := s.runs.CountDocuments(ctx, bson.M{
		"tenant_id": tenantID,
		"status":    bson.M{"$in": []string{string(store.RunStatusQueued), string(store.RunStatusRunning)}},
	})
	if err != nil {
		return 0, fmt.Errorf("store/mongo: count active runs: %w", err)
	}
	return int(n), nil
}

// UpdateRunStatus mutates only the status / error / timestamps and
// bumps the CAS counter. Resume paths clear the FinishedAt sentinel
// (plan parity with FilesystemRunStore.UpdateRunStatus).
// PatchRunSteering persists the live-steering state (loop grants +
// absolute budget raises) with a partial $set, tenant-scoped. Partial:
// nil inputs leave the stored field untouched.
// SetRunCredStamp writes a credential resolution's stamp on the run
// document (see store.RunStore). Tenant-scoped like every other targeted
// patch: the caller stamps a run it just persisted. Granular $set/$unset
// so a status transition racing this write is never disturbed.
func (s *Store) SetRunCredStamp(ctx context.Context, id string, stamp store.RunCredStamp) error {
	set := bson.M{
		"cred_fingerprints": stamp.Fingerprints,
		"credential_tiers":  stamp.Tiers,
		"updated_at":        time.Now().UTC(),
	}
	// A re-stamp is a fresh attempt: the previous one's model-idle marker
	// is cleared.
	unset := bson.M{"llm_idle_since": ""}
	// No subject is an absent key, the shape a launch writes for a run that
	// seals no gateway key: a stored empty list and an absent key mean the
	// same thing to the holder filter (spendsCredentialFilter).
	if len(stamp.CapacitySubjects) > 0 {
		set["capacity_subjects"] = stamp.CapacitySubjects
	} else {
		unset["capacity_subjects"] = ""
	}
	// The marker of the two lists written above (store.Run.CapacityStampedFor),
	// computed where Apply computes it.
	if marker := stamp.CapacityStampedFor(); marker != "" {
		set["capacity_stamped_for"] = marker
	} else {
		unset["capacity_stamped_for"] = ""
	}
	if stamp.SkippedReopensAt != nil {
		set["skipped_cred_reopens_at"] = stamp.SkippedReopensAt.UTC()
	} else {
		unset["skipped_cred_reopens_at"] = ""
	}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(bson.M{"$set": set, "$unset": unset}))
	if err != nil {
		return fmt.Errorf("store/mongo: set run cred stamp: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// SetRunRecordedSource stamps the executed source and the hash of that same
// compile in ONE granular write (see store.RunStore). Tenant-scoped like
// every other targeted patch, so a status transition racing it is never
// disturbed.
//
// $unset rather than $set "" for an empty value: the fields are omitempty, so
// a stored empty and an absent key already mean the same thing, and unsetting
// keeps the document in the shape a launch writes.
//
// All THREE keys are written every call, empty included. The caller states a
// whole triple, and skipping the empty hash left the previous revision's hash
// beside a restored older source — the mismatched pair this write exists to
// prevent — whenever a rollback put back a document that predates hashes.
func (s *Store) SetRunRecordedSource(ctx context.Context, id, src string, files []store.WorkflowSourceFile, hash string) error {
	set := bson.M{"updated_at": time.Now().UTC()}
	unset := bson.M{}
	if src != "" {
		set["workflow_source"] = src
	} else {
		unset["workflow_source"] = ""
	}
	if len(files) > 0 {
		set["workflow_sources"] = files
	} else {
		unset["workflow_sources"] = ""
	}
	if hash != "" {
		set["workflow_hash"] = hash
	} else {
		unset["workflow_hash"] = ""
	}
	update := bson.M{"$set": set}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: set run recorded source: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// SetRunLLMIdle toggles the model-idle marker (see store.RunStore).
// Granular $set/$unset, tenant-scoped like the other targeted patches.
func (s *Store) SetRunLLMIdle(ctx context.Context, id string, idleSince *time.Time) error {
	update := bson.M{"$set": bson.M{"updated_at": time.Now().UTC()}}
	if idleSince != nil {
		update["$set"].(bson.M)["llm_idle_since"] = idleSince.UTC()
	} else {
		update["$unset"] = bson.M{"llm_idle_since": ""}
	}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: set run llm idle: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// SetRunBudgetOverrides persists the operator's launch-time budget ask
// (see store.RunStore). Granular $set (with $unset for nil) so the CAS
// status transition SubmitResume just applied stays intact.
func (s *Store) SetRunBudgetOverrides(ctx context.Context, id string, o *store.RunBudgetOverrides) error {
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
	update := bson.M{"$set": bson.M{"updated_at": time.Now().UTC()}}
	if o == nil {
		update["$unset"] = bson.M{"budget_overrides": ""}
	} else {
		update["$set"].(bson.M)["budget_overrides"] = o
	}
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: set run budget overrides: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// SetRunnerVersion records the build that executed the run (see
// store.RunStore). Granular $set, like the budget setters, so a terminal
// write or a cancel that landed since the runner loaded its copy stays
// intact.
func (s *Store) SetRunnerVersion(ctx context.Context, id, version string) error {
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
	update := bson.M{"$set": bson.M{"runner_version": version, "updated_at": time.Now().UTC()}}
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: set runner version: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// SetRunBudgetSnapshot persists the effective caps (see store.RunStore).
// Granular $set (with $unset for nil), like SetRunBudgetOverrides, so the
// status transition a resume just applied stays intact.
func (s *Store) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
	update := bson.M{"$set": bson.M{"updated_at": time.Now().UTC()}}
	if b == nil {
		update["$unset"] = bson.M{"budget": ""}
	} else {
		update["$set"].(bson.M)["budget"] = b
	}
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(update))
	if err != nil {
		return fmt.Errorf("store/mongo: set run budget snapshot: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// CountAliveRunsWithCredFingerprint counts the runs that hold fingerprint —
// a credential's, or a capacity subject — now: queued, running or in their
// redelivery transit, model-idle or not (see store.RunStore): the query form
// of store.Run.SpendsCredential. Deliberately NO tenant filter — a platform
// key and a shared gateway serve every tenant on one ceiling.
func (s *Store) CountAliveRunsWithCredFingerprint(ctx context.Context, fingerprint, excludeRunID string) (int, error) {
	if fingerprint == "" {
		return 0, nil
	}
	n, err := s.runs.CountDocuments(ctx, spendsCredentialFilter(fingerprint, excludeRunID, time.Now()))
	if err != nil {
		return 0, fmt.Errorf("store/mongo: count runs by cred fingerprint: %w", err)
	}
	return int(n), nil
}

// holdsCapacityBranches is the query form of store.Run.HoldsCapacity at now,
// one branch per arm: a status that holds (store.RunStatus.HoldsCredentialSlot,
// derived from store.AllRunStatuses, never spelled here), and the redelivery
// transit whose instant is still ahead (store.Run.InCapacityTransit). Read by
// every filter that mirrors the holder predicate (spendsCredentialFilter,
// ListAliveRunsForCapacity), so they move together. The transit branch names
// the partial filter of the capacity_transit index, which serves it.
func holdsCapacityBranches(now time.Time) []bson.M {
	holding := make([]string, 0, 2)
	for _, st := range store.AllRunStatuses {
		if st.HoldsCredentialSlot() {
			holding = append(holding, string(st))
		}
	}
	return []bson.M{
		{"status": bson.M{"$in": holding}},
		{
			"status":             string(store.RunStatusFailedResumable),
			"continuation_state": string(store.ContinuationRedeliveryPending),
			"continuation_until": bson.M{"$gt": now.UTC()},
		},
	}
}

// rootedHolderFilter is the top-level $or of every holder branch crossed with
// every alternative clause, each branch carrying the common clauses itself:
// a rooted $or, which the planner serves branch by branch, each from its own
// index — nested under a conjunction, the transit branch falls back to the
// status index or a scan.
func rootedHolderFilter(alternatives []bson.M, now time.Time, common bson.M) bson.M {
	var branches bson.A
	for _, alt := range alternatives {
		for _, holder := range holdsCapacityBranches(now) {
			branch := bson.M{}
			for k, v := range common {
				branch[k] = v
			}
			for k, v := range alt {
				branch[k] = v
			}
			for k, v := range holder {
				branch[k] = v
			}
			branches = append(branches, branch)
		}
	}
	return bson.M{"$or": branches}
}

// spendsCredentialFilter selects the runs that spend the credential with this
// fingerprint, or the capacity subject of that name, at now, excludeRunID
// aside: the query form of store.Run.SpendsCredential, read by the alive-run
// count and, narrowed (credSlotAdoptableFilter), by the slot ledger's
// adoption. Four branches: the predicate's two stamps (the namespaces are
// disjoint, so a value matches one at most) by its two holder arms. No tenant
// filter — a platform key and a shared gateway serve every tenant on one cap.
func spendsCredentialFilter(fingerprint, excludeRunID string, now time.Time) bson.M {
	return spendsCredentialFilterWith(fingerprint, excludeRunID, now, nil)
}

// spendsCredentialFilterWith is spendsCredentialFilter with extra clauses
// every branch carries.
func spendsCredentialFilterWith(fingerprint, excludeRunID string, now time.Time, extra bson.M) bson.M {
	common := notDeleted(bson.M{})
	if excludeRunID != "" {
		common["_id"] = bson.M{"$ne": excludeRunID}
	}
	for k, v := range extra {
		common[k] = v
	}
	return rootedHolderFilter([]bson.M{
		{"cred_fingerprints": fingerprint},
		{"capacity_subjects": fingerprint},
	}, now, common)
}

func (s *Store) PatchRunSteering(ctx context.Context, id string, loopOverrides map[string]int, budgetRaises *store.RunBudgetRaises) error {
	set := bson.M{"updated_at": time.Now().UTC()}
	if loopOverrides != nil {
		set["loop_overrides"] = loopOverrides
	}
	if budgetRaises != nil {
		set["budget_raises"] = budgetRaises
	}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(bson.M{"$set": set}))
	if err != nil {
		return fmt.Errorf("store/mongo: patch run steering: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// PatchRunPermissionGrants persists the permission-gate allow rules the
// operator earned, tenant-scoped. Replaces the stored slice wholesale;
// a nil slice is a no-op patch.
func (s *Store) PatchRunPermissionGrants(ctx context.Context, id string, grants map[string][]string) error {
	if grants == nil {
		return nil
	}
	set := bson.M{"updated_at": time.Now().UTC(), "permission_grants": grants}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(bson.M{"$set": set}))
	if err != nil {
		return fmt.Errorf("store/mongo: patch run permission grants: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// RecordNodeServed persists the last (backend, model) that served
// nodeID with a per-key $set, so concurrent nodes writing distinct
// keys do not clobber each other. Empty nodeID is a no-op.
// The display patch also advances the document version: a later full
// replacement must not erase it, even though it leaves status unchanged.
func (s *Store) RecordNodeServed(ctx context.Context, id, nodeID string, served store.NodeServed) error {
	if nodeID == "" {
		return nil
	}
	set := bson.M{
		"updated_at":             time.Now().UTC(),
		"nodes_served." + nodeID: served,
	}
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), versionRunUpdate(bson.M{
		"$set": set,
	}))
	if err != nil {
		return fmt.Errorf("store/mongo: record node served: %w", err)
	}
	if res.MatchedCount == 0 {
		return store.ErrRunNotFound
	}
	return nil
}

// statusTransitionSet builds the single $set-stage document of a
// status-transition PIPELINE update — the Mongo twin of the FS store's
// applyStatusTransitionOutcome, and the one choke point every status
// writer goes through (a writer that hand-rolls its update WILL
// drift). A pipeline, not a plain $set/$unset pair, because two of the
// disciplines are conditional on the CURRENT document:
//   - outcome_seq increments only on a TRANSITION into a terminal
//     status ($cond on "$status"): a same-status rewrite (a drain's
//     markInterrupted, a repeated flip, the publisher's rollback) must
//     not invent an episode;
//   - continuation_state is preserved on a same-status rewrite unless
//     the writer states one (an untyped rewrite of an already-parked
//     run must not erase a live retry_armed), and cleared on a genuine
//     state change without a statement. continuation_until follows it:
//     written with a stated redelivery_pending that carries one, removed
//     by any other statement.
//
// Free-text values ride under $literal — in a pipeline stage a string
// value is an EXPRESSION, and an operator-supplied error message
// containing "$status" must be stored as data, not evaluated.
func statusTransitionSet(status store.RunStatus, runErr string, meta store.RunOutcomeMeta, now time.Time) bson.M {
	terminal := status.IsFinalSuccess() || status.IsFinalFailure() || status.IsTerminalResumable()
	statusChanged := bson.M{"$ne": bson.A{"$status", string(status)}}
	set := bson.M{
		"status":     bson.M{"$literal": string(status)},
		"updated_at": now,
		"version":    bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$version", 0}}, 1}},
	}
	if status.IsQueued() || status == store.RunStatusRunning || status.IsFinalSuccess() || status.IsFinalFailure() {
		set["pre_engine_refusal"] = "$$REMOVE"
	} else {
		clearRefusal := bson.A{statusChanged}
		if runErr != "" {
			clearRefusal = append(clearRefusal, bson.M{"$ne": bson.A{"$pre_engine_refusal.message", bson.M{"$literal": runErr}}})
		}
		if meta.Code != "" {
			clearRefusal = append(clearRefusal, bson.M{"$ne": bson.A{"$pre_engine_refusal.code", bson.M{"$literal": string(meta.Code)}}})
		}
		set["pre_engine_refusal"] = bson.M{"$cond": bson.A{bson.M{"$or": clearRefusal}, "$$REMOVE", bson.M{"$ifNull": bson.A{"$pre_engine_refusal", "$$REMOVE"}}}}
	}
	set["execution_epoch"] = executionEpochExpr(bson.M{"$or": bson.A{statusChanged, status == store.RunStatusQueued}})
	// A transition ends a warm hold (ADR-183); a same-status rewrite keeps it.
	set["warm_hold"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE", bson.M{"$ifNull": bson.A{"$warm_hold", "$$REMOVE"}}}}
	if status == store.RunStatusRunning {
		set["tool_approval_claim"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE", bson.M{"$ifNull": bson.A{"$tool_approval_claim", "$$REMOVE"}}}}
		set["await_answers_waits"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE", bson.M{"$ifNull": bson.A{"$await_answers_waits", "$$REMOVE"}}}}
	} else {
		set["tool_approval_claim"] = "$$REMOVE"
		set["await_answers_waits"] = "$$REMOVE"
	}
	// The error message: a transition always states its own (empty
	// included); a same-status rewrite that states nothing keeps the
	// transition's message — the runner's continuation promote must not
	// blank the engine's failure text.
	if runErr != "" {
		set["error"] = bson.M{"$literal": runErr}
	} else {
		set["error"] = bson.M{"$cond": bson.A{statusChanged, "", bson.M{"$ifNull": bson.A{"$error", ""}}}}
	}
	// The FailureCode discipline: set on a failure status, removed by
	// every transition to a non-failure one — $$REMOVE, not "", keeps
	// the persisted shape identical to the FS twin's omitempty JSON
	// (including an UNKNOWN empty code on a failure status). An untyped
	// SAME-STATUS rewrite preserves the cause the transition wrote
	// (adversarial gate F1's second half: a drain-style rewrite must
	// not erase the typed cause).
	switch {
	case status.CarriesFailureCode() && meta.Code != "":
		set["failure_code"] = bson.M{"$literal": string(meta.Code)}
	case status.CarriesFailureCode():
		set["failure_code"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE",
			bson.M{"$ifNull": bson.A{"$failure_code", "$$REMOVE"}}}}
	default:
		set["failure_code"] = "$$REMOVE"
	}
	// The end reason follows the same discipline, on the same statuses.
	switch {
	case status.CarriesFailureCode() && meta.EndReason != "":
		set["end_reason"] = bson.M{"$literal": string(meta.EndReason)}
	case status.CarriesFailureCode():
		set["end_reason"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE",
			bson.M{"$ifNull": bson.A{"$end_reason", "$$REMOVE"}}}}
	default:
		set["end_reason"] = "$$REMOVE"
	}
	// The pause pointer is a consumable (store.CarriesPausePointer):
	// strip it off the SURVIVING checkpoint via $unsetField, guarded on
	// the checkpoint being a document (a dotted write on a null parent
	// would materialize an empty object; an absent field evaluates to
	// missing and stays absent).
	if !status.CarriesPausePointer() {
		set["checkpoint"] = bson.M{"$cond": bson.A{
			bson.M{"$eq": bson.A{bson.M{"$type": "$checkpoint"}, "object"}},
			bson.M{"$unsetField": bson.M{"field": "interaction_questions",
				"input": bson.M{"$unsetField": bson.M{"field": "interaction_id", "input": "$checkpoint"}}}},
			"$checkpoint",
		}}
	}
	switch {
	case terminal:
		set["finished_at"] = now
	case status == store.RunStatusQueued:
		// Every queue publication is a distinct attempt (rejected by
		// identity, not merely by the shared `queued` status) — the marker
		// never lands at or before the attempt it replaces.
		set["queued_at"] = queuedAtMarkerExpr(now)
		set["finished_at"] = "$$REMOVE"
	case status == store.RunStatusRunning:
		// Resume must clear FinishedAt or the elapsed-time ticker
		// freezes mid-run; a running run carries no failure message.
		set["error"] = bson.M{"$literal": ""}
		set["resume_requires_explicit"] = "$$REMOVE"
		set["finished_at"] = "$$REMOVE"
	case status == store.RunStatusPausedWaitingHuman:
		// A generic UpdateRunStatus crossing from a previously-terminal
		// state into paused must clear finished_at too.
		set["finished_at"] = "$$REMOVE"
	}
	if !status.CarriesResumePauseHandoff() {
		set[resumePauseHandoffField] = "$$REMOVE"
	}
	if terminal {
		seqBase := bson.M{"$ifNull": bson.A{"$outcome_seq", 0}}
		set["outcome_seq"] = bson.M{"$cond": bson.A{statusChanged,
			bson.M{"$add": bson.A{seqBase, 1}}, seqBase}}
	}
	switch {
	case meta.Continuation == store.ContinuationRedeliveryPending && !meta.ContinuationUntil.IsZero():
		set["continuation_state"] = bson.M{"$literal": string(meta.Continuation)}
		set["continuation_until"] = store.TransitInstant(meta.ContinuationUntil)
	case meta.Continuation != "":
		set["continuation_state"] = bson.M{"$literal": string(meta.Continuation)}
		set["continuation_until"] = "$$REMOVE"
	default:
		set["continuation_state"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE",
			bson.M{"$ifNull": bson.A{"$continuation_state", "$$REMOVE"}}}}
		set["continuation_until"] = bson.M{"$cond": bson.A{statusChanged, "$$REMOVE",
			bson.M{"$ifNull": bson.A{"$continuation_until", "$$REMOVE"}}}}
	}
	// A `final` continuation says nobody on the platform owns the run's
	// future; an armed retry says the sweeper does. The two cannot both
	// be true, and a doc carrying both gets BOTH automations — the gate
	// reconciler's dead-review repair AND the sweeper's auto-resume, two
	// runs of the bot on one PR head. Every final writer (the DLQ park,
	// the orphan sweeper, the PR-close cancel) therefore disarms
	// retry_after here, at the one tail they all go through; the rest
	// of the retry bookkeeping (attempts, reason, last_error) is the
	// run's history and stays. Same guarded $unsetField shape as the
	// pause pointer above: a doc with no retry state must not grow one.
	if meta.Continuation == store.ContinuationFinal {
		set[retryStateField] = bson.M{"$cond": bson.A{
			bson.M{"$eq": bson.A{bson.M{"$type": "$" + retryStateField}, "object"}},
			bson.M{"$unsetField": bson.M{"field": "retry_after", "input": "$" + retryStateField}},
			"$" + retryStateField,
		}}
	}
	return set
}

// statusTransitionPipeline wraps the $set stage as the update pipeline.
func statusTransitionPipeline(set bson.M) mongo.Pipeline {
	return mongo.Pipeline{{{Key: "$set", Value: set}}}
}

// queuedAtMarkerExpr is a queued attempt's marker, as the server computes
// it: the instant asked for, but never at or before the marker the document
// already carries — store.NextQueuedAt is the rule's wording, the pipeline
// its Mongo encoding (dates carry the millisecond the rule keeps).
func queuedAtMarkerExpr(at time.Time) bson.M {
	return bson.M{"$max": bson.A{
		at,
		// $add's integer operand counts milliseconds on a date.
		bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$queued_at", time.Time{}}}, 1}},
	}}
}

func (s *Store) UpdateRunStatus(ctx context.Context, id string, status store.RunStatus, runErr string) error {
	return s.UpdateRunStatusCoded(ctx, id, status, runErr, "")
}

// UpdateRunStatusCoded is UpdateRunStatus carrying the typed failure
// classification in the same atomic write.
func (s *Store) UpdateRunStatusCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode) error {
	if status == store.RunStatusCancelled {
		changed, err := s.UpdateRunOutcome(ctx, id, status, runErr, store.RunOutcomeMeta{Code: code}, nil)
		if err != nil || changed {
			return err
		}
		// No match can mean an undecided effect, or a missing run. Preserve
		// the former without concealing the latter.
		_, err = s.LoadRun(ctx, id)
		return err
	}
	pipeline := statusTransitionPipeline(statusTransitionSet(status, runErr, store.RunOutcomeMeta{Code: code}, time.Now().UTC()))
	res, err := s.updateRunMetadata(ctx, id, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), pipeline)
	if err != nil {
		return fmt.Errorf("store/mongo: update status %s: %w", id, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store/mongo: run %s not found", id)
	}
	return nil
}

// UpdateRunOutcome is the typed status transition (see store.RunStore):
// UpdateRunStatusIf plus the outcome metadata persisted atomically.
// The RUNNER-side writer — the engine's code-only writers stay above.
func (s *Store) UpdateRunOutcome(ctx context.Context, id string, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, expectedFrom []store.RunStatus) (bool, error) {
	return s.updateRunOutcome(ctx, id, status, runErr, meta, expectedFrom, nil)
}
func (s *Store) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, expectedFrom []store.RunStatus) (bool, error) {
	if err := expected.Validate(); err != nil {
		return false, err
	}
	return s.updateRunOutcome(ctx, id, status, runErr, meta, expectedFrom, &expected)
}
func (s *Store) updateRunOutcome(ctx context.Context, id string, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, expectedFrom []store.RunStatus, expected *store.RunOutcomeExpectation) (bool, error) {
	pipeline := statusTransitionPipeline(statusTransitionSet(status, runErr, meta, time.Now().UTC()))
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
	if expected != nil {
		filter["$and"] = bson.A{correctionVersionFilter(expected.Version), correctionEpochFilter(expected.Epoch)}
	}
	if !applyExactQueuedAt(filter, meta.ExactQueuedAt) {
		return false, nil
	}
	if len(expectedFrom) > 0 {
		filter["status"] = bson.M{"$in": expectedFrom}
	}
	if status == store.RunStatusCancelled {
		filter["failure_code"] = bson.M{"$ne": store.FailureAmbiguousEffect}
	}
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(pipeline))
	if err != nil {
		return false, fmt.Errorf("store/mongo: update outcome %s: %w", id, err)
	}
	return res.MatchedCount > 0, nil
}

// UpdateRunStatusIf is a compare-and-set on the status field
// implemented as a conditional UpdateOne — the write only lands when
// the persisted status matches one of expectedFrom. Returns
// changed=true on a successful write, false if the status had drifted
// since the caller's last read (concurrent transition by another
// publisher, runner, or operator).
func (s *Store) UpdateRunStatusIf(ctx context.Context, id string, status store.RunStatus, runErr string, expectedFrom []store.RunStatus) (bool, error) {
	return s.UpdateRunStatusIfCoded(ctx, id, status, runErr, "", expectedFrom)
}

// UpdateRunStatusIfCoded is the CAS variant carrying the typed failure
// classification — code and status land in one atomic UpdateOne.
func (s *Store) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	if len(expectedFrom) == 0 {
		// A CAS with no expected set is an unconditional write in
		// disguise (and the FS twin would silently no-op instead) —
		// refuse loudly rather than diverge.
		return false, fmt.Errorf("store/mongo: update status if %s: empty expectedFrom", id)
	}
	pipeline := statusTransitionPipeline(statusTransitionSet(status, runErr, store.RunOutcomeMeta{Code: code}, time.Now().UTC()))
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
	filter["status"] = bson.M{"$in": expectedFrom}
	if status == store.RunStatusCancelled {
		filter["failure_code"] = bson.M{"$ne": store.FailureAmbiguousEffect}
	}
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(pipeline))
	if err != nil {
		return false, fmt.Errorf("store/mongo: update status if %s: %w", id, err)
	}
	return res.MatchedCount > 0, nil
}

var _ store.CodemodeQuotaResumeClaimer = (*Store)(nil)

// ClaimResumeWithCodemodeQuota implements store.CodemodeQuotaResumeClaimer.
func (s *Store) ClaimResumeWithCodemodeQuota(ctx context.Context, id string, claim store.CodemodeQuotaResumeClaim, quota store.CodemodeScratchLimits) (*scripthost.Limits, error) {
	if err := claim.Validate(quota); err != nil {
		return nil, fmt.Errorf("store/mongo: claim resume with codemode quota %s: %w", id, err)
	}
	execution, fenced := store.ResumeExecutionClaimFromContext(ctx)
	if fenced {
		if err := execution.Validate(); err != nil {
			return nil, fmt.Errorf("store/mongo: claim resume with codemode quota %s: %w", id, err)
		}
	}
	const boundsField = "codemode_bounds_override"
	// The bounds struct uses BSON's default lowercase field names, not its
	// JSON wire names. Merge only the dimensions stated by the caller, keeping
	// any other overrides (including fields from newer binaries) intact.
	patch := bson.M{}
	if quota.Entries != 0 {
		patch["storeentries"] = quota.Entries
	}
	if quota.Bytes != 0 {
		patch["storebytes"] = quota.Bytes
	}
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id, "status": claim.ExpectedStatus}))
	if !claim.QueuedAt.IsZero() {
		filter["queued_at"] = claim.QueuedAt
	}
	set := statusTransitionSet(store.RunStatusRunning, "", store.RunOutcomeMeta{}, time.Now().UTC())
	if fenced {
		filter["$and"] = bson.A{correctionVersionFilter(claim.ExpectedVersion), correctionEpochFilter(execution.ExpectedEpoch)}
		set["execution_epoch"] = bson.M{"$literal": execution.NextEpoch}
	} else if claim.ExpectedStatus != store.RunStatusQueued {
		filter["$and"] = bson.A{correctionVersionFilter(claim.ExpectedVersion)}
	}
	if quota == (store.CodemodeScratchLimits{}) {
		filter["codemode_quota_claimed_at"] = claim.QueuedAt
		filter[boundsField] = bson.M{"$type": "object"}
	} else {
		if !claim.QueuedAt.IsZero() {
			set["codemode_quota_claimed_at"] = claim.QueuedAt
		}
		set[boundsField] = bson.M{"$mergeObjects": bson.A{bson.M{"$ifNull": bson.A{"$" + boundsField, bson.M{}}}, patch}}
	}
	guard, err := s.prepareRunMetadataFormat(ctx, id)
	if err != nil {
		return nil, err
	}
	if claim.PauseHandoff != nil {
		handoff, err := valueRecordDocument(ctx, guard.original.Format, store.ExactResumePauseHandoff, claim.PauseHandoff)
		if err != nil {
			return nil, fmt.Errorf("store/mongo: encode quota claim pause handoff %s: %w", id, err)
		}
		set[resumePauseHandoffField] = bson.M{"$literal": handoff}
	}
	var after struct {
		Bounds *scripthost.Limits `bson:"codemode_bounds_override"`
	}
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After).SetProjection(bson.M{boundsField: 1, "_id": 0})
	if s.afterRunMetadataPrepare != nil {
		s.afterRunMetadataPrepare(id)
	}
	err = s.runs.FindOneAndUpdate(ctx, guard.filter(ctx, filter), statusTransitionPipeline(set), opts).Decode(&after)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, guard.checkMiss(ctx, s)
	}
	if err != nil {
		return nil, fmt.Errorf("store/mongo: claim resume with codemode quota %s: %w", id, err)
	}
	return after.Bounds, nil
}

// mergeStatusFilter builds the merge_status clause for a CAS filter:
// the empty status matches both an unset field and an explicit "".
func mergeStatusFilter(expectedFrom []store.MergeStatus) bson.M {
	hasEmpty := false
	vals := make([]store.MergeStatus, 0, len(expectedFrom))
	for _, st := range expectedFrom {
		if st == "" {
			hasEmpty = true
		}
		vals = append(vals, st)
	}
	in := bson.M{"merge_status": bson.M{"$in": vals}}
	if !hasEmpty {
		return in
	}
	return bson.M{"$or": bson.A{in, bson.M{"merge_status": bson.M{"$exists": false}}}}
}

// ClaimMerge is the compare-and-set entry to the merge state machine
// (see store.RunStore), implemented as a conditional FindOneAndUpdate:
// the flip to "merging" only lands when the persisted status is
// claimable — unset/pending/failed, or a "merging" whose claim stamp
// predates staleBefore (the previous claimant crashed mid-merge) — and,
// when expect checks, the document holds the expected birth.
func (s *Store) ClaimMerge(ctx context.Context, id string, staleBefore time.Time, expect store.ExpectedBirth) (bool, store.MergeStatus, time.Time, error) {
	// Millisecond precision: BSON stores times in ms, and the token
	// must compare equal after a round-trip.
	now := time.Now().UTC().Truncate(time.Millisecond)
	claimable := bson.M{"$or": bson.A{
		bson.M{"merge_status": bson.M{"$in": bson.A{"", store.MergeStatusPending, store.MergeStatusFailed, store.MergeStatusSkipped, store.MergeStatusConflicted}}},
		bson.M{"merge_status": bson.M{"$exists": false}},
		bson.M{"merge_status": store.MergeStatusMerging, "merge_claimed_at": bson.M{"$lt": staleBefore}},
		// A "merging" without a stamp (a full-document writer dropped
		// it) counts as infinitely stale — it must not wedge the run.
		bson.M{"merge_status": store.MergeStatusMerging, "merge_claimed_at": bson.M{"$exists": false}},
	}}
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id, "$and": mergeCAS(bson.A{claimable}, expect)}))
	// Strictly monotonic vs the stamp being stolen (mirrors the FS
	// twin): a steal landing in the SAME millisecond would mint an
	// equal token and the loser's token-scoped exits would pass as the
	// winner's. The pipeline computes max(now, old+1ms); the Go side
	// derives the identical token from the pre-image below.
	tokenExpr := bson.M{"$cond": bson.A{
		bson.M{"$and": bson.A{
			bson.M{"$ne": bson.A{bson.M{"$type": "$merge_claimed_at"}, "missing"}},
			bson.M{"$gte": bson.A{"$merge_claimed_at", now}},
		}},
		bson.M{"$add": bson.A{"$merge_claimed_at", 1}},
		now,
	}}
	update := mongo.Pipeline{{{Key: "$set", Value: bson.M{
		"merge_status":     bson.M{"$literal": string(store.MergeStatusMerging)},
		"merge_claimed_at": tokenExpr,
		"updated_at":       now,
		"version":          bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$version", 0}}, 1}},
	}}}}
	opts := options.FindOneAndUpdate().
		SetReturnDocument(options.Before).
		SetProjection(bson.M{"merge_status": 1, "merge_claimed_at": 1})
	var before struct {
		MergeStatus    store.MergeStatus `bson:"merge_status"`
		MergeClaimedAt time.Time         `bson:"merge_claimed_at"`
	}
	metadataResult, err := s.findOneAndUpdateRunMetadata(ctx, id, filter, versionRunUpdate(update), opts)
	if err == nil {
		err = metadataResult.Decode(&before)
	}
	if err == nil {
		token := now
		if !before.MergeClaimedAt.IsZero() && !now.After(before.MergeClaimedAt) {
			token = before.MergeClaimedAt.Add(time.Millisecond)
		}
		return true, before.MergeStatus, token, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return false, "", time.Time{}, fmt.Errorf("store/mongo: claim merge %s: %w", id, err)
	}
	// A successor under the same ID is never claimed: say so typed.
	if err := s.checkMergeMissBirth(ctx, id, expect); err != nil {
		return false, "", time.Time{}, err
	}
	// Not claimable (or missing): read the current status so the caller
	// can say WHY the claim was refused.
	var cur struct {
		MergeStatus store.MergeStatus `bson:"merge_status"`
	}
	err = s.runs.FindOne(ctx, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})),
		options.FindOne().SetProjection(bson.M{"merge_status": 1})).Decode(&cur)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, "", time.Time{}, fmt.Errorf("store/mongo: claim merge: run %s not found", id)
		}
		return false, "", time.Time{}, fmt.Errorf("store/mongo: claim merge %s: %w", id, err)
	}
	return false, cur.MergeStatus, time.Time{}, nil
}

// UpdateRunMergeIf is the compare-and-set exit from the merge state
// machine (see store.RunStore): a conditional UpdateOne on the full
// merge bookkeeping. Empty fields are $unset, mirroring the omitempty
// shape a full SaveRun would produce.
func (s *Store) UpdateRunMergeIf(ctx context.Context, id string, upd store.RunMergeUpdate, expectedFrom []store.MergeStatus) (bool, error) {
	set := bson.M{"updated_at": time.Now().UTC()}
	unset := bson.M{"merge_claimed_at": ""}
	stringField := func(key, val string) {
		if val == "" {
			unset[key] = ""
		} else {
			set[key] = val
		}
	}
	stringField("merge_status", string(upd.Status))
	stringField("merged_commit", upd.MergedCommit)
	stringField("merged_into", upd.MergedInto)
	stringField("merge_strategy", string(upd.MergeStrategy))
	stringField("pending_merge_message", upd.PendingMergeMessage)
	stringField("pending_merge_into", upd.PendingMergeInto)
	update := bson.M{"$set": set, "$unset": unset, "$inc": bson.M{"version": 1}}
	cas := bson.A{mergeStatusFilter(expectedFrom)}
	if !upd.ExpectClaimedAt.IsZero() {
		// Scope the exit to ONE claim: a claimant whose claim was
		// stolen must not consume its successor's (see RunMergeUpdate).
		cas = append(cas, bson.M{"merge_claimed_at": upd.ExpectClaimedAt})
	}
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id, "$and": mergeCAS(cas, upd.ExpectBirth)}))
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(update))
	if err != nil {
		return false, fmt.Errorf("store/mongo: update merge if %s: %w", id, err)
	}
	if res.MatchedCount > 0 {
		return true, nil
	}
	// A successor under the same ID never receives this outcome: say so
	// typed rather than as a lost race.
	if err := s.checkMergeMissBirth(ctx, id, upd.ExpectBirth); err != nil {
		return false, err
	}
	// Distinguish "state drifted" (a CAS outcome the caller handles)
	// from "run missing" (an error — a silently absorbed write would
	// masquerade as a lost race).
	exists := s.runs.FindOne(ctx, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})),
		options.FindOne().SetProjection(bson.M{"_id": 1}))
	if err := exists.Err(); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, fmt.Errorf("store/mongo: update merge if: run %s not found", id)
		}
		return false, fmt.Errorf("store/mongo: update merge if %s: %w", id, err)
	}
	return false, nil
}

// FailQueuedRunIfAttempt is the queue-attempt-aware counterpart to the
// status-only CAS above. queued_at and status are matched in the SAME Mongo
// update so a concurrent resume cannot slip a newer queued attempt between a
// read and the failure write.
func (s *Store) FailQueuedRunIfAttempt(ctx context.Context, id, runErr string, publishedAt time.Time, meta store.RunOutcomeMeta) (bool, error) {
	if publishedAt.IsZero() {
		return false, fmt.Errorf("store/mongo: fail queued attempt %s without published_at", id)
	}
	return s.transitionQueuedAttempt(ctx, id, store.RunStatusFailedResumable, runErr, publishedAt, meta)
}

var _ store.QueuedResumeReleaser = (*Store)(nil)

// ReleaseQueuedRunIfAttempt puts a queued attempt nobody claimed back in the
// status its resume came from — see store.QueuedResumeReleaser.
func (s *Store) ReleaseQueuedRunIfAttempt(ctx context.Context, id string, to store.RunStatus, runErr string, publishedAt time.Time, meta store.RunOutcomeMeta) (bool, error) {
	if publishedAt.IsZero() {
		return false, fmt.Errorf("store/mongo: release queued attempt %s without published_at", id)
	}
	if !to.CanOperatorResume() {
		return false, fmt.Errorf("store/mongo: release queued attempt %s to %q: not a status a resume comes from", id, to)
	}
	return s.transitionQueuedAttempt(ctx, id, to, runErr, publishedAt, meta)
}

var _ store.QueuedFlipper = (*Store)(nil)

// queuedFlipPriorDoc is what a flip to queued replaces, as the document
// stores it.
type queuedFlipPriorDoc struct {
	Status            store.RunStatus            `bson:"status"`
	QueuedAt          *time.Time                 `bson:"queued_at"`
	Error             string                     `bson:"error"`
	FailureCode       store.FailureCode          `bson:"failure_code"`
	EndReason         store.RunEndReason         `bson:"end_reason"`
	OutcomeSeq        int64                      `bson:"outcome_seq"`
	ContinuationState store.ContinuationState    `bson:"continuation_state"`
	ContinuationUntil *time.Time                 `bson:"continuation_until"`
	FinishedAt        *time.Time                 `bson:"finished_at"`
	WorkflowSource    string                     `bson:"workflow_source"`
	WorkflowSources   []store.WorkflowSourceFile `bson:"workflow_sources"`
	WorkflowHash      string                     `bson:"workflow_hash"`
}

// FlipToQueued flips a run to queued for a resume, returning what it
// replaced — see store.QueuedFlipper. The document before the update is the
// prior, read by the same FindOneAndUpdate.
func (s *Store) FlipToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time) (store.QueuedFlip, bool, error) {
	return s.flipToQueued(ctx, id, from, at, nil, false)
}

func (s *Store) FlipRevisionToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time, version int64) (store.QueuedFlip, bool, error) {
	return s.flipToQueued(ctx, id, from, at, &version, false)
}

func (s *Store) FlipAcknowledgedRevisionToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time, version int64) (store.QueuedFlip, bool, error) {
	return s.flipToQueued(ctx, id, from, at, &version, true)
}

func (s *Store) flipToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time, version *int64, acknowledged bool) (store.QueuedFlip, bool, error) {
	if at.IsZero() {
		return store.QueuedFlip{}, false, fmt.Errorf("store/mongo: flip %s to queued without an attempt marker", id)
	}
	at = store.QueuedFlipAt(at)
	set := statusTransitionSet(store.RunStatusQueued, "", store.RunOutcomeMeta{}, time.Now().UTC())
	set["queued_at"] = queuedAtMarkerExpr(at)
	// The resume's credential-slot admission is still to come
	// (store.Run.AwaitsCredSlotAdmission). A boolean is a literal in a
	// pipeline stage.
	set["cred_admission_pending"] = true
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id, "status": from, "unresolved_tool_approval": bson.M{"$exists": false}}))
	if acknowledged {
		delete(filter, "unresolved_tool_approval")
	}
	if version != nil {
		if *version == 0 {
			filter["version"] = bson.M{"$in": bson.A{0, nil}}
		} else {
			filter["version"] = *version
		}
	}
	opts := options.FindOneAndUpdate().
		SetReturnDocument(options.Before).
		SetProjection(bson.M{"status": 1, "queued_at": 1, "error": 1, "failure_code": 1, "end_reason": 1,
			"outcome_seq": 1, "continuation_state": 1, "continuation_until": 1, "finished_at": 1,
			"workflow_source": 1, "workflow_sources": 1, "workflow_hash": 1})
	var before queuedFlipPriorDoc
	metadataResult, err := s.findOneAndUpdateRunMetadata(ctx, id, filter, versionRunUpdate(statusTransitionPipeline(set)), opts)
	if err == nil {
		err = metadataResult.Decode(&before)
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.QueuedFlip{}, false, nil
	}
	if err != nil {
		return store.QueuedFlip{}, false, fmt.Errorf("store/mongo: flip %s to queued: %w", id, err)
	}
	// The stored marker is what the pipeline computed from the prior read in
	// the same update.
	return store.QueuedFlip{At: store.NextQueuedAt(at, before.QueuedAt), Prior: store.QueuedFlipPrior(before)}, true, nil
}

// RevertQueuedFlip puts back what a resume's flip replaced, while the run is
// still queued for that flip — see store.QueuedFlipper. The match on
// queued_at and the restore land in one update.
func (s *Store) RevertQueuedFlip(ctx context.Context, id string, flip store.QueuedFlip, runErr string) (bool, error) {
	prior := flip.Prior
	if !prior.Status.CanOperatorResume() {
		return false, fmt.Errorf("store/mongo: revert queued run %s to %q: not a status a resume comes from", id, prior.Status)
	}
	if flip.At.IsZero() {
		return false, fmt.Errorf("store/mongo: revert queued run %s without its flip's marker", id)
	}
	if runErr == "" {
		runErr = prior.Error
	}
	set := bson.M{"status": prior.Status, "updated_at": time.Now().UTC(), "execution_epoch": store.NewExecutionEpoch()}
	unset := bson.M{"await_answers_waits": "", "cred_admission_pending": "", "warm_hold": ""}
	if !prior.Status.CarriesResumePauseHandoff() {
		unset[resumePauseHandoffField] = ""
	}
	field := func(key string, val any, empty bool) {
		if empty {
			unset[key] = ""
		} else {
			set[key] = val
		}
	}
	field("queued_at", prior.QueuedAt, prior.QueuedAt == nil)
	field("error", runErr, runErr == "")
	field("failure_code", prior.FailureCode, prior.FailureCode == "")
	field("pre_engine_refusal", nil, true)
	field("end_reason", prior.EndReason, prior.EndReason == "")
	field("outcome_seq", prior.OutcomeSeq, prior.OutcomeSeq == 0)
	field("continuation_state", prior.ContinuationState, prior.ContinuationState == "")
	field("continuation_until", prior.ContinuationUntil, prior.ContinuationUntil == nil)
	field("finished_at", prior.FinishedAt, prior.FinishedAt == nil)
	field("workflow_source", prior.WorkflowSource, prior.WorkflowSource == "")
	field("workflow_sources", prior.WorkflowSources, len(prior.WorkflowSources) == 0)
	field("workflow_hash", prior.WorkflowHash, prior.WorkflowHash == "")
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id, "status": store.RunStatusQueued, "queued_at": flip.At}))
	res, err := s.updateRunMetadata(ctx, id, filter, bson.M{"$set": set, "$unset": unset, "$inc": bson.M{"version": 1}})
	if err != nil {
		return false, fmt.Errorf("store/mongo: revert queued run %s: %w", id, err)
	}
	return res.MatchedCount > 0, nil
}

var _ store.QueuedAttemptClaimer = (*Store)(nil)

// ClaimQueuedRunIfAttempt claims the queued attempt publishedAt names — see
// store.QueuedAttemptClaimer.
func (s *Store) ClaimQueuedRunIfAttempt(ctx context.Context, id string, publishedAt time.Time) (bool, error) {
	if publishedAt.IsZero() {
		return false, fmt.Errorf("store/mongo: claim queued attempt %s without published_at", id)
	}
	return s.transitionQueuedAttempt(ctx, id, store.RunStatusRunning, "", publishedAt, store.RunOutcomeMeta{})
}

func queuedAttemptClauses(publishedAt time.Time) bson.A {
	return bson.A{
		bson.M{"queued_at": bson.M{"$lte": publishedAt}},
		// Legacy queued documents have no newer attempt marker, so the
		// delivery is the best available identity.
		bson.M{"queued_at": nil},
	}
}

// applyExactQueuedAt adds an optional exact queue marker, rejecting values
// BSON would silently round down to a different instant.
func applyExactQueuedAt(filter bson.M, exact time.Time) bool {
	if exact.IsZero() {
		return true
	}
	if !exact.Equal(store.QueuedFlipAt(exact)) {
		return false
	}
	delete(filter, "$or")
	filter["queued_at"] = exact
	return true
}

// transitionQueuedAttempt moves the queue attempt publishedAt names, and
// only that one, out of queued: queued_at and status are matched in the SAME
// update, so a concurrent resume cannot slip a newer attempt between a read
// and the write.
func (s *Store) transitionQueuedAttempt(ctx context.Context, id string, to store.RunStatus, runErr string, publishedAt time.Time, meta store.RunOutcomeMeta) (bool, error) {
	now := time.Now().UTC()
	filter := notDeleted(withTenantFilter(ctx, bson.M{
		"_id":    id,
		"status": store.RunStatusQueued,
		"$or":    queuedAttemptClauses(publishedAt),
	}))
	if !applyExactQueuedAt(filter, meta.ExactQueuedAt) {
		return false, nil
	}
	// The filter pins status=queued, so the transition-gated episode
	// increment fires on a terminal target; meta rides the same write as
	// the flip.
	pipeline := statusTransitionPipeline(statusTransitionSet(to, runErr, meta, now))
	res, err := s.updateRunMetadata(ctx, id, filter, versionRunUpdate(pipeline))
	if err != nil {
		return false, fmt.Errorf("store/mongo: move queued attempt %s to %s: %w", id, to, err)
	}
	return res.MatchedCount > 0, nil
}

var _ store.QueuedAttemptStore = (*Store)(nil)

// SaveCheckpoint writes the checkpoint document and bumps CAS. Plan
// §F T-33 layers an explicit version-conditional update on top; this
// method is the simple "no contention" form used by the engine itself.
func (s *Store) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	format, err := s.valueWriteFormat(ctx, id)
	if err != nil {
		return err
	}
	whole, consumed, err := checkpointValueDocuments(ctx, format, cp)
	if err != nil {
		return err
	}
	return s.withValueRecordWrite(ctx, id, func(sc context.Context, _ store.ValueFormat, p *store.Run) error {
		if p == nil {
			return store.ErrRunNotFound
		}
		value := whole
		if !p.Status.CarriesPausePointer() {
			value = consumed
		}
		return mongoutil.UpdateOneChecked(sc, s.runs, notDeleted(withTenantFilter(sc, bson.M{"_id": id})), versionRunUpdate(bson.M{"$set": bson.M{"checkpoint": value, "updated_at": time.Now().UTC()}}), store.ErrRunNotFound, "store/mongo: save checkpoint")
	})
}

func (s *Store) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	format, err := s.valueWriteFormat(ctx, id)
	if err != nil {
		return err
	}
	whole, _, err := checkpointValueDocuments(ctx, format, cp)
	if err != nil {
		return err
	}
	return s.withValueRecordWrite(ctx, id, func(ctx context.Context, _ store.ValueFormat, p *store.Run) error {
		if p == nil {
			return store.ErrRunNotFound
		}
		now := time.Now().UTC()
		// Preserve the historical pause fields while using an expression for
		// renewal: a repeated pause is not a new execution boundary.
		set := bson.M{"status": string(store.RunStatusPausedWaitingHuman), "checkpoint": bson.M{"$literal": whole}, "updated_at": now,
			"version":         bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$version", 0}}, 1}},
			"execution_epoch": executionEpochExpr(bson.M{"$ne": bson.A{"$status", string(store.RunStatusPausedWaitingHuman)}}),
			"finished_at":     "$$REMOVE", "failure_code": "$$REMOVE", "continuation_state": "$$REMOVE", "continuation_until": "$$REMOVE", "await_answers_waits": "$$REMOVE", "warm_hold": "$$REMOVE", "pre_engine_refusal": "$$REMOVE", "tool_approval_claim": "$$REMOVE", resumePauseHandoffField: "$$REMOVE"}
		// A fresh exact pause re-arms the approval cycle: its own claim/spend
		// identity is the durable continuation of the cycle it replaces, so a
		// marker an earlier ambiguous dispatch left (the force-resume path)
		// must not block answering THIS pause.
		if cp != nil && len(cp.BackendPermissionInput) != 0 {
			// $$REMOVE, not "": inside a pipeline $set an empty string would
			// STORE the field, and every claim/flip filter matches on the
			// field being absent.
			set["unresolved_tool_approval"] = "$$REMOVE"
		}
		update := statusTransitionPipeline(set)
		return mongoutil.UpdateOneChecked(ctx, s.runs, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), update,
			fmt.Errorf("store/mongo: run %s not found", id), fmt.Sprintf("store/mongo: pause %s", id))
	})
}

// failRunCheckpointed is the shared body of FailRunResumable and
// FailRunTerminal: the shared transition pipeline (which owns the
// failure-code and outcome-bookkeeping discipline) plus the
// checkpoint, guarded by the atomic cancelled-wins filter — an
// operator cancel is terminal and outranks a failure racing in behind
// it, and the failure would win simply by writing last, auto-resuming
// a run somebody deliberately stopped. An ambiguous effect cannot auto-resume
// and must stay visible even if the cancel was written first.
func (s *Store) failRunCheckpointed(ctx context.Context, id string, status store.RunStatus, cp *store.Checkpoint, runErr string, code store.FailureCode, opName string) error {
	format, err := s.valueWriteFormat(ctx, id)
	if err != nil {
		return err
	}
	_, consumed, err := checkpointValueDocuments(ctx, format, cp)
	if err != nil {
		return err
	}
	return s.withValueRecordWrite(ctx, id, func(ctx context.Context, _ store.ValueFormat, p *store.Run) error {
		if p == nil {
			return store.ErrRunNotFound
		}
		if p.Status == store.RunStatusCancelled && code != store.FailureAmbiguousEffect {
			return errValuePublicationNoop
		}
		set := statusTransitionSet(status, runErr, store.RunOutcomeMeta{Code: code}, time.Now().UTC())
		if cp != nil {
			set["checkpoint"] = bson.M{"$literal": consumed}
		} else {
			set["checkpoint"] = nil
		}
		filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": id}))
		if code != store.FailureAmbiguousEffect {
			filter["status"] = bson.M{"$ne": store.RunStatusCancelled}
		}
		res, err := s.runs.UpdateOne(ctx, filter, versionRunUpdate(statusTransitionPipeline(set)))
		if err != nil {
			return fmt.Errorf("store/mongo: %s %s: %w", opName, id, err)
		}
		if res.MatchedCount == 0 {
			// Either the run is gone (absent or tombstoned — LoadRun's
			// typed error says which), or it is already cancelled and
			// stays so.
			if _, gerr := s.LoadRun(ctx, id); gerr == nil {
				return nil
			} else {
				return fmt.Errorf("store/mongo: %s %s: %w", opName, id, gerr)
			}
		}
		return nil
	})
}

// FailRunResumable writes the checkpoint, flips status to
// failed_resumable, and records the failure reason + code. Resume can
// then re-pick up at NodeID without replaying upstream work.
func (s *Store) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	return s.failRunCheckpointed(ctx, id, store.RunStatusFailedResumable, cp, runErr, code, "fail resumable")
}

// FailRunTerminal writes the checkpoint, flips status to failed, and
// records the failure reason + code. The run is terminal — no
// auto-resume — but the checkpoint is preserved so the operator can
// still rewind it explicitly.
func (s *Store) FailRunTerminal(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	return s.failRunCheckpointed(ctx, id, store.RunStatusFailed, cp, runErr, code, "fail terminal")
}
