package identity

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryStore is an in-process Store backed by maps. It is the
// reference implementation used by tests in pkg/auth and pkg/server
// — keep its semantics in lock-step with mongo.go.
type MemoryStore struct {
	mu          sync.RWMutex
	users       map[string]User            // id → user
	emails      map[string]string          // normalized email → user id
	held        map[string]string          // every address in an email_history → user id
	orgs        map[string]Org             // id → org
	orgSlugs    map[string]string          // slug → org id
	orgMem      map[string]OrgMembership   // user_id|org_id → org membership
	teams       map[string]Team            // id → team
	teamSlugs   map[string]string          // slug → team id
	memberships map[string]Membership      // user_id|team_id → membership
	invitations map[string]Invitation      // id → invitation
	invHash     map[string]string          // token_hash → invitation id
	oidc        map[string]OIDCLink        // provider|provider_user_id → link
	oidcByUser  map[string]map[string]bool // user_id → set of provider|provider_user_id keys
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		users:       make(map[string]User),
		emails:      make(map[string]string),
		held:        make(map[string]string),
		orgs:        make(map[string]Org),
		orgSlugs:    make(map[string]string),
		orgMem:      make(map[string]OrgMembership),
		teams:       make(map[string]Team),
		teamSlugs:   make(map[string]string),
		memberships: make(map[string]Membership),
		invitations: make(map[string]Invitation),
		invHash:     make(map[string]string),
		oidc:        make(map[string]OIDCLink),
		oidcByUser:  make(map[string]map[string]bool),
	}
}

func memberKey(userID, teamID string) string   { return userID + "|" + teamID }
func orgMemberKey(userID, orgID string) string { return userID + "|" + orgID }
func oidcKey(provider, sub string) string      { return provider + "|" + sub }

