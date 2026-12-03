package mongo

import (
	"context"
	"fmt"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/blob"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"time"
)

var (
	_ store.RunValueFormatCreator = (*Store)(nil)
	_ store.BirthPolicyStore      = (*Store)(nil)
)

// AtomicExactBirth is Mongo's platform capability (ADR-181 D2): the insert
// is one transaction, and the blob store keeps exact-format artifacts apart
// (blob.ValueFormatArtifacts).
func (s *Store) AtomicExactBirth() bool {
	_, ok := s.blob.(blob.ValueFormatArtifacts)
	return ok
}

// CreateRunWithValueFormat births one run in one transaction. The birth
// policy and the parent are read inside it (store.ResolveBirth), never when
// the store was constructed. Identity is minted once, before it: a retried
// transaction inserts the same birth. The transaction reads the primary
// whatever the URI prefers: a read inside a transaction under any other
// preference fails ("read preference in a transaction must be primary").
func (s *Store) CreateRunWithValueFormat(ctx context.Context, spec store.RunCreateSpec) (*store.Run, error) {
	spec, err := spec.Normalize(ctx)
	if err != nil {
		return nil, err
	}
	if spec.Format == store.ExactValueFormat && !s.AtomicExactBirth() {
		return nil, store.ErrValueFormatCapability
	}
	if spec.Status == "" {
		spec.Status = store.RunStatusQueued
	}
	birthID, epoch := store.NewRunBirthID(), store.NewExecutionEpoch()
	session, err := s.client.StartSession()
	if err != nil {
		return nil, err
	}
	defer session.EndSession(ctx)
	var born *store.Run
	var refused error
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		born, refused = nil, nil
		// spec is the binding this attempt resolves; a retried transaction
		// resolves the caller's spec again.
		spec, parent, e := store.ResolveBirth(sc, s, spec)
		if e != nil {
			refused = e
			return nil, e
		}
		if spec.Format == store.ExactValueFormat && !s.AtomicExactBirth() {
			refused = store.ErrValueFormatCapability
			return nil, refused
		}
		now := time.Now().UTC()
		r := &store.Run{ID: spec.ID, WorkflowName: spec.WorkflowName, ParentRunID: spec.ParentRunID, FilePath: spec.FilePath, BotID: spec.BotID, Inputs: spec.Inputs, Status: spec.Status, FormatVersion: int(spec.Format), DataProtocol: spec.DataProtocol, CreatedAt: now, UpdatedAt: now, LaunchEnv: store.CaptureLaunchEnv(), IterionVersion: appinfo.FullVersion(), BirthID: birthID, ExecutionEpoch: epoch, CASVersion: 1, SchemaVersion: SchemaVersion}
		store.ChildTrustFromParent(r, parent)
		if spec.Status == store.RunStatusQueued {
			r.QueuedAt = &now
		}
		stampTenant(sc, r)
		raw, e := store.EncodeValueRecordBSON(sc, spec.Format, store.ExactRun, r)
		if e != nil {
			refused = e
			return nil, e
		}
		var doc bson.M
		if e = bson.Unmarshal(raw, &doc); e != nil {
			refused = e
			return nil, e
		}
		if e = setInputPRURLProjection(sc, doc, spec.Format); e != nil {
			refused = fmt.Errorf("store/mongo: project run PR URL: %w", e)
			return nil, refused
		}
		if _, e = s.runs.InsertOne(sc, doc); e != nil {
			return nil, e
		}
		if spec.Format == store.ExactValueFormat {
			for _, collection := range []*mongo.Collection{s.events, s.interactions} {
				n, e := collection.CountDocuments(sc, withTenantFilter(sc, bson.M{"run_id": r.ID}))
				if e != nil {
					return nil, e
				}
				if n != 0 {
					refused = fmt.Errorf("%w: preexisting %s payload", store.ErrInvalidValueFormat, collection.Name())
					return nil, refused
				}
			}
		}
		born = r
		return nil, nil
	}, options.Transaction().SetReadPreference(readpref.Primary()))
	if refused != nil {
		return nil, refused
	}
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, fmt.Errorf("store/mongo: run %s already exists", spec.ID)
		}
		return nil, fmt.Errorf("store/mongo: insert run: %w", err)
	}
	return born, nil
}
func (s *Store) loadRunValueRecord(ctx context.Context, id string, opts ...options.Lister[options.FindOneOptions]) (store.Run, error) {
	return s.loadRunValueRecordFrom(ctx, s.runs, id, opts...)
}

// loadRunValueRecordFrom is loadRunValueRecord on a clone of the runs
// collection — one with its own read preference.
func (s *Store) loadRunValueRecordFrom(ctx context.Context, runs *mongo.Collection, id string, opts ...options.Lister[options.FindOneOptions]) (store.Run, error) {
	result := runs.FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id}), opts...)
	raw, err := result.Raw()
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return store.Run{}, fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunNotFound)
		}
		return store.Run{}, err
	}
	return decodeRunValueRecord(ctx, id, raw, result.Decode)
}

// decodeRunValueRecord is the one decode every run read crosses, whether the
// document came from a single FindOne or from a listing cursor: value format,
// data header, storage and binding checks, the strict tenant rule and its
// observation (checkRunDocumentTenant), then the legacy registry
// (decodeLegacy, the reader's own Decode, so the client's registry applies) or
// the exact codec. A listing that decoded more laxly than LoadRun would be a
// second door into the same documents.
func decodeRunValueRecord(ctx context.Context, id string, raw bson.Raw, decodeLegacy func(any) error) (store.Run, error) {
	// The document is already read: a failure to decode it answers the same
	// on every re-read, so it is reported as ErrRunMetadataUndecodable.
	f, err := store.RunValueFormatFromBSON(ctx, raw)
	if err != nil {
		return store.Run{}, store.RunMetadataUndecodable(id, err)
	}
	h, err := store.RunDataHeaderFromBSON(ctx, raw)
	if err != nil {
		return store.Run{}, store.RunMetadataUndecodable(id, err)
	}
	if err := store.RequireRunDataStorage(h.Protocol); err != nil {
		return store.Run{}, err
	}
	if h.RunID != id {
		return store.Run{}, store.ErrRunDataIdentityChanged
	}
	if err := store.CheckRunDataBinding(ctx, h); err != nil {
		return store.Run{}, err
	}
	if err := checkRunDocumentTenant(ctx, raw); err != nil {
		return store.Run{}, fmt.Errorf("store/mongo: run %s: %w", id, err)
	}

	var r store.Run
	if f == store.LegacyValueFormat {
		err = decodeLegacy(&r)
	} else {
		var codecErr error
		codec, codecErr := store.ExactRecordCodec(store.ExactRun)
		if codecErr != nil {
			return r, codecErr
		}
		err = codec.DecodeBSON(ctx, raw, &r)
	}
	return r, store.RunMetadataUndecodable(id, err)
}
func valueFormatPredicate(f store.ValueFormat) bson.M {
	return canonicalValueFormatPredicate(f)
}
