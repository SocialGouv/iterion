package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/SocialGouv/iterion/pkg/dispatcher/native/boardops"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Valkey-backed implementations of the per-pod state stores (forge CSRF state,
// board-MCP run tokens, auth rate-limit buckets), so the server is horizontally
// scalable: any replica can serve any request. Selected at wiring time when a
// Redis/Valkey backend is configured; otherwise the in-memory impls are used.

// valkeyOpTimeout bounds a single Redis round-trip so a Valkey outage degrades
// (state-not-found / rate-limit-allow) instead of hanging the request.
const valkeyOpTimeout = 3 * time.Second

func valkeyCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), valkeyOpTimeout)
}

// --- forge CSRF state -------------------------------------------------------

const forgeStateKeyPrefix = "iterion:forge:state:"

type valkeyForgeStateStore struct {
	rdb redis.UniversalClient
	ttl time.Duration
}

func newValkeyForgeStateStore(rdb redis.UniversalClient, ttl time.Duration) *valkeyForgeStateStore {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &valkeyForgeStateStore{rdb: rdb, ttl: ttl}
}

func (s *valkeyForgeStateStore) put(p forgePending) error {
	b, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal forge oauth state: %w", err)
	}
	ctx, cancel := valkeyCtx()
	defer cancel()
	// Never log or wrap the state token itself — it authenticates the callback.
	if err := s.rdb.Set(ctx, forgeStateKeyPrefix+p.State, b, s.ttl).Err(); err != nil {
		return fmt.Errorf("persist forge oauth state (provider=%s, team=%s): %w", p.Provider, p.TenantID, err)
	}
	return nil
}

func (s *valkeyForgeStateStore) take(state string) (forgePending, bool) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	// GETDEL is the atomic one-time consume (Redis ≥ 6.2 / Valkey). redis.Nil
	// (missing/expired) or any error → treat as not found.
	b, err := s.rdb.GetDel(ctx, forgeStateKeyPrefix+state).Bytes()
	if err != nil {
		return forgePending{}, false
	}
	var p forgePending
	if json.Unmarshal(b, &p) != nil {
		return forgePending{}, false
	}
	return p, true
}

// --- board-MCP run tokens ---------------------------------------------------

const boardTokenKeyPrefix = "iterion:board:tok:"

type valkeyBoardMCPTokenStore struct {
	rdb    redis.UniversalClient
	logger *iterlog.Logger
}

func newValkeyBoardMCPTokenStore(rdb redis.UniversalClient, logger *iterlog.Logger) *valkeyBoardMCPTokenStore {
	return &valkeyBoardMCPTokenStore{rdb: rdb, logger: logger}
}

// boardTokenPayload is the stored grant. It replaced a bare `[]string` of
// capabilities when the owning ticket had to ride along (so board.create
// over the HTTP transport can auto-stamp parent_id); lookup still accepts
// the legacy array shape written by an older replica mid-rollout.
type boardTokenPayload struct {
	Caps          []string `json:"caps"`
	SourceIssueID string   `json:"src,omitempty"`
	TenantID      string   `json:"tenant_id,omitempty"`
	// Trust carries the run's RunTrust to whichever replica serves the
	// connector facade's call (#2758); absent on a legacy payload, which
	// lookup must read as UNSTATED — the facade fails closed on it.
	Trust       string `json:"trust,omitempty"`
	TrustStated bool   `json:"trust_stated,omitempty"`
	// WorkDir carries the run's working directory for the same reason: the
	// facade's project tier is rooted at THE RUN'S workspace. Absent on a
	// legacy payload reads as "none".
	WorkDir string `json:"work_dir,omitempty"`
}

func (s *valkeyBoardMCPTokenStore) Register(token string, caps []string, sourceIssueID, tenantID string, trust store.RunTrust, trustStated bool, workDir string) error {
	b, err := json.Marshal(boardTokenPayload{
		Caps:          caps,
		SourceIssueID: strings.TrimSpace(sourceIssueID),
		TenantID:      strings.TrimSpace(tenantID),
		Trust:         string(trust),
		TrustStated:   trustStated,
		WorkDir:       workDir,
	})
	if err != nil {
		return fmt.Errorf("marshal board MCP caps: %w", err)
	}
	ctx, cancel := valkeyCtx()
	defer cancel()
	// Redis TTL replaces the in-memory sweep; the run's lifetime cap.
	// Caps are safe to include in the error; the token is not.
	if err := s.rdb.Set(ctx, boardTokenKeyPrefix+token, b, boardMCPDefaultTTL).Err(); err != nil {
		return fmt.Errorf("store board MCP token (caps=%v): %w", caps, err)
	}
	return nil
}