func (m *MemoryStore) CreateUser(_ context.Context, u User) (User, error) {
	if IsErasedEmail(u.Email) {
		return User{}, ErrReservedEmail
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.users[u.ID]; exists {
		// Mongo's duplicate _id, which CreateUser maps with every duplicate key.
		return User{}, ErrEmailAlreadyTaken
	}
	email := NormalizeEmail(u.Email)
	history := createdEmailHistory(u)
	for _, a := range history {
		if m.addressHeldByOther(a, u.ID) {
			return User{}, ErrEmailAlreadyTaken
		}
	}
	u.Email = email
	u.EmailHistory = history
	m.users[u.ID] = u
	m.emails[email] = u.ID
	for _, a := range history {
		m.held[a] = u.ID
	}
	return u, nil
}

// addressHeldByOther reports whether an account other than id holds addr,
// as its current address or in its history — the memory reading of
// email_unique and email_history_unique together. Callers hold the lock.
func (m *MemoryStore) addressHeldByOther(addr, id string) bool {
	if holder, ok := m.emails[addr]; ok && holder != id {
		return true
	}
	if holder, ok := m.held[addr]; ok && holder != id {
		return true
	}
	return false
}

func (m *MemoryStore) GetUser(_ context.Context, id string) (User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}

func (m *MemoryStore) GetUserByEmail(_ context.Context, email string) (User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.emails[NormalizeEmail(email)]
	if !ok {
		return User{}, ErrNotFound
	}
	return m.users[id], nil
}

func (m *MemoryStore) GetUserHoldingEmail(_ context.Context, email string) (User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	email = NormalizeEmail(email)
	id, ok := m.emails[email]
	if !ok {
		id, ok = m.held[email]
	}
	if !ok {
		return User{}, ErrNotFound
	}
	return m.users[id], nil
}

func (m *MemoryStore) GetUsersByIDs(_ context.Context, ids []string) (map[string]User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return getByIDs(m.users, ids), nil
}

func (m *MemoryStore) UpdateUser(_ context.Context, u User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.users[u.ID]
	if !ok {
		return ErrNotFound
	}
	newEmail := NormalizeEmail(u.Email)
	if m.addressHeldByOther(newEmail, u.ID) {
		return ErrEmailAlreadyTaken
	}
	for _, a := range u.EmailHistory {
		if m.addressHeldByOther(a, u.ID) {
			return ErrEmailAlreadyTaken
		}
	}
	if newEmail != cur.Email {
		delete(m.emails, cur.Email)
		m.emails[newEmail] = u.ID
	}
	for _, a := range cur.EmailHistory {
		delete(m.held, a)
	}
	for _, a := range u.EmailHistory {
		m.held[a] = u.ID
	}
	u.Email = newEmail
	m.users[u.ID] = u
	return nil
}

// PatchUser mirrors the Mongo $set and its filter: only the named fields
// move, and the precondition is read under the same write lock the race
// would want, so a deactivation or an erasure committed between a caller's
// read and its write refuses the write instead of being reverted by it.
func (m *MemoryStore) PatchUser(_ context.Context, id string, p UserPatch) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := p.validate(); err != nil {
		return User{}, err
	}
	cur, ok := m.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	if err := p.precondition(cur); err != nil {
		return User{}, err
	}
	if p.Empty() {
		return cur, nil
	}
	if to, from, ok := p.newEmail(); ok {
		if m.addressHeldByOther(to, id) {
			return User{}, ErrEmailAlreadyTaken
		}
		delete(m.emails, cur.Email)
		m.emails[to] = id
		cur.Email = to
		cur.EmailHistory = addEmailHistory(cur.EmailHistory, from, to)
		m.held[from] = id
		m.held[to] = id
	}
	if p.Name != nil {
		cur.Name = *p.Name
	}
	if p.PasswordHash != nil {
		cur.PasswordHash = *p.PasswordHash
	}
	if p.Status != nil {
		cur.Status = *p.Status
	}
	if p.IsSuperAdmin != nil {
		cur.IsSuperAdmin = *p.IsSuperAdmin
	}
	if p.DefaultTeamID != nil {
		cur.DefaultTeamID = *p.DefaultTeamID
	}
	if p.DefaultOrgID != nil {
		cur.DefaultOrgID = *p.DefaultOrgID
	}
	if p.GitHubOrgs != nil {
		// Copied, not aliased: Mongo stores a marshalled snapshot, and a
		// caller that kept the slice must not be able to edit the store. The
		// copy starts non-nil so an explicit clear reads back as an empty
		// list here too, the way a decoded `$set` of `[]` does.
		cur.GitHubOrgs = append(make([]string, 0, len(*p.GitHubOrgs)), (*p.GitHubOrgs)...)
	}
	if p.LastLoginAt != nil {
		at := *p.LastLoginAt
		cur.LastLoginAt = &at
	}
	if p.Lockout != nil {
		cur.FailedLogins = p.Lockout.FailedLogins
		cur.LockedUntil = nil
		if p.Lockout.LockedUntil != nil {
			until := *p.Lockout.LockedUntil
			cur.LockedUntil = &until
		}
	}
	cur.UpdatedAt = time.Now().UTC()
	m.users[id] = cur
	return cur, nil
}

// MarkUserErased sets the erased status and keeps every other field — see
// Store.MarkUserErased.
func (m *MemoryStore) MarkUserErased(_ context.Context, id string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	if cur.Status == UserStatusErased {
		return cur, nil
	}
	cur.Status = UserStatusErased
	cur.UpdatedAt = time.Now().UTC()
	m.users[id] = cur
	return cur, nil
}

// EraseUser anonymizes the row under its marker — see Store.EraseUser; the
// Mongo twin spells the same fields as one update (eraseUserUpdate).
func (m *MemoryStore) EraseUser(_ context.Context, id string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	marker := ErasedEmail(id)
	if cur.Email == marker {
		return cur, nil
	}
	if holder, taken := m.emails[marker]; taken && holder != id {
		return User{}, ErrEmailAlreadyTaken
	}
	delete(m.emails, cur.Email)
	for _, a := range cur.EmailHistory {
		if m.held[a] == id {
			delete(m.held, a)
		}
	}
	m.users[id] = erasedUser(cur, marker, time.Now().UTC())
	m.emails[marker] = id
	return m.users[id], nil
}

