package preflight

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/migrate"
)

// The control-plane collections a census reads whose owner keeps the name
// unexported (pkg/identity, pkg/store/mongo): each repeats the owner's
// name, and the Mongo census fixture, which writes through those owners,
// turns red when one is renamed. The sessions name is read from
// auth.SessionsCollectionName at its site.
const (
	colOrgs         = "orgs"
	colTeams        = "teams"
	colMemorySpaces = "memory_spaces"
	colMemoryDocs   = "memory_docs"
)

// requireMongo refuses a source that is neither a filesystem store (which
// the caller answers first) nor the cloud database.
func requireMongo(src migrate.Source) error {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return fmt.Errorf("unknown store backend %q", src.Backend)
	}
	return nil
}

// sortedFind runs a find in _id order and decodes every document.
func sortedFind[T any](ctx context.Context, coll *migrate.ReadCollection, filter bson.D, projection bson.D) ([]T, error) {
	cur, err := coll.Find(ctx, filter, options.Find().SetProjection(projection).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", coll.Name(), err)
	}
	var out []T
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("read %s: %w", coll.Name(), err)
	}
	return out, nil
}

// blank matches a field that is absent, null or the empty string.
func blank() bson.D {
	return bson.D{{Key: "$in", Value: bson.A{nil, ""}}}
}

// present matches a field that is set: neither absent, null nor the empty
// string.
func present() bson.D {
	return bson.D{{Key: "$nin", Value: bson.A{nil, ""}}}
}

// preLineageSessions counts the refresh sessions written before lineages
// were recorded: each is its own root, and nothing links it to the
// successor its rotation wrote.
type preLineageSessions struct{}

func (preLineageSessions) ID() string   { return "pre-lineage-sessions" }
func (preLineageSessions) Version() int { return 1 }
func (preLineageSessions) Summary() string {
	return "refresh sessions written before lineages were recorded (no lineage id)"
}

func (i preLineageSessions) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	if src.Backend == migrate.BackendFS {
		return notApplicable("a filesystem store keeps no login sessions"), nil
	}
	if err := requireMongo(src); err != nil {
		return migrate.ItemCensus{}, err
	}
	db := src.Mongo
	rows, err := sortedFind[struct {
		ID        string     `bson:"_id"`
		RevokedAt *time.Time `bson:"revoked_at"`
	}](ctx, db.Collection(auth.SessionsCollectionName), bson.D{{Key: "lineage", Value: blank()}}, bson.D{{Key: "_id", Value: 1}, {Key: "revoked_at", Value: 1}})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{"revoked": 0, "not-revoked": 0}}
	for _, r := range rows {
		state := "not-revoked"
		if r.RevokedAt != nil {
			state = "revoked"
		}
		fp.Add(r.ID, state)
		c.Breakdown[state]++
		c.Count++
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}

// orgsAndTeams counts the teams with no usable org — those the `migrate
// orgs` backfill still owes, and those whose org is gone — beside the orgs
// by status.
type orgsAndTeams struct{}

func (orgsAndTeams) ID() string   { return "orgs" }
func (orgsAndTeams) Version() int { return 1 }
func (orgsAndTeams) Summary() string {
	return "teams with no org (the `migrate orgs` backfill still owes them) or whose org is gone, beside the orgs by status"
}

func (i orgsAndTeams) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	if src.Backend == migrate.BackendFS {
		return notApplicable("a filesystem store has no orgs or teams"), nil
	}
	if err := requireMongo(src); err != nil {
		return migrate.ItemCensus{}, err
	}
	db := src.Mongo
	orgs, err := sortedFind[struct {
		ID     string              `bson:"_id"`
		Status identity.TeamStatus `bson:"status"`
	}](ctx, db.Collection(colOrgs), bson.D{}, bson.D{{Key: "_id", Value: 1}, {Key: "status", Value: 1}})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	teams, err := sortedFind[struct {
		ID    string `bson:"_id"`
		OrgID string `bson:"org_id"`
	}](ctx, db.Collection(colTeams), bson.D{}, bson.D{{Key: "_id", Value: 1}, {Key: "org_id", Value: 1}})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{
		"orgs": int64(len(orgs)), "teams": int64(len(teams)), "teams:no-org": 0, "teams:org-missing": 0,
	}}
	known := make(map[string]bool, len(orgs))
	for _, o := range orgs {
		status := o.Status
		if status == "" {
			status = identity.TeamStatusActive
		}
		fp.Add("org", o.ID, string(status))
		c.Breakdown["orgs:"+string(status)]++
		known[o.ID] = true
	}
	for _, t := range teams {
		fp.Add("team", t.ID, t.OrgID)
		switch {
		case t.OrgID == "":
			c.Breakdown["teams:no-org"]++
		case !known[t.OrgID]:
			c.Breakdown["teams:org-missing"]++
		default:
			continue
		}
		c.Count++
		c.Refs = append(c.Refs, t.ID)
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}