// Revoke is best-effort: the Redis key's boardMCPDefaultTTL is the backstop
// that reaps a missed delete, so a failure is logged (token prefix only —
// the token itself never reaches a log) rather than propagated.
func (s *valkeyBoardMCPTokenStore) Revoke(token string) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	if err := s.rdb.Del(ctx, boardTokenKeyPrefix+token).Err(); err != nil && s.logger != nil {
		prefix := token
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		s.logger.Warn("board MCP: revoke token %s…: %v (best-effort — Redis TTL %s is the backstop)", prefix, err, boardMCPDefaultTTL)
	}
}

// Lookup returns the grant a token carries, false when the key is absent,
// expired (Redis evicted it) or holds a payload no reader accepts.
func (s *valkeyBoardMCPTokenStore) Lookup(token string) (boardMCPGrant, bool) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	b, err := s.rdb.Get(ctx, boardTokenKeyPrefix+token).Bytes()
	if err != nil {
		return boardMCPGrant{}, false
	}
	var payload boardTokenPayload
	if json.Unmarshal(b, &payload) != nil {
		// Legacy shape: a bare capability array (pre-parent_id rollout).
		var caps []string
		if json.Unmarshal(b, &caps) != nil {
			return boardMCPGrant{}, false
		}
		payload.Caps = caps
	}
	grant := boardMCPGrant{
		Capabilities:  boardops.Capabilities{},
		SourceIssueID: payload.SourceIssueID,
		TenantID:      payload.TenantID,
		Trust:         payload.Trust,
		TrustStated:   payload.TrustStated,
		WorkDir:       payload.WorkDir,
	}
	for _, c := range payload.Caps {
		grant.Capabilities[c] = true
	}
	// ExpiresAt left zero: Redis already evicted the key if it lapsed, and the
	// handler's IsZero() check then skips the (redundant) local TTL recheck.
	return grant, true
}

// --- forge-publish run tokens ------------------------------------------------

// forgePublishTokenKeyPrefix keyed a grant by the BEARER itself. Anything that
// can SCAN, MONITOR or read the slowlog reads key NAMES, so that key handed a
// live grant to every one of them. Kept for the dual read below until no grant
// minted under it can still be alive.
const forgePublishTokenKeyPrefix = "iterion:forgepub:tok:"

// forgePublishTokenDigestKeyPrefix keys a grant by the SHA-256 of its bearer:
// the name proves nothing a holder of the keyspace can present.
const forgePublishTokenDigestKeyPrefix = "iterion:forgepub:tokd:"

// forgePublishUnboundTokenKeyPrefix keys a grant bound to no pull request
// (ForgePublishGrant.NoPullRequest) by the SHA-256 of its bearer, apart from
// every other grant. The binding is a field a build older than it does not
// know: decoding the record, that build would read the zero value — a
// pull-request launch's grant — and honour it on the review, the merge-gate
// status and the pull-request read while replicas of two versions share the
// store. Under this prefix an older build finds no grant at all, so it
// answers "unknown token": the binding fails closed for every reader that
// cannot honour it.
const forgePublishUnboundTokenKeyPrefix = "iterion:forgepub:tokn:"

// forgePublishTokenKey is where a grant minted by this build lives.
func forgePublishTokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return forgePublishTokenDigestKeyPrefix + hex.EncodeToString(sum[:])
}

// forgePublishUnboundTokenKey is where a grant bound to no pull request lives.
func forgePublishUnboundTokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return forgePublishUnboundTokenKeyPrefix + hex.EncodeToString(sum[:])
}

// forgePublishRegisterKey is the key Register writes g under: the unbound
// namespace for a grant bound to no pull request, the digest key otherwise.
func forgePublishRegisterKey(token string, g ForgePublishGrant) string {
	if g.NoPullRequest {
		return forgePublishUnboundTokenKey(token)
	}
	return forgePublishTokenKey(token)
}