// erasedUser is the row u becomes once erased: what EraseUser keeps and
// clears, as one function both twins' tests compare against.
func erasedUser(u User, marker string, at time.Time) User {
	return User{
		ID:        u.ID,
		Email:     marker,
		Status:    UserStatusErased,
		CreatedAt: u.CreatedAt,
		UpdatedAt: at,
	}
}

// getByIDs collects the entries of m matching ids into a fresh map.
// Missing ids are simply absent — the bulk analogue of a per-id
// ErrNotFound. Callers must hold the store's read lock. Shared by the
// MemoryStore Get*ByIDs methods.
func getByIDs[T any](m map[string]T, ids []string) map[string]T {
	out := make(map[string]T, len(ids))
	for _, id := range ids {
		if v, ok := m[id]; ok {
			out[id] = v
		}
	}
	return out
}

// createdBefore is the paged lists' total order — created_at, then id —
// the Mongo twin's (mongoutil.FindPageSorted): consecutive pages agree on
// where rows tied on created_at sit.
func createdBefore(a time.Time, aID string, b time.Time, bID string) bool {
	if !a.Equal(b) {
		return a.Before(b)
	}
	return aID < bID
}

// paginate applies a Page's offset/limit to items, clamping limit to a
// default of 50 and offset to a non-negative in-range value. Shared by
// every MemoryStore List* method.
func paginate[T any](items []T, page Page) []T {
	limit := page.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := page.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return nil
	}
	end := offset + limit
	if end < offset || end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

func (m *MemoryStore) ListUsers(_ context.Context, f UserFilter) ([]User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Normalized once, not per user: the predicate is called for every row
	// in the store.
	q := normalizeUserQuery(f.Query)
	users := make([]User, 0, len(m.users))
	for _, u := range m.users {
		if !matchesUserQuery(u, q) {
			continue
		}
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool {
		return createdBefore(users[i].CreatedAt, users[i].ID, users[j].CreatedAt, users[j].ID)
	})
	return paginate(users, f.Page), nil
}

// maxUserQueryLen bounds the email arm at the STORE's limit, not at a
// product rule nothing enforces.
//
// MongoDB refuses a regex pattern past ~32 KB. QuoteMeta at most doubles the
// input, so 16 000 bytes can never produce a pattern the server rejects, and
// both stores stay on one answer instead of one erroring while the other
// returns a clean page.
//
// It is deliberately NOT 254 (the RFC 5321 address cap): nothing in this
// codebase enforces that cap on write — `NormalizeEmail` only lowercases and
// trims, and no CreateUser path checks a length — so a 292-byte address is
// storable today, and a read cap of 254 would make such an account
// unfindable by its own address through the only tool an operator has.
// A read cap cannot create an invariant; it can only hide rows. (Lowercasing
// is not length-preserving either — a Kelvin sign shrinks by two bytes — so
// a tight cap would apply to a length the operator never typed.)
const maxUserQueryLen = 16000

// userQuery is UserFilter.Query split into the forms its arms compare
// against, so none is recomputed per row.
//
// The two arms differ on purpose: an email is case-insensitive by
// construction (the unique index is on the normalized form) but an id is an
// opaque token, and lower-casing it before comparing would make an id
// containing an upper-case byte unfindable by its own id.
type userQuery struct {
	id            string // the trimmed query, compared verbatim
	emailPrefix   string // the normalized query
	matchesAllRow bool   // an empty query selects every user
	// emailArmOff marks a prefix no email can carry — one holding a NUL,
	// or longer than an address may be. MongoDB REFUSES both as a pattern
	// ("cannot contain an embedded null byte", "pattern string is longer
	// than the limit"), while a Go predicate would happily answer "no
	// match": the same query would error on one store and return an empty
	// page on the other. The id arm stays live — a NUL is legal in a BSON
	// _id, so `_id: "a\x00b"` is a perfectly good lookup.
	emailArmOff bool
}

