package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/internal/mongoutil"
	"github.com/SocialGouv/iterion/pkg/mail"
)

// EmailChangeTokenPrefix marks an iterion email-change token (one-shot,
// short-lived; emailed to the address the account moves to).
const EmailChangeTokenPrefix = "iae_"

// EmailChangeTokenTTL bounds how long an email-change link stays valid.
const EmailChangeTokenTTL = 60 * time.Minute

// noticeSendTimeout bounds the change notices, sent detached from the
// request that committed the change.
const noticeSendTimeout = 30 * time.Second

// EmailChange is the one pending address change of an account at rest:
// its _id is the account's, so a new request replaces the previous one and
// the link it carried. The plaintext token travels only in the email; only
// its hash is persisted.
type EmailChange struct {
	ID        string `bson:"_id"`
	UserID    string `bson:"user_id"`
	FromEmail string `bson:"from_email"`
	ToEmail   string `bson:"to_email"`
	TokenHash string `bson:"token_hash"`
	// Generation is the account's session generation the request read
	// before its proof: every account revocation raises it, and a change
	// asked before one is redeemed by nobody.
	Generation int64      `bson:"generation"`
	CreatedAt  time.Time  `bson:"created_at"`
	ExpiresAt  time.Time  `bson:"expires_at"`
	ConsumedAt *time.Time `bson:"consumed_at,omitempty"`
}

// EmailChangePending is what a request answers: the address awaiting its
// confirmation and the deadline of the link sent to it.
type EmailChangePending struct {
	Email     string
	ExpiresAt time.Time
}

var (
	// ErrEmailChangeNotFound is the store's miss.
	ErrEmailChangeNotFound = errors.New("auth: email change not found")
	// ErrEmailChangeLinkInvalid is an email-change link that is unknown,
	// spent, expired or outdated (the account's address or status moved
	// since it was sent). One answer for all: the link is a credential, and
	// its holder learns nothing of the account from a refusal.
	ErrEmailChangeLinkInvalid = errors.New("auth: this email change link is invalid, used or expired — request a new one from your account settings")
	// ErrPasswordRequired is an address change asked by an account without
	// a password: the request is proven by the current password, so the
	// account sets one first (the password reset sent to its address).
	ErrPasswordRequired = errors.New("auth: this account has no password — set one first with \"Forgot password\", then change the address")
	// ErrEmailDeliveryUnavailable is an address change on a deployment
	// with no mailer: the new address can only be proven by a link sent to
	// it.
	ErrEmailDeliveryUnavailable = errors.New("auth: this server sends no email, so a new address cannot be confirmed — ask a platform administrator to change it")
	// ErrEmailDeclaredByOperator is a change from or to the address the
	// operator declared as the bootstrap admin's
	// (ITERION_BOOTSTRAP_ADMIN_EMAIL): moving it away would silently end the
	// reconcile that declaration drives, and moving onto it would hand the
	// reconcile — a super-admin — to the account that moved.
	ErrEmailDeclaredByOperator = errors.New("auth: this address is declared by the operator as the bootstrap admin's (ITERION_BOOTSTRAP_ADMIN_EMAIL) — change the declaration instead")
	// ErrEmailUnchanged is a change to the address the account already has.
	ErrEmailUnchanged = errors.New("auth: the account already has this address")
)

// EmailChangeStore persists pending address changes. Mongo in production;
// memory for tests/local. Keep semantics in lock-step.
type EmailChangeStore interface {
	// Put stores c as the account's one pending change, replacing any
	// previous one.
	Put(ctx context.Context, c EmailChange) error
	GetByTokenHash(ctx context.Context, hash string) (EmailChange, error)
	// Consume atomically marks the change used; ok=false when it was
	// already consumed or replaced (replay).
	Consume(ctx context.Context, id, tokenHash string, at time.Time) (bool, error)
	// Release gives a consumed change back — only the consumption stamped
	// at at, so a later one is never undone.
	Release(ctx context.Context, id string, at time.Time) error
	// DeleteByUser removes the account's pending change and answers how
	// many rows it removed.
	DeleteByUser(ctx context.Context, userID string) (int64, error)
}

// ---- Mongo store ----

const emailChangesCollectionName = "email_changes"

type MongoEmailChangeStore struct{ coll *mongo.Collection }

func NewMongoEmailChangeStore(db *mongo.Database) *MongoEmailChangeStore {
	return &MongoEmailChangeStore{coll: db.Collection(emailChangesCollectionName)}
}