// memoryEntries counts the workspace memory documents, by the visibility
// of their space.
type memoryEntries struct{}

func (memoryEntries) ID() string   { return "memory-entries" }
func (memoryEntries) Version() int { return 1 }
func (memoryEntries) Summary() string {
	return "workspace memory documents and spaces, by space visibility (bot spaces are the re-key candidates)"
}

// noSpace is the visibility of documents whose space has no space record.
const noSpace = "no-space"

// memoryGroup is one space's documents, as the census groups them.
type memoryGroup struct {
	SpaceID   string `bson:"_id"`
	N         int64  `bson:"n"`
	Revisions int64  `bson:"revisions"`
	Bytes     int64  `bson:"bytes"`
}

// foldMemoryGroups merges the groups that decode to one space id (a
// missing and an empty space_id both read as "") and sorts them by it, so
// the order the server returns its groups in never reaches the fingerprint.
func foldMemoryGroups(groups []memoryGroup) []memoryGroup {
	bySpace := make(map[string]memoryGroup, len(groups))
	for _, g := range groups {
		m := bySpace[g.SpaceID]
		m.SpaceID = g.SpaceID
		m.N += g.N
		m.Revisions += g.Revisions
		m.Bytes += g.Bytes
		bySpace[g.SpaceID] = m
	}
	out := make([]memoryGroup, 0, len(bySpace))
	for _, g := range bySpace {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b memoryGroup) int { return strings.Compare(a.SpaceID, b.SpaceID) })
	return out
}

func (i memoryEntries) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	if src.Backend == migrate.BackendFS {
		return notApplicable("the local memory store lives in the global data directory, not under a run store"), nil
	}
	if err := requireMongo(src); err != nil {
		return migrate.ItemCensus{}, err
	}
	db := src.Mongo
	spaces, err := sortedFind[struct {
		ID         string `bson:"_id"`
		Visibility string `bson:"visibility"`
	}](ctx, db.Collection(colMemorySpaces), bson.D{}, bson.D{{Key: "_id", Value: 1}, {Key: "visibility", Value: 1}})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{}}
	visibility := make(map[string]string, len(spaces))
	for _, s := range spaces {
		fp.Add("space", s.ID, s.Visibility)
		visibility[s.ID] = s.Visibility
		c.Breakdown["spaces:"+s.Visibility]++
	}
	cur, err := db.Collection(colMemoryDocs).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: "$space_id"},
			{Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "revisions", Value: bson.D{{Key: "$sum", Value: "$revision"}}},
			{Key: "bytes", Value: bson.D{{Key: "$sum", Value: "$size"}}},
		}}},
	}, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", colMemoryDocs, err)
	}
	var groups []memoryGroup
	if err := cur.All(ctx, &groups); err != nil {
		return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", colMemoryDocs, err)
	}
	for _, g := range foldMemoryGroups(groups) {
		v, ok := visibility[g.SpaceID]
		if !ok {
			v = noSpace
		}
		fp.Add("docs", g.SpaceID, strconv.FormatInt(g.N, 10), strconv.FormatInt(g.Revisions, 10), strconv.FormatInt(g.Bytes, 10))
		c.Breakdown["docs:"+v] += g.N
		c.Breakdown["bytes:"+v] += g.Bytes
		c.Count += g.N
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}