// bindStoredGrant applies what the key a grant was read from says of it: a
// record under the unbound namespace is bound to no pull request whatever its
// body carries — the namespace is the binding older builds cannot miss, and
// the body must not be able to contradict it.
func bindStoredGrant(key string, g *ForgePublishGrant) {
	if strings.HasPrefix(key, forgePublishUnboundTokenKeyPrefix) {
		g.NoPullRequest = true
	}
}

// forgePublishTokenKeys are the keys a grant can live under, in READ order:
// the digest key, the unbound key (a grant bound to no pull request), then
// the legacy key whose name was the bearer. The legacy read is the cutover's
// bridge — a grant minted by a previous build stays usable for at most one
// grant TTL (forgePublishDefaultTTL: 9 days, the retry window plus a margin),
// after which no legacy key can exist and that read can go. Every reader,
// writer and reaper of a grant goes through this one list, so the keys cannot
// drift apart.
func forgePublishTokenKeys(token string) []string {
	return []string{forgePublishTokenKey(token), forgePublishUnboundTokenKey(token), forgePublishTokenKeyPrefix + token}
}

// valkeyForgePublishTokenStore shares per-run forge-publish grants across
// server replicas (the run's POST is load-balanced to any pod while the
// grant was minted at launch time elsewhere).
type valkeyForgePublishTokenStore struct {
	rdb    redis.UniversalClient
	logger *iterlog.Logger
}

func newValkeyForgePublishTokenStore(rdb redis.UniversalClient, logger *iterlog.Logger) *valkeyForgePublishTokenStore {
	return &valkeyForgePublishTokenStore{rdb: rdb, logger: logger}
}

func (s *valkeyForgePublishTokenStore) Register(token string, g ForgePublishGrant) error {
	b, err := json.Marshal(g)
	if err != nil {
		return fmt.Errorf("marshal forge publish grant: %w", err)
	}
	ctx, cancel := valkeyCtx()
	defer cancel()
	// Redis TTL replaces the in-memory sweep. The grant is safe to name in
	// the error (team/conn/repo); the token is not.
	if err := s.rdb.Set(ctx, forgePublishRegisterKey(token, g), b, forgePublishDefaultTTL).Err(); err != nil {
		return fmt.Errorf("store forge publish token (repo=%s): %w", g.Repo, err)
	}
	return nil
}

// Revoke is best-effort: the Redis TTL is the backstop that reaps a missed
// delete, so a failure is logged (token prefix only) rather than propagated.
func (s *valkeyForgePublishTokenStore) Revoke(token string) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	// Both keys: a grant minted before the digest cutover lives under the
	// legacy one, and a revoke that missed it would leave it usable.
	if err := s.rdb.Del(ctx, forgePublishTokenKeys(token)...).Err(); err != nil && s.logger != nil {
		prefix := token
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		s.logger.Warn("forge publish: revoke token %s…: %v (best-effort — Redis TTL %s is the backstop)", prefix, err, forgePublishDefaultTTL)
	}
}

// expireIn shortens the key's TTL. ExpireLT, so a call can only bring the
// expiry forward — never extend a grant that was already reaped or shortened.
// Best-effort like Revoke: the original TTL is the backstop.
func (s *valkeyForgePublishTokenStore) expireIn(token string, d time.Duration) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	// ExpireLT on a key that does not exist is a no-op, so both keys of the
	// cutover are named and whichever holds the grant is shortened.
	for _, key := range forgePublishTokenKeys(token) {
		if err := s.rdb.ExpireLT(ctx, key, d).Err(); err != nil && s.logger != nil {
			prefix := token
			if len(prefix) > 8 {
				prefix = prefix[:8]
			}
			s.logger.Warn("forge publish: shorten token %s… to %s: %v (best-effort — Redis TTL %s is the backstop)", prefix, d, err, forgePublishDefaultTTL)
		}
	}
}