func normalizeUserQuery(raw string) userQuery {
	q := strings.TrimSpace(raw)
	if q == "" {
		return userQuery{matchesAllRow: true}
	}
	e := NormalizeEmail(q)
	if strings.IndexByte(e, 0) >= 0 || len(e) > maxUserQueryLen {
		return userQuery{id: q, emailArmOff: true}
	}
	return userQuery{id: q, emailPrefix: e}
}

// matchesUserQuery is UserFilter.Query's predicate, stated once so this
// store and the Mongo `$or` cannot drift apart in meaning.
func matchesUserQuery(u User, q userQuery) bool {
	if q.matchesAllRow {
		return true
	}
	if u.ID == q.id {
		return true
	}
	if q.emailArmOff {
		return false
	}
	return strings.HasPrefix(NormalizeEmail(u.Email), q.emailPrefix)
}

func (m *MemoryStore) UserCount(_ context.Context) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return int64(len(m.users)), nil
}

func (m *MemoryStore) CreateTeam(_ context.Context, t Team) (Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teamSlugs[t.Slug]; ok {
		return Team{}, ErrSlugAlreadyTaken
	}
	// The one-team-per-pool invariant at create time, same as PatchTeam.
	if t.RunnerPool != "" {
		for _, other := range m.teams {
			if other.ID != t.ID && other.RunnerPool == t.RunnerPool {
				return Team{}, ErrRunnerPoolHeld
			}
		}
	}
	m.teams[t.ID] = t
	m.teamSlugs[t.Slug] = t.ID
	return t, nil
}

func (m *MemoryStore) GetTeam(_ context.Context, id string) (Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.teams[id]
	if !ok {
		return Team{}, ErrNotFound
	}
	return t, nil
}

func (m *MemoryStore) DeleteTeam(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.teams[id]
	if !ok {
		return ErrNotFound
	}
	delete(m.teams, id)
	delete(m.teamSlugs, t.Slug)
	return nil
}

func (m *MemoryStore) GetTeamBySlug(_ context.Context, slug string) (Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.teamSlugs[slug]
	if !ok {
		return Team{}, ErrNotFound
	}
	return m.teams[id], nil
}

// GetTeamByRunnerPool implements Store.
func (m *MemoryStore) GetTeamByRunnerPool(_ context.Context, pool string) (Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, t := range m.teams {
		if t.RunnerPool == pool {
			return t, nil
		}
	}
	return Team{}, ErrNotFound
}

func (m *MemoryStore) GetTeamsByIDs(_ context.Context, ids []string) (map[string]Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return getByIDs(m.teams, ids), nil
}

func (m *MemoryStore) UpdateTeam(_ context.Context, t Team) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.teams[t.ID]
	if !ok {
		return ErrNotFound
	}
	if cur.Slug != t.Slug {
		if _, taken := m.teamSlugs[t.Slug]; taken {
			return ErrSlugAlreadyTaken
		}
		delete(m.teamSlugs, cur.Slug)
		m.teamSlugs[t.Slug] = t.ID
	}
	m.teams[t.ID] = t
	return nil
}

