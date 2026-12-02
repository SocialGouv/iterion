package server

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
	"github.com/SocialGouv/iterion/pkg/store"
)

// RunPolicyStoreFor builds the store of one run-policy level document
// (runpolicy.ScopePlatform, org:<id>, team:<id>, bot:<team>/<bot>).
type RunPolicyStoreFor func(scopeID string) platformcfg.Store[platformcfg.RunPolicyRecord]

// MongoRunPolicyStores binds the run-policy levels to a database.
func MongoRunPolicyStores(db *mongo.Database) RunPolicyStoreFor {
	return func(scopeID string) platformcfg.Store[platformcfg.RunPolicyRecord] {
		return platformcfg.NewMongoScoped[platformcfg.RunPolicyRecord](db, platformcfg.ColRunPolicies, scopeID)
	}
}

// runPolicyLevels reads the stored levels of a run, nearest first: the bot
// in its team, the team, the team's org, the platform. A level that stores
// nothing is left out; a read failure is an error naming the level.
func runPolicyLevels(ctx context.Context, storeFor RunPolicyStoreFor, orgID, teamID, botID string) ([]runpolicy.Level, error) {
	type scope struct{ id, source string }
	var scopes []scope
	if teamID != "" && botID != "" {
		scopes = append(scopes, scope{runpolicy.BotScopeID(teamID, botID), runpolicy.SourceBot})
	}
	if teamID != "" {
		scopes = append(scopes, scope{runpolicy.TeamScopeID(teamID), runpolicy.SourceTeam})
	}
	if orgID != "" {
		scopes = append(scopes, scope{runpolicy.OrgScopeID(orgID), runpolicy.SourceOrg})
	}
	scopes = append(scopes, scope{runpolicy.ScopePlatform, runpolicy.SourcePlatform})
	levels := make([]runpolicy.Level, 0, len(scopes))
	for _, sc := range scopes {
		rctx, cancel := context.WithTimeout(ctx, platformcfg.FetchTimeout)
		rec, err := storeFor(sc.id).Get(rctx)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("run policy: read the %s level (%s): %w", sc.source, sc.id, err)
		}
		if rec != nil && rec.Policy != nil {
			levels = append(levels, runpolicy.Level{Source: sc.source, Policy: rec.Policy})
		}
	}
	return levels, nil
}

// resolveRunPolicy folds a run's levels into its effective policy.
func resolveRunPolicy(ctx context.Context, storeFor RunPolicyStoreFor, orgID, teamID, botID string) (runpolicy.Resolved, error) {
	levels, err := runPolicyLevels(ctx, storeFor, orgID, teamID, botID)
	if err != nil {
		return runpolicy.Resolved{}, err
	}
	return runpolicy.Resolve(levels...)
}

// PublisherRunPolicyEffective is the run-policy fold the cloud publisher
// stamps on every run it launches (store.Run.RunPolicy). A level that cannot
// be read, or a stored value that does not resolve, does not refuse the
// launch: the run is stamped runpolicy.Unavailable — its human-gate pauses
// park at once, as before the warm window existed — and the warning names
// the cause. The window is a latency choice, not governance; refusing every
// launch on a settings blip would cost more than it protects.
func PublisherRunPolicyEffective(storeFor RunPolicyStoreFor, warnf func(format string, args ...any)) func(ctx context.Context, orgID, teamID, botID string) *store.RunPolicySnapshot {
	return func(ctx context.Context, orgID, teamID, botID string) *store.RunPolicySnapshot {
		res, err := resolveRunPolicy(ctx, storeFor, orgID, teamID, botID)
		if err != nil {
			if warnf != nil {
				warnf("run policy of team %q bot %q unresolved — the run parks its human-gate pauses at once: %v", teamID, botID, err)
			}
			return runpolicy.Unavailable()
		}
		return res.Snapshot()
	}
}
