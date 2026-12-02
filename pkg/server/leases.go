package server

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/SocialGouv/iterion/pkg/lease"
)

// The lease names of the server's singleton nets (pkg/lease), in one place so
// two nets can never campaign for the same name by accident.
const (
	leaseMergeGateSweeper    = "merge-gate-sweeper"
	leaseBoardIssueSync      = "board-issue-sync"
	leaseAssistantWatchSweep = "assistant-watch-sweep"
	leaseForgeTokenRefresh   = "forge-token-refresh"
	leaseOrgPurgeSweeper     = "org-purge-sweeper"
	leasePriceFeedSync       = "price-feed-sync"
	leasePoolSignalSync      = "pool-signal-sync"
	leaseConnectorPollers    = "connector-pollers"
	leaseWarmEvictor         = "warm-evictor"
)

// leasedNets is every name above, with what runs on every replica while that
// net is unelected and whether THIS server starts it. The no-shared-database
// warning takes both its trigger and its text from this value, so the message
// can neither name fewer nets than the server starts — a hand-written list
// naming one net while a second one silently runs on every replica is the hole
// that warning exists to close — nor name one it never starts. A net that
// campaigns without an entry here is caught by the package's own sweep over
// this file (leases_class_test.go).
var leasedNets = []struct {
	// name is the lease name, which is what an operator greps in the lease
	// collection.
	name string
	// what is the work that runs on all replicas at once when the net is not
	// elected on one.
	what string
	// wired is the net's OWN start condition, the same expression its start
	// site evaluates (server_lifecycle.go) — one function, two readers, so the
	// warning cannot drift from what actually starts. A nil predicate makes
	// the net always named rather than invisible, and the class sweep rejects
	// it: silence is the failure mode this registry exists to prevent.
	wired func(*Server) bool
}{
	{leaseMergeGateSweeper, "the merge-gate sweep", (*Server).gateSweepStarts},
	{leaseAssistantWatchSweep, "the assistant run-watch sweep, whose every pass loads each run watching a card, walks its targets and delivers the due episodes once per replica", (*Server).assistantWatchStarts},
	{leaseBoardIssueSync, "the forge→board issue sync, whose every pass then lists EVERY sync-enabled repo's issue window once per replica", (*Server).boardIssueSyncStarts},
	{leaseForgeTokenRefresh, "the forge token refresh sweep, whose every pass refreshes each due OAuth token once per replica — on a forge that rotates refresh tokens the loser ends needs_reauth and writes its stale copy over the winner's", (*Server).forgeTokenRefreshStarts},
	{leaseOrgPurgeSweeper, "the nightly org purge, whose every pass lists and deletes the S3 objects of each run of every org past its grace once per replica — the run batch bounds one replica's pass, not the deployment's", (*Server).orgPurgeStarts},
	{leasePriceFeedSync, "the price-feed refresh sweep, whose every pass re-fetches every due feed's tariff table once per replica and last-write-wins the durable state (ADR-163)", (*Server).priceFeedSyncStarts},
	{leasePoolSignalSync, "the pool-signal sweep, whose every pass probes each attached pool's OAuth entries' usage windows once per replica and last-write-wins the shared readings (ADR-164)", (*Server).poolSignalSyncStarts},
	{leaseConnectorPollers, "the connector pollers, whose every pass calls each due poller's vendor once per replica — the generation fence keeps one tick's writes, but every replica spends the connection's rate limit", (*Server).connectorPollersStart},
	{leaseWarmEvictor, "the warm evictor, whose every pass parks the oldest run held warm in each pool with a backlog once per replica — several replicas park several holds for one waiting launch (ADR-183)", (*Server).warmEvictorStarts},
}

// priceFeedSyncStarts is the price-feed sweep's start condition: both
// tenant stores wired — the cloud shape. Same two readers as
// gateSweepStart.
func (s *Server) priceFeedSyncStarts() bool {
	return s.priceFeedConfigs != nil && s.priceFeedStates != nil
}

// poolSignalSyncStarts is the pool-signal sweep's start condition
// (server_lifecycle.go): the attachment store, the broker, the readings
// ledger, the probe and the oauth store wired — the cloud shape whose
// readings the margin predicate consumes.
func (s *Server) poolSignalSyncStarts() bool {
	return s.credPoolAttachments != nil && s.credPool != nil && s.usageCaps != nil && s.poolUsageProbe != nil && s.oauthStore != nil
}

// forgeTokenRefreshStarts is the forge token refresh sweep's start condition
// (server_lifecycle.go): a forge orchestrator to refresh connections and
// rotate project bots through. Its start site and the lease registry above
// both ask HERE, for the reason gateSweepStart gives.
func (s *Server) forgeTokenRefreshStarts() bool {
	return s.forgeOrchestrator != nil
}

// assistantWatchStarts is the assistant run-watch worker's start condition
// (startAssistantRunWatches): a run service to read and a watch store to
// sweep. Same two readers as gateSweepStart.
func (s *Server) assistantWatchStarts() bool {
	return s.runs != nil && s.assistantWatches != nil
}

// gateSweepStart is the merge-gate sweep's start condition and the store
// capability it scans with: the run store has to list notifiable runs, and the
// sweep's offers need the publish-token and connection stores to post through.
// Its start site (server_lifecycle.go) and the lease registry above both ask
// HERE — a trigger copied beside a start site is how a net ends up named in a
// warning it never earned, or taking the memory lease store in silence.
func (s *Server) gateSweepStart() (gateSweepLister, bool) {
	lister, ok := s.cfg.Store.(gateSweepLister)
	return lister, ok && s.forgePublishTokens != nil && s.forgeConnections != nil
}