// PatchTeam mirrors the Mongo $set: only the named fields move, so two
// concurrent editors of different fields cannot undo each other.
func (m *MemoryStore) PatchTeam(_ context.Context, id string, p TeamPatch) (Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.teams[id]
	if !ok {
		return Team{}, ErrNotFound
	}
	// The one-team-per-pool invariant at the store level (under the same
	// write lock the race would want): only one team may hold a pool.
	if p.RunnerPool != nil && *p.RunnerPool != "" && cur.RunnerPool != *p.RunnerPool {
		for _, other := range m.teams {
			if other.ID != id && other.RunnerPool == *p.RunnerPool {
				return Team{}, ErrRunnerPoolHeld
			}
		}
	}
	if p.Slug != nil && *p.Slug != cur.Slug {
		if _, taken := m.teamSlugs[*p.Slug]; taken {
			return Team{}, ErrSlugAlreadyTaken
		}
		delete(m.teamSlugs, cur.Slug)
		m.teamSlugs[*p.Slug] = id
		cur.Slug = *p.Slug
	}
	if p.Name != nil {
		cur.Name = *p.Name
	}
	if p.Status != nil {
		cur.Status = *p.Status
		if *p.Status == TeamStatusSuspended {
			now := time.Now().UTC()
			cur.SuspendedAt = &now
			cur.SuspendedBy = p.SuspendedBy
			cur.SuspendReason = p.SuspendReason
		} else {
			cur.SuspendedAt = nil
			cur.SuspendedBy = ""
			cur.SuspendReason = ""
		}
	}
	if p.RunnerPool != nil {
		cur.RunnerPool = *p.RunnerPool
	}
	if p.LLMFallback != nil {
		cur.LLMFallback = *p.LLMFallback
	}
	if p.RunVisibility != nil {
		cur.RunVisibility = *p.RunVisibility
	}
	if p.OrgID != nil {
		cur.OrgID = *p.OrgID
	}
	if p.MaxConcurrentRuns != nil {
		cur.MaxConcurrentRuns = *p.MaxConcurrentRuns
	}
	if p.LaunchRatePerMin != nil {
		cur.LaunchRatePerMin = *p.LaunchRatePerMin
	}
	if p.MonthlyRunQuota != nil {
		cur.MonthlyRunQuota = *p.MonthlyRunQuota
	}
	if p.MonthlyCostCapUSD != nil {
		cur.MonthlyCostCapUSD = *p.MonthlyCostCapUSD
	}
	if p.MaxConcurrentRunsOverride != nil {
		cur.MaxConcurrentRunsOverride = *p.MaxConcurrentRunsOverride
	}
	if p.LaunchRatePerMinOverride != nil {
		cur.LaunchRatePerMinOverride = *p.LaunchRatePerMinOverride
	}
	cur.UpdatedAt = time.Now().UTC()
	m.teams[id] = cur
	return cur, nil
}

func (m *MemoryStore) ListTeams(_ context.Context, page Page) ([]Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	teams := make([]Team, 0, len(m.teams))
	for _, t := range m.teams {
		teams = append(teams, t)
	}
	sort.Slice(teams, func(i, j int) bool {
		return createdBefore(teams[i].CreatedAt, teams[i].ID, teams[j].CreatedAt, teams[j].ID)
	})
	return paginate(teams, page), nil
}