// update is a read-modify-write under WATCH: the write is SET XX KEEPTTL, so
// a grant that expired or was revoked meanwhile is not re-created and its
// expiry is not pushed out, and a concurrent write to the same grant makes
// the transaction retry rather than be overwritten.
func (s *valkeyForgePublishTokenStore) update(token string, fn func(*ForgePublishGrant)) (bool, error) {
	// In read order, one transaction per key: a grant lives under exactly one
	// of them (Register writes one, forgePublishRegisterKey), so a miss on a
	// key is not an absent grant until the last key misses too.
	for _, key := range forgePublishTokenKeys(token) {
		found, err := s.updateKey(key, fn)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func (s *valkeyForgePublishTokenStore) updateKey(key string, fn func(*ForgePublishGrant)) (bool, error) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	found := false
	txf := func(tx *redis.Tx) error {
		b, err := tx.Get(ctx, key).Bytes()
		if err == redis.Nil {
			found = false
			return nil
		}
		if err != nil {
			return err
		}
		var g ForgePublishGrant
		if err := json.Unmarshal(b, &g); err != nil {
			return fmt.Errorf("decode forge publish grant: %w", err)
		}
		bindStoredGrant(key, &g)
		fn(&g)
		out, err := mergeGrantJSON(b, g)
		if err != nil {
			return fmt.Errorf("encode forge publish grant: %w", err)
		}
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.SetArgs(ctx, key, out, redis.SetArgs{Mode: "XX", KeepTTL: true})
			return nil
		})
		if err == redis.Nil { // XX: the grant is gone
			found = false
			return nil
		}
		found = err == nil
		return err
	}
	for attempt := 0; attempt < grantUpdateAttempts; attempt++ {
		err := s.rdb.Watch(ctx, txf, key)
		if err == redis.TxFailedErr {
			// The grant changed under us: read it again, after a randomized
			// pause, so a burst of writers on one grant (concurrent claims and
			// releases of one run) spreads out instead of colliding again.
			if !grantUpdateBackoff(ctx, attempt) {
				break
			}
			continue
		}
		if err != nil {
			return false, fmt.Errorf("update forge publish grant: %w", err)
		}
		return found, nil
	}
	return false, fmt.Errorf("update forge publish grant: still contended after %d attempts within %s", grantUpdateAttempts, valkeyOpTimeout)
}

// grantUpdateAttempts bounds a grant's optimistic read-modify-write. A claim
// or a release that gives up leaves the grant wrong (a release lost keeps a
// slot and turns a retriable refusal into a repeat), so the budget outlasts
// any burst one run's calls can make; valkeyOpTimeout bounds it in time.
const grantUpdateAttempts = 16

