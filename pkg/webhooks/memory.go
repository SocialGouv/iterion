package webhooks

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/SocialGouv/iterion/pkg/internal/storekit"
)

// MemoryConfigStore is an in-process ConfigStore for tests and local
// mode. Keep its semantics in lock-step with MongoConfigStore.
type MemoryConfigStore struct {
	kit *storekit.Memory[Config]
}

func NewMemoryConfigStore() *MemoryConfigStore {
	return &MemoryConfigStore{kit: storekit.NewMemory[Config](ErrNotFound)}
}

func (s *MemoryConfigStore) Create(_ context.Context, c Config) error {
	return s.kit.Insert(c.ID, storekit.Snapshot(c), ErrDuplicate)
}

func (s *MemoryConfigStore) Get(_ context.Context, id string) (Config, error) {
	c, err := s.kit.Get(id)
	return storekit.Snapshot(c), err
}

func (s *MemoryConfigStore) Update(_ context.Context, c Config) error {
	c = storekit.Snapshot(c)
	ok, err := s.kit.Mutate(c.ID, func(cur *Config) bool {
		if cur.Version != c.Version || cur.ProvisionFrozen {
			return false
		}
		c.Version++
		c.LastUsedAt = cur.LastUsedAt
		// A snapshot that says nothing about routing keeps what the store
		// holds — the twin of the Mongo update's first merge operand.
		if c.ForgeRouting.IsZero() {
			c.ForgeRouting = cur.ForgeRouting
		}
		if c.SpineSince == nil {
			c.SpineSince = cur.SpineSince
		}
		*cur = c
		return true
	})
	if err != nil {
		return err
	}
	if !ok {
		return ErrConflict
	}
	return nil
}

func (s *MemoryConfigStore) DisableProvision(_ context.Context, id, integrationID string) error {
	ok, err := s.kit.Mutate(id, func(c *Config) bool {
		if c.ProvisionIntegrationID != integrationID {
			return false
		}
		c.Enabled = false
		c.Version++
		return true
	})
	if err != nil {
		return err
	}
	if !ok {
		return ErrConflict
	}
	return nil
}