func (m *MemoryStore) ListTeamsByOrg(_ context.Context, orgID string) ([]Team, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Team
	for _, t := range m.teams {
		if t.OrgID == orgID {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) CreateOrg(_ context.Context, o Org) (Org, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.orgSlugs[o.Slug]; ok {
		return Org{}, ErrOrgSlugAlreadyTaken
	}
	m.orgs[o.ID] = o
	m.orgSlugs[o.Slug] = o.ID
	return o, nil
}

func (m *MemoryStore) GetOrg(_ context.Context, id string) (Org, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	o, ok := m.orgs[id]
	if !ok {
		return Org{}, ErrNotFound
	}
	return o, nil
}

func (m *MemoryStore) GetOrgBySlug(_ context.Context, slug string) (Org, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.orgSlugs[slug]
	if !ok {
		return Org{}, ErrNotFound
	}
	return m.orgs[id], nil
}

func (m *MemoryStore) GetOrgsByIDs(_ context.Context, ids []string) (map[string]Org, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return getByIDs(m.orgs, ids), nil
}

func (m *MemoryStore) UpdateOrg(_ context.Context, o Org) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.orgs[o.ID]
	if !ok {
		return ErrNotFound
	}
	if cur.Slug != o.Slug {
		if _, taken := m.orgSlugs[o.Slug]; taken {
			return ErrOrgSlugAlreadyTaken
		}
		delete(m.orgSlugs, cur.Slug)
		m.orgSlugs[o.Slug] = o.ID
	}
	m.orgs[o.ID] = o
	return nil
}

// PatchOrg mirrors the Mongo $set — see PatchTeam.
func (m *MemoryStore) PatchOrg(_ context.Context, id string, p OrgPatch) (Org, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.orgs[id]
	if !ok {
		return Org{}, ErrNotFound
	}
	if p.Slug != nil && *p.Slug != cur.Slug {
		if _, taken := m.orgSlugs[*p.Slug]; taken {
			return Org{}, ErrOrgSlugAlreadyTaken
		}
		delete(m.orgSlugs, cur.Slug)
		m.orgSlugs[*p.Slug] = id
		cur.Slug = *p.Slug
	}
	if p.Name != nil {
		cur.Name = *p.Name
	}
	if p.RequireProvisionApproval != nil {
		cur.RequireProvisionApproval = *p.RequireProvisionApproval
	}
	if p.ProvisionApprovalScope != nil {
		cur.ProvisionApprovalScope = *p.ProvisionApprovalScope
	}
	if p.CredentialAudience != nil {
		cur.CredentialAudience = *p.CredentialAudience
	}
	cur.UpdatedAt = time.Now().UTC()
	m.orgs[id] = cur
	return cur, nil
}

func (m *MemoryStore) ListOrgsPendingPurge(_ context.Context, before time.Time) ([]Org, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Org
	for _, o := range m.orgs {
		if o.EffectiveStatus() == TeamStatusPendingDeletion && o.PurgeAfter != nil && !o.PurgeAfter.After(before) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *MemoryStore) DeleteOrg(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orgs[id]
	if !ok {
		return ErrNotFound
	}
	delete(m.orgs, id)
	delete(m.orgSlugs, o.Slug)
	return nil
}

func (m *MemoryStore) ListOrgs(_ context.Context, page Page) ([]Org, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	orgs := make([]Org, 0, len(m.orgs))
	for _, o := range m.orgs {
		orgs = append(orgs, o)
	}
	sort.Slice(orgs, func(i, j int) bool {
		return createdBefore(orgs[i].CreatedAt, orgs[i].ID, orgs[j].CreatedAt, orgs[j].ID)
	})
	return paginate(orgs, page), nil
}

func (m *MemoryStore) UpsertOrgMembership(_ context.Context, om OrgMembership) error {
	if !om.Role.Valid() {
		return ErrInvalidRole
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgMem[orgMemberKey(om.UserID, om.OrgID)] = om
	return nil
}

func (m *MemoryStore) GetOrgMembership(_ context.Context, userID, orgID string) (OrgMembership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	om, ok := m.orgMem[orgMemberKey(userID, orgID)]
	if !ok {
		return OrgMembership{}, ErrNotFound
	}
	return om, nil
}

func (m *MemoryStore) DeleteOrgMembership(_ context.Context, userID, orgID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.orgMem, orgMemberKey(userID, orgID))
	return nil
}

func (m *MemoryStore) ListOrgMembershipsByUser(_ context.Context, userID string) ([]OrgMembership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []OrgMembership
	for _, om := range m.orgMem {
		if om.UserID == userID {
			out = append(out, om)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JoinedAt.Before(out[j].JoinedAt) })
	return out, nil
}

func (m *MemoryStore) ListOrgMembershipsByOrg(_ context.Context, orgID string) ([]OrgMembership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []OrgMembership
	for _, om := range m.orgMem {
		if om.OrgID == orgID {
			out = append(out, om)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JoinedAt.Before(out[j].JoinedAt) })
	return out, nil
}

func (m *MemoryStore) UpsertMembership(_ context.Context, mb Membership) error {
	if !mb.Role.Valid() {
		return ErrInvalidRole
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.memberships[memberKey(mb.UserID, mb.TeamID)] = mb
	return nil
}

func (m *MemoryStore) GetMembership(_ context.Context, userID, teamID string) (Membership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	mb, ok := m.memberships[memberKey(userID, teamID)]
	if !ok {
		return Membership{}, ErrNotFound
	}
	return mb, nil
}

func (m *MemoryStore) DeleteMembership(_ context.Context, userID, teamID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.memberships, memberKey(userID, teamID))
	return nil
}

func (m *MemoryStore) ListMembershipsByUser(_ context.Context, userID string) ([]Membership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Membership
	for _, mb := range m.memberships {
		if mb.UserID == userID {
			out = append(out, mb)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JoinedAt.Before(out[j].JoinedAt) })
	return out, nil
}

func (m *MemoryStore) ListMembershipsByTeam(_ context.Context, teamID string) ([]Membership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Membership
	for _, mb := range m.memberships {
		if mb.TeamID == teamID {
			out = append(out, mb)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JoinedAt.Before(out[j].JoinedAt) })
	return out, nil
}

func (m *MemoryStore) CreateInvitation(_ context.Context, inv Invitation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.invitations[inv.ID]; ok && cur.TokenHash != "" && cur.TokenHash != inv.TokenHash {
		delete(m.invHash, cur.TokenHash)
	}
	m.invitations[inv.ID] = inv
	if inv.TokenHash != "" {
		m.invHash[inv.TokenHash] = inv.ID
	}
	return nil
}

func (m *MemoryStore) GetInvitation(_ context.Context, id string) (Invitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inv, ok := m.invitations[id]
	if !ok {
		return Invitation{}, ErrNotFound
	}
	return inv, nil
}

func (m *MemoryStore) GetInvitationByTokenHash(_ context.Context, tokenHash string) (Invitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.invHash[tokenHash]
	if !ok {
		return Invitation{}, ErrNotFound
	}
	return m.invitations[id], nil
}

func (m *MemoryStore) UpdateInvitation(_ context.Context, inv Invitation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.invitations[inv.ID]
	if !ok {
		return ErrNotFound
	}
	if cur.TokenHash != inv.TokenHash {
		if cur.TokenHash != "" {
			delete(m.invHash, cur.TokenHash)
		}
		if inv.TokenHash != "" {
			m.invHash[inv.TokenHash] = inv.ID
		}
	}
	m.invitations[inv.ID] = inv
	return nil
}

func (m *MemoryStore) DeleteInvitation(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.invitations[id]
	if !ok {
		return ErrNotFound
	}
	delete(m.invitations, id)
	if inv.TokenHash != "" {
		delete(m.invHash, inv.TokenHash)
	}
	return nil
}

func (m *MemoryStore) DeleteInvitationsByEmail(_ context.Context, email string) (int64, error) {
	addr := NormalizeEmail(email)
	if addr == "" {
		return 0, errors.New("identity: delete invitations by email: no address")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, inv := range m.invitations {
		if !inv.AddressedTo(addr) {
			continue
		}
		delete(m.invitations, id)
		if inv.TokenHash != "" {
			delete(m.invHash, inv.TokenHash)
		}
		n++
	}
	return n, nil
}

func (m *MemoryStore) DeleteInvitationsByInviter(_ context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, errors.New("identity: delete invitations by inviter: no user id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, inv := range m.invitations {
		if inv.InvitedBy != userID {
			continue
		}
		delete(m.invitations, id)
		if inv.TokenHash != "" {
			delete(m.invHash, inv.TokenHash)
		}
		n++
	}
	return n, nil
}

func (m *MemoryStore) ListPendingInvitationsMintedWith(_ context.Context, credentialID string) ([]Invitation, error) {
	if credentialID == "" {
		return nil, errors.New("identity: list invitations by minting credential: no credential id")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Invitation
	for _, inv := range m.invitations {
		if inv.MintedWith == credentialID && inv.AcceptedAt == nil {
			out = append(out, inv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) ListInvitationsByTeam(_ context.Context, teamID string) ([]Invitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Invitation
	for _, inv := range m.invitations {
		if inv.TeamID == teamID {
			out = append(out, inv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) UpsertOIDCLink(_ context.Context, link OIDCLink) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A link written without its stamp carries the write's instant — the
	// same rule the mongo twin applies to the same field, so keep-one keeps
	// the same link on both twins for an otherwise-identical history.
	if link.CreatedAt.IsZero() {
		link.CreatedAt = time.Now().UTC()
	}
	k := oidcKey(link.Provider, link.ProviderUserID)
	if cur, ok := m.oidc[k]; ok && cur.UserID != link.UserID {
		if set := m.oidcByUser[cur.UserID]; set != nil {
			delete(set, k)
			if len(set) == 0 {
				delete(m.oidcByUser, cur.UserID)
			}
		}
	}
	m.oidc[k] = link
	if m.oidcByUser[link.UserID] == nil {
		m.oidcByUser[link.UserID] = make(map[string]bool)
	}
	m.oidcByUser[link.UserID][k] = true
	return nil
}

func (m *MemoryStore) GetOIDCLink(_ context.Context, provider, providerUserID string) (OIDCLink, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	link, ok := m.oidc[oidcKey(provider, providerUserID)]
	if !ok {
		return OIDCLink{}, ErrNotFound
	}
	return link, nil
}

func (m *MemoryStore) ListOIDCLinksByUser(_ context.Context, userID string) ([]OIDCLink, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []OIDCLink
	for k := range m.oidcByUser[userID] {
		out = append(out, m.oidc[k])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider == out[j].Provider {
			return out[i].ProviderUserID < out[j].ProviderUserID
		}
		return out[i].Provider < out[j].Provider
	})
	return out, nil
}

// DeleteSessionOIDCLinks removes the SSO identity links a signed-in session
// wrote (SessionLineage set), all of them or one lineage's. The removal never
// leaves an account without a sign-in method it had: when the account has no
// password and EVERY link the removal matches, its OLDEST link survives (the
// same rule in both twins) — a compromised session's cleanup must not lock
// its owner out of an account that signs in through SSO only.
func (m *MemoryStore) DeleteSessionOIDCLinks(_ context.Context, userID, lineageID string) (int64, error) {
	if userID == "" {
		return 0, errors.New("identity: delete session oidc links: no user id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var candidates []OIDCLink
	for k := range m.oidcByUser[userID] {
		link := m.oidc[k]
		if link.SessionLineage == "" || (lineageID != "" && link.SessionLineage != lineageID) {
			continue
		}
		candidates = append(candidates, link)
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	var n int64
	for _, link := range candidates {
		k := oidcKey(link.Provider, link.ProviderUserID)
		delete(m.oidc, k)
		delete(m.oidcByUser[userID], k)
		n++
	}
	if u, ok := m.users[userID]; ok && u.PasswordHash == "" && len(m.oidcByUser[userID]) == 0 {
		oldest := candidates[0]
		for _, c := range candidates[1:] {
			if c.CreatedAt.Before(oldest.CreatedAt) ||
				(c.CreatedAt.Equal(oldest.CreatedAt) && oidcKey(c.Provider, c.ProviderUserID) < oidcKey(oldest.Provider, oldest.ProviderUserID)) {
				oldest = c
			}
		}
		k := oidcKey(oldest.Provider, oldest.ProviderUserID)
		m.oidc[k] = oldest
		if m.oidcByUser[userID] == nil {
			m.oidcByUser[userID] = make(map[string]bool)
		}
		m.oidcByUser[userID][k] = true
		n--
	}
	if len(m.oidcByUser[userID]) == 0 {
		delete(m.oidcByUser, userID)
	}
	return n, nil
}

func (m *MemoryStore) DeleteOIDCLink(_ context.Context, provider, providerUserID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := oidcKey(provider, providerUserID)
	link, ok := m.oidc[k]
	if !ok {
		return ErrNotFound
	}
	delete(m.oidc, k)
	if set := m.oidcByUser[link.UserID]; set != nil {
		delete(set, k)
		if len(set) == 0 {
			delete(m.oidcByUser, link.UserID)
		}
	}
	return nil
}