// gateSweepStarts is gateSweepStart's verdict alone, the shape the registry
// takes.
func (s *Server) gateSweepStarts() bool {
	_, ok := s.gateSweepStart()
	return ok
}

// boardIssueSyncStarts is the forge→board issue sync's start condition: a
// cloud board to mirror onto and the integration store naming which repos to
// read. Same two readers as gateSweepStart.
func (s *Server) boardIssueSyncStarts() bool {
	return s.cfg.CloudBoardFor != nil && s.forgeIntegrations != nil
}

// leaseHandoverEnv is the operator's override over the handover: a term that
// ends on the work failing gives work up, so the mechanism keeps a greppable
// escape hatch rather than an implicit one. It takes "off" (or "0", "false",
// "no") to disarm it on every net, or a pass count to replace K.
const leaseHandoverEnv = "ITERION_LEASE_HANDOVER"

// leaseHandoverFromEnv reads leaseHandoverEnv. A value that is neither a
// disarming word nor a positive pass count keeps the default and warns naming
// the variable: an operator's explicit choice is never replaced in silence,
// and a typo must not silently disarm a net's cover.
func leaseHandoverFromEnv(getenv func(string) string, warnf func(format string, args ...any)) (off bool, passes int) {
	raw := strings.TrimSpace(getenv(leaseHandoverEnv))
	if raw == "" {
		return false, 0
	}
	switch strings.ToLower(raw) {
	case "off", "0", "false", "no":
		if warnf != nil {
			warnf("leases: %s=%s — no leased net will hand its term over on the work failing; a replica whose egress is broken keeps renewing while every pass fails", leaseHandoverEnv, raw)
		}
		return true, 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		if warnf != nil {
			warnf("leases: %s=%q is neither off nor a positive pass count — keeping the default of %d consecutive failing passes", leaseHandoverEnv, raw, lease.DefaultHandoverPasses)
		}
		return false, 0
	}
	return false, n
}

// newLeaseHealth is the handover policy of ONE leased net: K consecutive
// passes that attempted work and reached nothing end its term, this replica
// backs off so a peer takes the lease, and the fleet circuit breaker stops the
// churn when every peer gives it back just as sick.
//
// One per net, never shared: what it keeps is this replica's reach through
// THAT net's far side, and one policy behind two nets would let a broken forge
// end the board sync's term on the gate sweep's failures.
func (s *Server) newLeaseHealth() *lease.Health {
	return &lease.Health{Passes: s.leaseHandoverPasses, Off: s.leaseHandoverOff}
}

// newReplicaID names this process as a lease owner: the host — the pod name
// under Kubernetes, which is what an operator reads in the lease document —
// plus a random suffix, because two processes on one host (a restart
// overlapping its predecessor, two servers in one test binary) must never
// present the same owner.
func newReplicaID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "iterion"
	}
	var b [6]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read does not fail (Go ≥ 1.24)
	return strings.TrimSpace(host) + "-" + hex.EncodeToString(b[:])
}

// leaseStoreFor picks where the singleton nets campaign: Config.Leases when the
// caller supplied one; else the Mongo store on the cloud run store's database,
// the one store every replica shares; else an in-memory store, which elects
// every process that uses it — right for a single process, and the bug itself
// on N replicas.
//
// The fallback would put the leased nets back on every replica with nothing
// saying so, so a server that starts one warns — and names exactly the ones it
// starts, by the lease names an operator greps, each asked through its own
// start condition (leasedNets.wired). Announcing the fallback on one net's
// signal leaves the others taking it in silence; naming a net this
// configuration never starts sends the operator after work that is not
// running.
//
// It takes the SERVER, not the Config: a net's start condition reads fields
// derived during construction (the publish-token registry the merge-gate sweep
// needs, say), and a Config-shaped copy of those conditions is the thing that
// drifts.
func leaseStoreFor(s *Server, warnf func(format string, args ...any)) lease.Store {
	if s.cfg.Leases != nil {
		return s.cfg.Leases
	}
	if dbs, ok := s.cfg.Store.(interface{ DB() *mongo.Database }); ok && dbs.DB() != nil {
		return lease.NewMongoStore(dbs.DB())
	}
	if s.cfg.Store == nil {
		// No injected run store: the server builds its own filesystem store
		// under the work dir (cmd/iterion's local path leaves Config.Store
		// unset; the cloud path injects the Mongo store). That is one process
		// by construction — the local studio, the desktop — so electing it
		// is right, and the multi-replica warning below would name every
		// leased net that also runs locally (the assistant run-watch sweep)
		// at every boot.
		return lease.NewMemoryStore()
	}
	nets := make([]string, 0, len(leasedNets))
	for _, n := range leasedNets {
		if n.wired == nil || n.wired(s) {
			nets = append(nets, n.name+" ("+n.what+")")
		}
	}
	if len(nets) > 0 && warnf != nil {
		warnf("leases: this configuration wires a leased net and no shared lease store — Config.Leases is unset and the "+
			"run store exposes no database, so every replica elects itself and each leased net it starts runs on all "+
			"of them: %s", strings.Join(nets, "; "))
	}
	return lease.NewMemoryStore()
}