// ClearCredentialPins judges the row the store holds under the same lock as
// the write: the caller's listing copy names nothing here, so a pin edit or
// a second record's sweep landing after that copy was taken survives
// untouched. Both maps are scanned unconditionally — the contract removes
// every entry naming the record, so the first map's drop never spares the
// second its judgment.
func (s *MemoryConfigStore) ClearCredentialPins(_ context.Context, id, recordID string) (bool, error) {
	cleared := false
	_, err := s.kit.Mutate(id, func(c *Config) bool {
		droppedKeys := storekit.DropStringMapValues(&c.KeyOverrides, recordID)
		droppedSecrets := storekit.DropStringMapValues(&c.SecretOverrides, recordID)
		cleared = droppedKeys || droppedSecrets
		if !cleared {
			return false
		}
		c.Version++
		return true
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

func (s *MemoryConfigStore) Delete(_ context.Context, id string) error {
	return s.kit.Delete(id)
}

func (s *MemoryConfigStore) ListByTenant(_ context.Context, tenantID string) ([]Config, error) {
	out := s.kit.List(func(c Config) bool { return c.TenantID == tenantID })
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return storekit.Snapshot(out), nil
}

func (s *MemoryConfigStore) MarkUsed(_ context.Context, id string, t time.Time) error {
	_, err := s.kit.Mutate(id, func(c *Config) bool {
		c.LastUsedAt = &t
		return true
	})
	return err
}

// MemoryDeliveryStore is an in-process DeliveryStore.
type MemoryDeliveryStore struct {
	kit *storekit.Memory[Delivery]
}

func NewMemoryDeliveryStore() *MemoryDeliveryStore {
	return &MemoryDeliveryStore{kit: storekit.NewMemory[Delivery](ErrNotFound)}
}

func (s *MemoryDeliveryStore) Get(_ context.Context, id string) (Delivery, error) {
	return s.kit.Get(id)
}

func (s *MemoryDeliveryStore) ListRetryDue(_ context.Context, now time.Time, limit int) ([]Delivery, error) {
	if limit <= 0 {
		return nil, nil
	}
	out := s.kit.List(func(d Delivery) bool {
		return d.Status == StatusLaunchError && d.RunID == "" && d.RetryTarget != nil &&
			d.NextAttemptAt != nil && !d.NextAttemptAt.After(now)
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].NextAttemptAt.Equal(*out[j].NextAttemptAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].NextAttemptAt.Before(*out[j].NextAttemptAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryDeliveryStore) RetryObsolete(_ context.Context, d Delivery, supersede bool) (bool, error) {
	if d.SubjectID == "" {
		return false, nil
	}
	parent := d.ParentSubjectID
	if parent == "" {
		parent = d.SubjectID
	}
	_, err := s.kit.Find(func(e Delivery) bool {
		if e.ID == d.ID || e.TenantID != d.TenantID || e.WebhookID != d.WebhookID ||
			e.ProjectPath != d.ProjectPath {
			return false
		}
		if d.ReceiptOrder != 0 && e.ReceiptOrder != 0 {
			if e.ReceiptOrder <= d.ReceiptOrder {
				return false
			}
		} else if e.ReceivedAt.Truncate(time.Millisecond).Before(d.ReceivedAt.Truncate(time.Millisecond)) {
			return false
		}
		return (e.ClosesSubject && e.SubjectID == parent) ||
			(supersede && (e.RunID != "" || e.RetryTarget != nil) && e.BotID == d.BotID && e.SubjectID == d.SubjectID)
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *MemoryDeliveryStore) Insert(_ context.Context, d Delivery) error {
	// The idempotency key is the unique constraint (when present) — the
	// durable dedupe MongoDeliveryStore enforces with a unique index.
	return s.kit.InsertUnless(d.ID, d, func(e Delivery) bool {
		return d.IdempotencyKey != "" && e.IdempotencyKey == d.IdempotencyKey
	}, ErrDuplicate)
}

func (s *MemoryDeliveryStore) GetByIdempotencyKey(_ context.Context, key string) (Delivery, error) {
	return s.kit.Find(func(e Delivery) bool {
		return key != "" && e.IdempotencyKey == key
	})
}

func (s *MemoryDeliveryStore) Update(_ context.Context, d Delivery) error {
	return s.kit.Replace(d.ID, d)
}

// MarkRunOutcome stamps the outcome of the run this delivery launched (see
// DeliveryStore). Keep its semantics in lock-step with the mongo twin.
func (s *MemoryDeliveryStore) MarkRunOutcome(_ context.Context, id, runID, status, errMsg, errCode string, at time.Time) error {
	stamped := at.UTC()
	_, err := s.kit.Mutate(id, func(d *Delivery) bool {
		// The row's own run is the authority: a retry relaunched this
		// delivery under another id, and the predecessor's late terminal
		// describes a run this row no longer reports.
		if d.RunID == "" || d.RunID != runID {
			return false
		}
		// Monotonicity guard (twin of the mongo filter): an out-of-order
		// delivery cannot move the health fields backwards.
		if d.LastRunAt != nil && d.LastRunAt.After(stamped) {
			return false
		}
		d.LastRunStatus = status
		d.LastRunError = errMsg
		d.LastRunErrorCode = errCode
		d.LastRunAt = &stamped
		return true
	})
	return err
}

// ClaimFailedRetry is the compare-and-set take-over of a failed row (see
// DeliveryStore). Keep its semantics in lock-step with the Mongo twin.
func (s *MemoryDeliveryStore) ClaimFailedRetry(_ context.Context, d Delivery, expectAttempts int) (bool, error) {
	return s.kit.Mutate(d.ID, func(cur *Delivery) bool {
		if cur.Status != StatusLaunchError || cur.RunID != "" || cur.Attempts != expectAttempts {
			return false
		}
		*cur = d
		return true
	})
}

func (s *MemoryDeliveryStore) ListByWebhook(_ context.Context, tenantID, webhookID string, limit int) ([]Delivery, error) {
	out := s.kit.List(func(d Delivery) bool {
		return d.TenantID == tenantID && d.WebhookID == webhookID
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ReceivedAt.After(out[j].ReceivedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryDeliveryStore) ListIDsByWebhook(_ context.Context, tenantID, webhookID string) ([]string, error) {
	rows := s.kit.List(func(d Delivery) bool { return d.TenantID == tenantID && d.WebhookID == webhookID })
	ids := make([]string, 0, len(rows))
	for _, d := range rows {
		ids = append(ids, d.ID)
	}
	return ids, nil
}

func (s *MemoryDeliveryStore) CountLaunched(_ context.Context, tenantID, webhookID, eventKind, projectPath, subjectID string) (int, error) {
	return len(s.kit.List(func(d Delivery) bool {
		return d.TenantID == tenantID && d.WebhookID == webhookID &&
			d.EventKind == eventKind && d.ProjectPath == projectPath &&
			d.SubjectID == subjectID && d.RunID != "" && d.Status != StatusCarded
	})), nil
}

// ListLaunchedBySubject returns the subject's launched deliveries.
func (s *MemoryDeliveryStore) ListLaunchedBySubject(_ context.Context, tenantID, webhookID, projectPath, subjectID string) ([]Delivery, error) {
	return s.kit.List(func(d Delivery) bool {
		return d.TenantID == tenantID && d.WebhookID == webhookID &&
			d.ProjectPath == projectPath && d.RunID != "" &&
			(d.SubjectID == subjectID || d.ParentSubjectID == subjectID)
	}), nil
}

// MemoryDeferredLaunchStore is an in-process DeferredLaunchStore. Keep
// its semantics in lock-step with MongoDeferredLaunchStore.
type MemoryDeferredLaunchStore struct {
	mu   sync.Mutex
	rows map[string]DeferredLaunch // by SubjectKey
}

func NewMemoryDeferredLaunchStore() *MemoryDeferredLaunchStore {
	return &MemoryDeferredLaunchStore{rows: make(map[string]DeferredLaunch)}
}

func (s *MemoryDeferredLaunchStore) Upsert(_ context.Context, d DeferredLaunch) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Newest payload wins wholesale — including clearing any lease: a
	// fresh push during a claimed row's launch re-arms the subject.
	d.ClaimedUntil = time.Time{}
	if prev, ok := s.rows[d.SubjectKey]; ok {
		if DeferredPayloadIsStale(d.OrderKey, prev.OrderKey) {
			return false, nil // a NEWER push is already parked
		}
		d.Generation = prev.Generation + 1
		d.CreatedAt = prev.CreatedAt
	} else {
		d.Generation = 1
	}
	s.rows[d.SubjectKey] = d
	return true, nil
}

func (s *MemoryDeferredLaunchStore) ClaimDue(_ context.Context, now time.Time, lease time.Duration, limit int) ([]DeferredLaunch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DeferredLaunch
	for k, d := range s.rows {
		if limit > 0 && len(out) >= limit {
			break
		}
		if d.FireAt.After(now) || d.ClaimedUntil.After(now) {
			continue
		}
		d.ClaimedUntil = now.Add(lease)
		s.rows[k] = d
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FireAt.Before(out[j].FireAt) })
	return out, nil
}

func (s *MemoryDeferredLaunchStore) Reschedule(_ context.Context, subjectKey string, generation int64, fireAt time.Time, attempts int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[subjectKey]
	if !ok || d.Generation != generation {
		return nil // a fresh push already replaced this payload
	}
	d.FireAt = fireAt
	d.Attempts = attempts
	d.ClaimedUntil = time.Time{}
	s.rows[subjectKey] = d
	return nil
}

func (s *MemoryDeferredLaunchStore) Delete(_ context.Context, subjectKey string, generation int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.rows[subjectKey]; ok && d.Generation == generation {
		delete(s.rows, subjectKey)
	}
	return nil
}

func (s *MemoryDeferredLaunchStore) DeleteBySubject(_ context.Context, subjectKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, subjectKey)
	return nil
}

// MemoryCounter is an in-process monthly Counter. Production uses the
// Mongo CAS variant; this one is mutex-serialised.
type MemoryCounter struct {
	mu  sync.Mutex
	org map[string]int // tenant|YYYY-MM -> count
	wh  map[string]int // tenant|webhook|YYYY-MM -> count
}

func NewMemoryCounter() *MemoryCounter {
	return &MemoryCounter{org: make(map[string]int), wh: make(map[string]int)}
}

func monthKey(when time.Time) string { return when.UTC().Format("2006-01") }

func (c *MemoryCounter) Allow(_ context.Context, tenantID, webhookID string, when time.Time, lim Limits) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := monthKey(when)
	ok := tenantID + "|" + m
	wk := tenantID + "|" + webhookID + "|" + m
	if lim.PerOrgMonthly > 0 && c.org[ok]+1 > lim.PerOrgMonthly {
		return false, nil
	}
	if lim.PerWebhookMonthly > 0 && c.wh[wk]+1 > lim.PerWebhookMonthly {
		return false, nil
	}
	c.org[ok]++
	c.wh[wk]++
	return true, nil
}

func (c *MemoryCounter) Release(_ context.Context, tenantID, webhookID string, when time.Time, _ Limits) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := monthKey(when)
	if ok := tenantID + "|" + m; c.org[ok] > 0 {
		c.org[ok]--
	}
	if wk := tenantID + "|" + webhookID + "|" + m; c.wh[wk] > 0 {
		c.wh[wk]--
	}
	return nil
}

func (c *MemoryCounter) OrgCount(_ context.Context, tenantID string, when time.Time) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.org[tenantID+"|"+monthKey(when)], nil
}