// grantUpdateBackoff sleeps a random 0..2^min(attempt,6) ms before the next
// attempt, and reports false once ctx's deadline leaves no room for it.
func grantUpdateBackoff(ctx context.Context, attempt int) bool {
	ceiling := time.Duration(1<<min(attempt, 6)) * time.Millisecond
	t := time.NewTimer(rand.N(ceiling) + time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// mergeGrantJSON writes g over the stored blob raw, keeping the keys this
// build does not know: a newer build may carry a field this one would
// otherwise erase on its first read-modify-write. The keys this build owns are
// taken from g — present when set, removed when g omits them.
func mergeGrantJSON(raw []byte, g ForgePublishGrant) ([]byte, error) {
	stored := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	mine := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &mine); err != nil {
		return nil, err
	}
	for _, key := range forgePublishGrantKeys {
		if v, ok := mine[key]; ok {
			stored[key] = v
		} else {
			delete(stored, key)
		}
	}
	return json.Marshal(stored)
}

// forgePublishGrantKeys are the JSON keys ForgePublishGrant owns; a test pins
// the list to the struct's tags.
var forgePublishGrantKeys = []string{"team_id", "connection_id", "repo", "bot", "capabilities", "dispatch_workflow", "no_pull_request", "dispatches", "schedule_id", "repo_integration_id", "alert_dismissals", "review_bots", "review_launches", "verdict", "refusal", "deferred", "shared", "cut_back"}

func (s *valkeyForgePublishTokenStore) lookup(token string) (ForgePublishGrant, bool) {
	ctx, cancel := valkeyCtx()
	defer cancel()
	for _, key := range forgePublishTokenKeys(token) {
		b, err := s.rdb.Get(ctx, key).Bytes()
		if err != nil {
			continue
		}
		var g ForgePublishGrant
		if json.Unmarshal(b, &g) != nil {
			return ForgePublishGrant{}, false
		}
		bindStoredGrant(key, &g)
		// ExpiresAt left zero: Redis already evicted the key if it lapsed.
		return g, true
	}
	return ForgePublishGrant{}, false
}

// --- auth rate limit (atomic token bucket) ----------------------------------

const rateLimitKeyPrefix = "iterion:rl:"

// rateLimitScript is an atomic token-bucket: refill by elapsed*rate (capped at
// burst), take one token if available, persist {tokens,last} with a TTL, and
// return {allowed, retry_ms}. Atomic across replicas (single EVAL).
var rateLimitScript = redis.NewScript(`
local key   = KEYS[1]
local rate  = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local now   = tonumber(ARGV[3])
local ttl   = tonumber(ARGV[4])
local d = redis.call('HMGET', key, 'tokens', 'last')
local tokens = tonumber(d[1])
local last   = tonumber(d[2])
if tokens == nil then tokens = burst; last = now end
local elapsed = (now - last) / 1000.0
if elapsed > 0 then
  tokens = math.min(burst, tokens + elapsed * rate)
  last = now
end
local allowed = 0
local retry = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  retry = math.ceil((1 - tokens) / rate * 1000) + 100
end
redis.call('HSET', key, 'tokens', tokens, 'last', last)
redis.call('PEXPIRE', key, ttl)
return {allowed, retry}
`)

// refundScript gives one token back to the bucket allow took one from
// (#1726): refill by elapsed*rate (capped at burst), add one (capped at
// burst), persist. A key the limiter no longer holds — expired, never
// written — is left alone: a fresh bucket starts full anyway, and
// recreating one to hand it a token would mint budget out of nothing.
// Same ARGV order as rateLimitScript.
var refundScript = redis.NewScript(`
local key   = KEYS[1]
local rate  = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local now   = tonumber(ARGV[3])
local ttl   = tonumber(ARGV[4])
local d = redis.call('HMGET', key, 'tokens', 'last')
local tokens = tonumber(d[1])
local last   = tonumber(d[2])
if tokens == nil then return 0 end
local elapsed = (now - last) / 1000.0
if elapsed > 0 then
  tokens = math.min(burst, tokens + elapsed * rate)
  last = now
end
tokens = math.min(burst, tokens + 1)
redis.call('HSET', key, 'tokens', tokens, 'last', last)
redis.call('PEXPIRE', key, ttl)
return 1
`)

type valkeyAuthRateLimiter struct {
	rdb redis.UniversalClient
	now func() time.Time
}

func newValkeyAuthRateLimiter(rdb redis.UniversalClient) *valkeyAuthRateLimiter {
	return &valkeyAuthRateLimiter{rdb: rdb, now: time.Now}
}

// allow runs the token bucket and returns Valkey's error, or a reply it
// cannot read, as an error: the caller (Server.rateLimit) decides what an
// unanswered limiter means, and counts it.
func (r *valkeyAuthRateLimiter) allow(key string, cfg authBucketCfg) (bool, time.Duration, error) {
	if cfg.rate <= 0 {
		return true, 0, nil
	}
	ctx, cancel := valkeyCtx()
	defer cancel()
	// Key TTL = time to refill a full bucket + 1s margin, so idle keys self-evict.
	ttlMs := int64(cfg.burst/cfg.rate*1000) + 1000
	res, err := rateLimitScript.Run(ctx, r.rdb, []string{rateLimitKeyPrefix + key},
		cfg.rate, cfg.burst, r.now().UnixMilli(), ttlMs).Result()
	if err != nil {
		return false, 0, fmt.Errorf("valkey rate limit script: %w", err)
	}
	arr, ok := res.([]any)
	if !ok || len(arr) != 2 {
		return false, 0, fmt.Errorf("valkey rate limit script: unexpected reply %T %v", res, res)
	}
	allowed, okA := arr[0].(int64)
	retryMs, okR := arr[1].(int64)
	if !okA || !okR {
		return false, 0, fmt.Errorf("valkey rate limit script: unexpected reply elements %T, %T", arr[0], arr[1])
	}
	if allowed == 1 {
		return true, 0, nil
	}
	return false, time.Duration(retryMs) * time.Millisecond, nil
}

// refund gives one token back to the named bucket (see refundScript). An
// error talking to Valkey is swallowed — the same fail-open direction the
// limiter's allow takes on a blip, and a missed refund only over-charges
// the org's per-minute budget, never under-charges it.
func (r *valkeyAuthRateLimiter) refund(key string, cfg authBucketCfg) {
	if cfg.rate <= 0 {
		return
	}
	ctx, cancel := valkeyCtx()
	defer cancel()
	ttlMs := int64(cfg.burst/cfg.rate*1000) + 1000
	_, _ = refundScript.Run(ctx, r.rdb, []string{rateLimitKeyPrefix + key},
		cfg.rate, cfg.burst, r.now().UnixMilli(), ttlMs).Result()
}