func (s *MongoEmailChangeStore) EnsureSchema(ctx context.Context) error {
	if _, err := s.coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "token_hash", Value: 1}}, Options: options.Index().SetUnique(true).SetName("token_hash_unique")},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("email_changes_ttl").SetExpireAfterSeconds(0)},
	}); err != nil && !mongoutil.IsIndexConflict(err) {
		return fmt.Errorf("auth: ensure email_changes indexes: %w", err)
	}
	return nil
}

func (s *MongoEmailChangeStore) Put(ctx context.Context, c EmailChange) error {
	if _, err := s.coll.ReplaceOne(ctx, bson.M{"_id": c.ID}, c, options.Replace().SetUpsert(true)); err != nil {
		return fmt.Errorf("auth: store the email change of user %s: %w", c.UserID, err)
	}
	return nil
}

func (s *MongoEmailChangeStore) GetByTokenHash(ctx context.Context, hash string) (EmailChange, error) {
	return mongoutil.FindOne[EmailChange](ctx, s.coll, bson.M{"token_hash": hash}, ErrEmailChangeNotFound, "auth: get email change")
}

func (s *MongoEmailChangeStore) Consume(ctx context.Context, id, tokenHash string, at time.Time) (bool, error) {
	res, err := s.coll.UpdateOne(ctx,
		bson.M{"_id": id, "token_hash": tokenHash, "consumed_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"consumed_at": at}})
	if err != nil {
		return false, fmt.Errorf("auth: consume email change %s: %w", id, err)
	}
	return res.ModifiedCount == 1, nil
}

func (s *MongoEmailChangeStore) Release(ctx context.Context, id string, at time.Time) error {
	if _, err := s.coll.UpdateOne(ctx,
		bson.M{"_id": id, "consumed_at": at},
		bson.M{"$unset": bson.M{"consumed_at": ""}}); err != nil {
		return fmt.Errorf("auth: release email change %s: %w", id, err)
	}
	return nil
}

func (s *MongoEmailChangeStore) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	res, err := s.coll.DeleteMany(ctx, bson.M{"user_id": userID})
	if err != nil {
		return 0, fmt.Errorf("auth: delete the email change of user %s: %w", userID, err)
	}
	return res.DeletedCount, nil
}

// ---- Memory store ----

type MemoryEmailChangeStore struct {
	mu   sync.Mutex
	byID map[string]EmailChange
}

func NewMemoryEmailChangeStore() *MemoryEmailChangeStore {
	return &MemoryEmailChangeStore{byID: map[string]EmailChange{}}
}

func (s *MemoryEmailChangeStore) Put(_ context.Context, c EmailChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, other := range s.byID {
		if id != c.ID && other.TokenHash == c.TokenHash {
			return fmt.Errorf("auth: store the email change of user %s: token hash already stored", c.UserID)
		}
	}
	s.byID[c.ID] = c
	return nil
}

func (s *MemoryEmailChangeStore) GetByTokenHash(_ context.Context, hash string) (EmailChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.byID {
		if c.TokenHash == hash {
			return c, nil
		}
	}
	return EmailChange{}, ErrEmailChangeNotFound
}

func (s *MemoryEmailChangeStore) Consume(_ context.Context, id, tokenHash string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.byID[id]
	if !ok || c.TokenHash != tokenHash || c.ConsumedAt != nil {
		return false, nil
	}
	stamp := at
	c.ConsumedAt = &stamp
	s.byID[id] = c
	return true, nil
}

func (s *MemoryEmailChangeStore) Release(_ context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.byID[id]
	if !ok || c.ConsumedAt == nil || !c.ConsumedAt.Equal(at) {
		return nil
	}
	c.ConsumedAt = nil
	s.byID[id] = c
	return nil
}

func (s *MemoryEmailChangeStore) DeleteByUser(_ context.Context, userID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, c := range s.byID {
		if c.UserID == userID {
			delete(s.byID, id)
			n++
		}
	}
	return n, nil
}

// ---- Service methods ----

// declaredBootstrapEmail reports whether addr is the address the operator
// declared for the bootstrap admin.
func (s *Service) declaredBootstrapEmail(addr string) bool {
	return s.bootstrapAdminEmail != "" && identity.NormalizeEmail(addr) == s.bootstrapAdminEmail
}

// RequestEmailChange asks for the account userID to move to newEmail. The
// request is proven by the account's current password (provePassword: the
// lockout and its counter, as at sign-in); the new address is proven by a
// one-shot link sent to it, which ConfirmEmailChange redeems. Nothing on the
// account changes until then. A request replaces the account's previous
// pending one, whose link stops working.
//
// It refuses: a deployment with no mailer (ErrEmailDeliveryUnavailable), an
// address that does not parse (identity.ErrInvalidEmail) or is reserved, an
// account that is not active, one without a password (ErrPasswordRequired),
// the operator-declared bootstrap address (ErrEmailDeclaredByOperator), the
// address the account already has (ErrEmailUnchanged), and one another
// account holds, now or in its history (identity.ErrEmailAlreadyTaken — the
// unique indexes answer again at the confirmation). A link that cannot be
// sent is an error, not a silent success: the caller is signed in, there is
// no enumeration to hide.
func (s *Service) RequestEmailChange(ctx context.Context, userID, currentPassword, newEmail string) (EmailChangePending, error) {
	if s.emailChanges == nil || !s.EmailEnabled() {
		return EmailChangePending{}, ErrEmailDeliveryUnavailable
	}
	to, err := identity.ValidateEmail(newEmail)
	if err != nil {
		return EmailChangePending{}, err
	}
	u, err := s.store.GetUser(ctx, userID)
	if errors.Is(err, identity.ErrNotFound) {
		return EmailChangePending{}, refused(ErrInvalidCredentials, ReasonUnknownAccount)
	}
	if err != nil {
		return EmailChangePending{}, fmt.Errorf("auth: read user %s: %w", userID, err)
	}
	if u.Status != identity.UserStatusActive {
		return EmailChangePending{}, refused(ErrInvalidCredentials, ReasonWrongStatus)
	}
	if u.PasswordHash == "" {
		return EmailChangePending{}, ErrPasswordRequired
	}
	// Read before the proof: a revocation recorded from here on (a password
	// change, a sign-out everywhere — which leaves the account active) is
	// one the change must not outlive.
	generation, err := s.sessions.SessionGeneration(ctx, u.ID)
	if err != nil {
		return EmailChangePending{}, fmt.Errorf("auth: read the session generation of user %s: %w", u.ID, err)
	}
	if s.declaredBootstrapEmail(u.Email) || s.declaredBootstrapEmail(to) {
		return EmailChangePending{}, ErrEmailDeclaredByOperator
	}
	if err := s.provePassword(ctx, u, currentPassword); err != nil {
		return EmailChangePending{}, err
	}
	if to == u.Email {
		return EmailChangePending{}, ErrEmailUnchanged
	}
	holder, err := s.store.GetUserHoldingEmail(ctx, to)
	switch {
	case err == nil && holder.ID != u.ID:
		return EmailChangePending{}, identity.ErrEmailAlreadyTaken
	case err != nil && !errors.Is(err, identity.ErrNotFound):
		return EmailChangePending{}, fmt.Errorf("auth: look up the address %s: %w", to, err)
	}
	tok, _, err := GenerateRandomToken(32)
	if err != nil {
		return EmailChangePending{}, fmt.Errorf("auth: mint the email change token: %w", err)
	}
	plaintext := EmailChangeTokenPrefix + tok
	now := s.now().UTC().Truncate(time.Millisecond)
	rec := EmailChange{
		ID:         u.ID,
		UserID:     u.ID,
		FromEmail:  u.Email,
		ToEmail:    to,
		TokenHash:  HashRefreshToken(plaintext),
		Generation: generation,
		CreatedAt:  now,
		ExpiresAt:  now.Add(EmailChangeTokenTTL),
	}
	if err := s.emailChanges.Put(ctx, rec); err != nil {
		return EmailChangePending{}, err
	}
	// A revocation that ran between the reads above and the Put ended the
	// changes it saw, not this one: the account and its generation are read
	// again, and the change taken back unless both are as the request saw
	// them.
	after, err := s.store.GetUser(ctx, u.ID)
	if err == nil {
		var now int64
		if now, err = s.sessions.SessionGeneration(ctx, u.ID); err == nil && now != generation {
			if _, derr := s.emailChanges.DeleteByUser(ctx, u.ID); derr != nil {
				return EmailChangePending{}, fmt.Errorf("auth: take back the email change of user %s: %w", u.ID, derr)
			}
			return EmailChangePending{}, refused(ErrInvalidCredentials, ReasonCredentialReplaced)
		}
	}
	if err != nil || after.Status != identity.UserStatusActive {
		if _, derr := s.emailChanges.DeleteByUser(ctx, u.ID); derr != nil {
			return EmailChangePending{}, fmt.Errorf("auth: take back the email change of user %s: %w", u.ID, derr)
		}
		if err != nil {
			return EmailChangePending{}, fmt.Errorf("auth: read user %s again: %w", u.ID, err)
		}
		return EmailChangePending{}, refused(ErrInvalidCredentials, ReasonWrongStatus)
	}
	msg := mail.RenderEmailChangeConfirm(to, mail.EmailChangeData{
		ConfirmURL:     s.publicURL + "/auth/email/confirm?token=" + plaintext,
		ExpiresMinutes: int(EmailChangeTokenTTL.Minutes()),
	})
	if err := s.mailer.Send(ctx, msg); err != nil {
		return EmailChangePending{}, fmt.Errorf("auth: send the confirmation link to %s: %w", to, err)
	}
	return EmailChangePending{Email: to, ExpiresAt: rec.ExpiresAt}, nil
}

// EmailChangeResult is a committed address change: the account as written
// and the address it left.
type EmailChangeResult struct {
	User          identity.User
	PreviousEmail string
	// PersonalSpaceRenamed names the personal organization and team whose
	// slug or name moved with the address (FollowAddressInPersonalSpace),
	// and PersonalSpaceErr what kept one from moving: the change itself is
	// committed either way.
	PersonalSpaceRenamed []string
	PersonalSpaceErr     error
}

// ConfirmEmailChange redeems the link RequestEmailChange sent: the account
// moves to the address the link was sent to. The link is claimed before
// anything is written, so a second redemption finds it spent. The account's
// pending password-reset links — sent to the address it leaves — end before
// the commit; a failure there gives the link back and changes nothing. The
// commit is guarded by the address and the status the request saw
// (identity.UserPatch.IfEmail, IfNotStatus): an account whose address or
// status moved since refuses it, as an invalid link. An address another
// account took meanwhile answers identity.ErrEmailAlreadyTaken. Sessions are
// kept: the refresh re-reads the row, and an access token carries the old
// address until it expires. The address left is notified, best-effort.
func (s *Service) ConfirmEmailChange(ctx context.Context, token string) (EmailChangeResult, error) {
	if s.emailChanges == nil {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	hash := HashRefreshToken(token)
	rec, err := s.emailChanges.GetByTokenHash(ctx, hash)
	if errors.Is(err, ErrEmailChangeNotFound) {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	if err != nil {
		return EmailChangeResult{}, fmt.Errorf("auth: read the email change: %w", err)
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	if now.After(rec.ExpiresAt) || rec.ConsumedAt != nil {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	u, err := s.store.GetUser(ctx, rec.UserID)
	if errors.Is(err, identity.ErrNotFound) {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	if err != nil {
		return EmailChangeResult{}, fmt.Errorf("auth: read the account of email change %s: %w", rec.ID, err)
	}
	if u.Status != identity.UserStatusActive || u.Email != rec.FromEmail {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	// An account revocation recorded since the request (a password change,
	// a sign-out everywhere, a disable) is the owner's compromise response:
	// the change asked before it is redeemed by nobody.
	generation, err := s.sessions.SessionGeneration(ctx, u.ID)
	if err != nil {
		return EmailChangeResult{}, fmt.Errorf("auth: read the session generation of user %s: %w", u.ID, err)
	}
	if generation != rec.Generation {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	// The declaration is read again: one that took effect since the request
	// (a restart, a replica that carries it) holds the addresses it names.
	if s.declaredBootstrapEmail(rec.FromEmail) || s.declaredBootstrapEmail(rec.ToEmail) {
		return EmailChangeResult{}, ErrEmailDeclaredByOperator
	}
	ok, err := s.emailChanges.Consume(ctx, rec.ID, hash, now)
	if err != nil {
		return EmailChangeResult{}, err
	}
	if !ok {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	if err := s.endPasswordResets(ctx, u.ID); err != nil {
		s.releaseEmailChange(ctx, rec.ID, now)
		return EmailChangeResult{}, err
	}
	to, from := rec.ToEmail, rec.FromEmail
	updated, err := s.store.PatchUser(ctx, u.ID, identity.UserPatch{
		Email:       &to,
		IfEmail:     &from,
		IfNotStatus: append(identity.SignInRefusingStatuses(), identity.UserStatusPendingPasswordChange),
	})
	switch {
	case errors.Is(err, identity.ErrUserEmailChanged), errors.Is(err, identity.ErrUserStatusChanged):
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	case err != nil:
		// The write may have landed: the link stays spent, and the account
		// reads its address back from its settings.
		return EmailChangeResult{}, err
	}
	s.notifyEmailChanged(ctx, from, to, false)
	renamed, rerr := s.FollowAddressInPersonalSpace(ctx, updated.ID, from, to)
	return EmailChangeResult{User: updated, PreviousEmail: from, PersonalSpaceRenamed: renamed, PersonalSpaceErr: rerr}, nil
}

// releaseEmailChange gives a claimed email-change link back after its
// confirmation failed before its commit was sent. A release that fails is
// logged: the link stays spent, and the account's owner requests another.
func (s *Service) releaseEmailChange(ctx context.Context, id string, at time.Time) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionOpTimeout)
	defer cancel()
	if err := s.emailChanges.Release(rctx, id, at); err != nil && s.logger != nil {
		s.logger.Error("auth: give back email change %s after its confirmation failed: %v (the link stays spent)", id, err)
	}
}

// endPasswordResets deletes the account's pending password-reset links:
// they were sent to the address the account is leaving.
func (s *Service) endPasswordResets(ctx context.Context, userID string) error {
	if s.resets == nil {
		return nil
	}
	if _, err := s.resets.DeleteByUser(ctx, userID); err != nil {
		return err
	}
	return nil
}

// PrepareEmailChangeByAdmin is the address half of a platform
// administrator's edit of account u: the administrator vouches for the new
// address, so no link is sent. It answers the patch fields that move the
// account to newEmail, guarded by the address read (IfEmail), for the caller
// to write in the same PatchUser as the rest of its edit. Before answering,
// it ends what was sent to the account's current address: its pending
// address change and its password-reset links. A refusal (invalid or
// reserved address, the operator-declared bootstrap address, the address
// the account already has, one another account has) changes nothing.
func (s *Service) PrepareEmailChangeByAdmin(ctx context.Context, u identity.User, newEmail string) (identity.UserPatch, error) {
	to, err := identity.ValidateEmail(newEmail)
	if err != nil {
		return identity.UserPatch{}, err
	}
	if s.declaredBootstrapEmail(u.Email) || s.declaredBootstrapEmail(to) {
		return identity.UserPatch{}, ErrEmailDeclaredByOperator
	}
	if to == u.Email {
		return identity.UserPatch{}, ErrEmailUnchanged
	}
	// A refusal the read can already give comes before anything is ended:
	// an address another account holds, now or in its history, leaves the
	// pending links standing (the unique indexes answer again at the write).
	holder, err := s.store.GetUserHoldingEmail(ctx, to)
	switch {
	case err == nil && holder.ID != u.ID:
		return identity.UserPatch{}, identity.ErrEmailAlreadyTaken
	case err != nil && !errors.Is(err, identity.ErrNotFound):
		return identity.UserPatch{}, fmt.Errorf("auth: look up the address %s: %w", to, err)
	}
	if s.emailChanges != nil {
		if _, err := s.emailChanges.DeleteByUser(ctx, u.ID); err != nil {
			return identity.UserPatch{}, err
		}
	}
	if err := s.endPasswordResets(ctx, u.ID); err != nil {
		return identity.UserPatch{}, err
	}
	from := u.Email
	return identity.UserPatch{Email: &to, IfEmail: &from}, nil
}

// NotifyEmailChangedByAdmin tells both addresses of an account an
// administrator moved from `from` to `to`, best-effort.
func (s *Service) NotifyEmailChangedByAdmin(ctx context.Context, from, to string) {
	s.notifyEmailChanged(ctx, from, to, true)
}

// notifyEmailChanged sends the change notice to the address left and, for a
// change an administrator made, to the new one. Best-effort: the change is
// committed, a failed send is logged under the addresses' owner's change.
func (s *Service) notifyEmailChanged(ctx context.Context, from, to string, byAdmin bool) {
	if !s.EmailEnabled() {
		return
	}
	recipients := []string{from}
	if byAdmin {
		recipients = append(recipients, to)
	}
	// Detached from the request: the change is committed, and a client that
	// hangs up after it must not cancel the notice to the address it left.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noticeSendTimeout)
	defer cancel()
	d := mail.EmailChangedData{From: from, To: to, ByAdmin: byAdmin}
	for _, rcpt := range recipients {
		if err := s.mailer.Send(sctx, mail.RenderEmailChanged(rcpt, d)); err != nil && s.logger != nil {
			s.logger.Error("auth: send the email change notice to %s: %v", rcpt, err)
		}
	}
}

// DeleteEmailChanges removes the account's pending address change. Every
// account revocation runs it (revokeAccount), the erasure's included.
func (s *Service) DeleteEmailChanges(ctx context.Context, userID string) (int64, error) {
	if s.emailChanges == nil {
		return 0, nil
	}
	return s.emailChanges.DeleteByUser(ctx, userID)
}
