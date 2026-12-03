package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/mail"
)

// disabledMailer is a mailer whose sends never leave the process — the
// LogMailer's stance: EmailEnabled is false.
type disabledMailer struct{ captureMailer }

func (*disabledMailer) Enabled() bool { return false }

type emailChangeFixture struct {
	svc     *Service
	store   identity.Store
	mailer  *captureMailer
	changes *MemoryEmailChangeStore
	resets  *MemoryPasswordResetStore
	now     time.Time
}

const emailChangeTestPassword = "current-password-123"

func newEmailChangeFixture(t *testing.T, mutate func(*Config)) *emailChangeFixture {
	t.Helper()
	signer, err := NewJWTSigner("dGVzdC1zZWNyZXQtdGVzdC1zZWNyZXQtdGVzdC1zZWNyZXQ", 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	f := &emailChangeFixture{
		store:   identity.NewMemoryStore(),
		mailer:  &captureMailer{},
		changes: NewMemoryEmailChangeStore(),
		resets:  NewMemoryPasswordResetStore(),
		now:     time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
	cfg := Config{
		Store:        f.store,
		Sessions:     NewMemorySessionStore(),
		Signer:       signer,
		SignupMode:   SignupOpen,
		RefreshTTL:   time.Hour,
		Resets:       f.resets,
		Mailer:       f.mailer,
		EmailChanges: f.changes,
		PublicURL:    "https://iterion.example.org/",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	if f.svc, err = NewService(cfg); err != nil {
		t.Fatal(err)
	}
	f.svc.now = func() time.Time { return f.now }
	hash, _ := HashPassword(emailChangeTestPassword)
	for _, u := range []identity.User{
		{ID: "u1", Email: "old@example.org", PasswordHash: hash, Status: identity.UserStatusActive},
		{ID: "u2", Email: "other@example.org", PasswordHash: hash, Status: identity.UserStatusActive},
		{ID: "sso", Email: "sso@example.org", Status: identity.UserStatusActive},
	} {
		if _, err := f.store.CreateUser(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// sentTo answers the messages captured for addr.
func (f *emailChangeFixture) sentTo(addr string) []mail.Message {
	f.mailer.mu.Lock()
	defer f.mailer.mu.Unlock()
	var out []mail.Message
	for _, m := range f.mailer.sent {
		if m.To == addr {
			out = append(out, m)
		}
	}
	return out
}

// request asks for u1 to move to `to` and answers the token the
// confirmation message carried.
func (f *emailChangeFixture) request(t *testing.T, to string) string {
	t.Helper()
	if _, err := f.svc.RequestEmailChange(context.Background(), "u1", emailChangeTestPassword, to); err != nil {
		t.Fatalf("RequestEmailChange(%s): %v", to, err)
	}
	msgs := f.sentTo(identity.NormalizeEmail(to))
	if len(msgs) == 0 {
		t.Fatalf("no confirmation sent to %s", to)
	}
	body := msgs[len(msgs)-1].TextBody
	i := strings.Index(body, EmailChangeTokenPrefix)
	if i < 0 {
		t.Fatalf("no email change token in %q", body)
	}
	tok := body[i:]
	if j := strings.IndexAny(tok, " \n\r"); j > 0 {
		tok = tok[:j]
	}
	return tok
}

func (f *emailChangeFixture) user(t *testing.T, id string) identity.User {
	t.Helper()
	u, err := f.store.GetUser(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRequestEmailChangeSendsTheLinkToTheNewAddressOnly(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	pending, err := f.svc.RequestEmailChange(context.Background(), "u1", emailChangeTestPassword, " New@Example.org ")
	if err != nil {
		t.Fatalf("RequestEmailChange: %v", err)
	}
	if pending.Email != "new@example.org" || !pending.ExpiresAt.Equal(f.now.Add(EmailChangeTokenTTL)) {
		t.Fatalf("pending = %+v", pending)
	}
	msgs := f.sentTo("new@example.org")
	if len(msgs) != 1 || !strings.Contains(msgs[0].TextBody, "https://iterion.example.org/auth/email/confirm?token="+EmailChangeTokenPrefix) {
		t.Fatalf("confirmation to the new address = %+v", msgs)
	}
	if len(f.sentTo("old@example.org")) != 0 {
		t.Fatal("a request mailed the current address: the link must reach the address it proves")
	}
	if u := f.user(t, "u1"); u.Email != "old@example.org" {
		t.Fatalf("a request moved the account before its confirmation: %+v", u)
	}
}

func TestRequestEmailChangeRefusals(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Config)
		userID   string
		password string
		to       string
		want     error
	}{
		{name: "wrong password", userID: "u1", password: "nope", to: "new@example.org", want: ErrInvalidCredentials},
		{name: "account without a password", userID: "sso", password: "anything", to: "new@example.org", want: ErrPasswordRequired},
		{name: "no mailer", mutate: func(c *Config) { c.Mailer = &disabledMailer{} }, userID: "u1", password: emailChangeTestPassword, to: "new@example.org", want: ErrEmailDeliveryUnavailable},
		{name: "no store", mutate: func(c *Config) { c.EmailChanges = nil }, userID: "u1", password: emailChangeTestPassword, to: "new@example.org", want: ErrEmailDeliveryUnavailable},
		{name: "address another account has", userID: "u1", password: emailChangeTestPassword, to: "OTHER@example.org", want: identity.ErrEmailAlreadyTaken},
		{name: "operator-declared bootstrap address", mutate: func(c *Config) { c.BootstrapAdminEmail = " Old@Example.org" }, userID: "u1", password: emailChangeTestPassword, to: "new@example.org", want: ErrEmailDeclaredByOperator},
		{name: "not an address", userID: "u1", password: emailChangeTestPassword, to: "Display <new@example.org>", want: identity.ErrInvalidEmail},
		{name: "erasure marker domain", userID: "u1", password: emailChangeTestPassword, to: "x@" + identity.ErasedEmailDomain, want: identity.ErrReservedEmail},
		{name: "same address", userID: "u1", password: emailChangeTestPassword, to: "OLD@example.org", want: ErrEmailUnchanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEmailChangeFixture(t, tc.mutate)
			_, err := f.svc.RequestEmailChange(context.Background(), tc.userID, tc.password, tc.to)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if n := len(f.mailer.sent); n != 0 {
				t.Fatalf("a refused request sent %d message(s)", n)
			}
		})
	}
}

func TestRequestEmailChangeWrongPasswordFeedsTheLockout(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	if _, err := f.svc.RequestEmailChange(context.Background(), "u1", "nope", "new@example.org"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v", err)
	}
	if got := f.user(t, "u1").FailedLogins; got != 1 {
		t.Fatalf("FailedLogins = %d, want 1: the proof is no cheaper to brute-force than the sign-in", got)
	}
}

func TestRequestEmailChangeRefusesAnAccountThatIsNotActive(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	pending := identity.UserStatusPendingPasswordChange
	if _, err := f.store.PatchUser(context.Background(), "u1", identity.UserPatch{Status: &pending}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestEmailChange(context.Background(), "u1", emailChangeTestPassword, "new@example.org"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
}

func TestConfirmEmailChangeMovesTheAccount(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	// A reset link sent to the address the account leaves.
	if err := f.svc.RequestPasswordReset(ctx, "old@example.org"); err != nil {
		t.Fatal(err)
	}
	resetToken := extractResetToken(t, f.sentTo("old@example.org")[0])

	tok := f.request(t, "new@example.org")
	res, err := f.svc.ConfirmEmailChange(ctx, tok)
	if err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}
	if res.User.Email != "new@example.org" || res.PreviousEmail != "old@example.org" {
		t.Fatalf("result = %+v", res)
	}
	if u := f.user(t, "u1"); !slices.Equal(u.EmailHistory, []string{"old@example.org", "new@example.org"}) {
		t.Fatalf("history = %v", u.EmailHistory)
	}
	if _, err := f.svc.Login(ctx, "new@example.org", emailChangeTestPassword, "ua", "ip"); err != nil {
		t.Fatalf("sign-in with the new address: %v", err)
	}
	if _, err := f.svc.Login(ctx, "old@example.org", emailChangeTestPassword, "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("sign-in with the old address: err = %v", err)
	}
	notices := f.sentTo("old@example.org")
	if len(notices) != 2 || !strings.Contains(notices[1].TextBody, "new@example.org") {
		t.Fatalf("the address left was not told of the change: %+v", notices)
	}
	if _, err := f.svc.ConfirmPasswordReset(ctx, resetToken, "brand-new-password", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a reset link sent to the address left still works: err = %v", err)
	}
	if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("replay: err = %v, want ErrEmailChangeLinkInvalid", err)
	}
}

func TestConfirmEmailChangeRefusesAnExpiredLink(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	tok := f.request(t, "new@example.org")
	f.now = f.now.Add(EmailChangeTokenTTL + time.Second)
	if _, err := f.svc.ConfirmEmailChange(context.Background(), tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("err = %v, want ErrEmailChangeLinkInvalid", err)
	}
	if u := f.user(t, "u1"); u.Email != "old@example.org" {
		t.Fatalf("an expired link moved the account: %+v", u)
	}
}

func TestConfirmEmailChangeALaterRequestEndsTheEarlierLink(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	first := f.request(t, "first@example.org")
	second := f.request(t, "second@example.org")
	if _, err := f.svc.ConfirmEmailChange(context.Background(), first); !errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("the replaced link: err = %v, want ErrEmailChangeLinkInvalid", err)
	}
	if _, err := f.svc.ConfirmEmailChange(context.Background(), second); err != nil {
		t.Fatalf("the latest link: %v", err)
	}
	if u := f.user(t, "u1"); u.Email != "second@example.org" {
		t.Fatalf("email = %q", u.Email)
	}
}

func TestConfirmEmailChangeRefusesAnOutdatedLink(t *testing.T) {
	ctx := context.Background()
	t.Run("account disabled since the request", func(t *testing.T) {
		f := newEmailChangeFixture(t, nil)
		if err := f.svc.RequestPasswordReset(ctx, "old@example.org"); err != nil {
			t.Fatal(err)
		}
		resetToken := extractResetToken(t, f.sentTo("old@example.org")[0])
		tok := f.request(t, "new@example.org")
		disabled := identity.UserStatusDisabled
		if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Status: &disabled}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
			t.Fatalf("err = %v, want ErrEmailChangeLinkInvalid", err)
		}
		if u := f.user(t, "u1"); u.Email != "old@example.org" {
			t.Fatalf("a disabled account was moved: %+v", u)
		}
		// The refusal comes before anything is spent or ended: the read
		// guard's own witness, which the store's precondition does not cover.
		if _, err := f.resets.GetByTokenHash(ctx, HashRefreshToken(resetToken)); err != nil {
			t.Fatalf("an outdated link ended the account's reset links: %v", err)
		}
	})
	t.Run("address moved by an administrator since the request", func(t *testing.T) {
		f := newEmailChangeFixture(t, nil)
		tok := f.request(t, "new@example.org")
		patch, err := f.svc.PrepareEmailChangeByAdmin(ctx, f.user(t, "u1"), "admin-set@example.org")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.PatchUser(ctx, "u1", patch); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
			t.Fatalf("err = %v, want ErrEmailChangeLinkInvalid", err)
		}
		if u := f.user(t, "u1"); u.Email != "admin-set@example.org" {
			t.Fatalf("the outdated link overwrote the administrator's address: %+v", u)
		}
	})
	t.Run("address taken by another account since the request", func(t *testing.T) {
		f := newEmailChangeFixture(t, nil)
		tok := f.request(t, "new@example.org")
		if _, err := f.store.CreateUser(ctx, identity.User{ID: "u3", Email: "new@example.org", Status: identity.UserStatusActive}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, identity.ErrEmailAlreadyTaken) {
			t.Fatalf("err = %v, want ErrEmailAlreadyTaken", err)
		}
		if u := f.user(t, "u1"); u.Email != "old@example.org" {
			t.Fatalf("email = %q", u.Email)
		}
	})
}

// failingResets fails the deletion an address change owes before its commit.
type failingResets struct{ *MemoryPasswordResetStore }

func (failingResets) DeleteByUser(context.Context, string) (int64, error) {
	return 0, errors.New("resets unavailable")
}

func TestConfirmEmailChangeGivesTheLinkBackWhenItCannotEndTheResets(t *testing.T) {
	f := newEmailChangeFixture(t, func(c *Config) { c.Resets = failingResets{NewMemoryPasswordResetStore()} })
	tok := f.request(t, "new@example.org")
	if _, err := f.svc.ConfirmEmailChange(context.Background(), tok); err == nil || errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("err = %v, want the deletion's failure", err)
	}
	if u := f.user(t, "u1"); u.Email != "old@example.org" {
		t.Fatalf("the account moved although its reset links still stand: %+v", u)
	}
	f.svc.resets = f.resets
	if _, err := f.svc.ConfirmEmailChange(context.Background(), tok); err != nil {
		t.Fatalf("the link was not given back: %v", err)
	}
}

func TestPrepareEmailChangeByAdminEndsWhatWasSentToTheOldAddress(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	pendingLink := f.request(t, "pending@example.org")
	if err := f.svc.RequestPasswordReset(ctx, "old@example.org"); err != nil {
		t.Fatal(err)
	}
	resetToken := extractResetToken(t, f.sentTo("old@example.org")[0])

	patch, err := f.svc.PrepareEmailChangeByAdmin(ctx, f.user(t, "u1"), "Admin-Set@example.org")
	if err != nil {
		t.Fatalf("PrepareEmailChangeByAdmin: %v", err)
	}
	if *patch.Email != "admin-set@example.org" || *patch.IfEmail != "old@example.org" {
		t.Fatalf("patch = %+v", patch)
	}
	if _, err := f.svc.ConfirmEmailChange(ctx, pendingLink); !errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("the pending self-service link survived: err = %v", err)
	}
	if _, err := f.svc.ConfirmPasswordReset(ctx, resetToken, "brand-new-password", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a reset link sent to the old address survived: err = %v", err)
	}

	f.svc.NotifyEmailChangedByAdmin(ctx, "old@example.org", "admin-set@example.org")
	if len(f.sentTo("admin-set@example.org")) != 1 {
		t.Fatal("the new address was not told an administrator set it")
	}
}

func TestPrepareEmailChangeByAdminRefusals(t *testing.T) {
	f := newEmailChangeFixture(t, func(c *Config) { c.BootstrapAdminEmail = "old@example.org" })
	if _, err := f.svc.PrepareEmailChangeByAdmin(context.Background(), f.user(t, "u1"), "new@example.org"); !errors.Is(err, ErrEmailDeclaredByOperator) {
		t.Fatalf("bootstrap: err = %v", err)
	}
	if _, err := f.svc.PrepareEmailChangeByAdmin(context.Background(), f.user(t, "u2"), "OTHER@example.org"); !errors.Is(err, ErrEmailUnchanged) {
		t.Fatalf("same address: err = %v", err)
	}
	if _, err := f.svc.PrepareEmailChangeByAdmin(context.Background(), f.user(t, "u2"), "not an address"); !errors.Is(err, identity.ErrInvalidEmail) {
		t.Fatalf("invalid: err = %v", err)
	}
}

func TestPrepareEmailChangeByAdminRefusesATakenAddressBeforeEndingAnything(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	if err := f.svc.RequestPasswordReset(ctx, "old@example.org"); err != nil {
		t.Fatal(err)
	}
	resetToken := extractResetToken(t, f.sentTo("old@example.org")[0])
	if _, err := f.svc.PrepareEmailChangeByAdmin(ctx, f.user(t, "u1"), "other@example.org"); !errors.Is(err, identity.ErrEmailAlreadyTaken) {
		t.Fatalf("err = %v, want ErrEmailAlreadyTaken", err)
	}
	if _, err := f.resets.GetByTokenHash(ctx, HashRefreshToken(resetToken)); err != nil {
		t.Fatalf("a refused change ended the account's reset links: %v", err)
	}
}

func TestErasureAddressesCoverTheHistoryButNotTheMarker(t *testing.T) {
	got := ErasureAddresses(identity.User{
		ID:           "u1",
		Email:        "Now@example.org",
		EmailHistory: []string{"before@example.org", "now@example.org"},
	})
	if !slices.Equal(got, []string{"now@example.org", "before@example.org"}) {
		t.Fatalf("addresses = %v", got)
	}
	if got := ErasureAddresses(identity.User{ID: "u1", Email: identity.ErasedEmail("u1")}); len(got) != 0 {
		t.Fatalf("an anonymized row answers %v", got)
	}
}

func TestEraseUserEndsThePendingEmailChange(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	tok := f.request(t, "new@example.org")
	if _, err := f.svc.EraseUser(context.Background(), "u1", EraseOptions{}); err != nil {
		t.Fatalf("EraseUser: %v", err)
	}
	if _, err := f.changes.GetByTokenHash(context.Background(), HashRefreshToken(tok)); !errors.Is(err, ErrEmailChangeNotFound) {
		t.Fatalf("the pending change survived the erasure: %v", err)
	}
}

// TestEraseUserReachesAnAddressMovedDuringTheErasure: the account's address
// moves in the window between the erasure's first read and its mark. The
// erasure reaches the address the row holds once marked — the invitation
// sent to it goes, and the address is free again only with the rest.
func TestEraseUserReachesAnAddressMovedDuringTheErasure(t *testing.T) {
	ctx := context.Background()
	mem := identity.NewMemoryStore()
	st := &grantBeforeMarkStore{MemoryStore: mem}
	svc := newTestServiceOn(t, st, NewMemorySessionStore())
	kim, err := svc.Register(ctx, "kim@example.org", "correcthorse", "Kim", "", "ua", "ip")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	now := time.Now().UTC()
	if err := mem.CreateInvitation(ctx, identity.Invitation{
		ID: "inv-new", TeamID: "t-other", Email: "kim-new@example.org", Role: identity.RoleMember,
		TokenHash: "h-inv-new", InvitedBy: "someone", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	st.userID = kim.User.ID
	st.before = func() {
		to, from := "kim-new@example.org", "kim@example.org"
		if _, err := mem.PatchUser(ctx, kim.User.ID, identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
			t.Errorf("move the address before the mark: %v", err)
		}
	}
	var handed identity.User
	if _, err := svc.EraseUser(ctx, kim.User.ID, EraseOptions{BeforeAnonymize: func(_ context.Context, u identity.User) error {
		handed = u
		return nil
	}}); err != nil {
		t.Fatalf("EraseUser: %v", err)
	}
	if handed.Email != "kim-new@example.org" || !slices.Contains(handed.EmailHistory, "kim@example.org") {
		t.Fatalf("BeforeAnonymize was handed the row read before the move: %+v", handed)
	}
	if _, err := mem.GetInvitation(ctx, "inv-new"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the invitation sent to the address the account moved to survived its erasure: %v", err)
	}
}

func TestRequestEmailChangeRefusesAnAddressAnotherAccountLeft(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	to, from := "u2-new@example.org", "other@example.org"
	if _, err := f.store.PatchUser(ctx, "u2", identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestEmailChange(ctx, "u1", emailChangeTestPassword, "other@example.org"); !errors.Is(err, identity.ErrEmailAlreadyTaken) {
		t.Fatalf("err = %v, want ErrEmailAlreadyTaken: the address is u2's past one", err)
	}
	if n := len(f.sentTo("other@example.org")); n != 0 {
		t.Fatalf("a link was mailed to an address the account can never take (%d)", n)
	}
}

func TestRequestEmailChangeRefusesTheDeclaredBootstrapAddressAsATarget(t *testing.T) {
	f := newEmailChangeFixture(t, func(c *Config) { c.BootstrapAdminEmail = "root@example.org" })
	if _, err := f.svc.RequestEmailChange(context.Background(), "u1", emailChangeTestPassword, "Root@Example.org"); !errors.Is(err, ErrEmailDeclaredByOperator) {
		t.Fatalf("request: err = %v, want ErrEmailDeclaredByOperator", err)
	}
	if _, err := f.svc.PrepareEmailChangeByAdmin(context.Background(), f.user(t, "u1"), "root@example.org"); !errors.Is(err, ErrEmailDeclaredByOperator) {
		t.Fatalf("admin: err = %v, want ErrEmailDeclaredByOperator", err)
	}
}

// TestAnAccountRevocationEndsThePendingEmailChange: whoever knew the
// password and asked for a move keeps no link through the owner's
// compromise responses — a password change, a sign-out everywhere.
func TestAnAccountRevocationEndsThePendingEmailChange(t *testing.T) {
	ctx := context.Background()
	for name, respond := range map[string]func(f *emailChangeFixture) error{
		"password change": func(f *emailChangeFixture) error {
			_, err := f.svc.ChangePassword(ctx, "u1", emailChangeTestPassword, "a-brand-new-password", "ua", "ip")
			return err
		},
		"sign out everywhere": func(f *emailChangeFixture) error { return f.svc.RevokeUserSessions(ctx, "u1") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEmailChangeFixture(t, nil)
			tok := f.request(t, "attacker@example.org")
			if err := respond(f); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
				t.Fatalf("the link survived the %s: err = %v", name, err)
			}
			if u := f.user(t, "u1"); u.Email != "old@example.org" {
				t.Fatalf("the account moved: %s", u.Email)
			}
		})
	}
}

// TestAResetSentToALeftAddressRedeemsNothing: a reset link reaches the
// address it was sent to; once the account has left that address the link
// signs no one in, whatever deleted or did not delete it.
func TestAResetSentToALeftAddressRedeemsNothing(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	if err := f.svc.RequestPasswordReset(ctx, "old@example.org"); err != nil {
		t.Fatal(err)
	}
	resetToken := extractResetToken(t, f.sentTo("old@example.org")[0])
	to, from := "new@example.org", "old@example.org"
	if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
		t.Fatal(err)
	}
	live, err := f.svc.Login(ctx, "new@example.org", emailChangeTestPassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ConfirmPasswordReset(ctx, resetToken, "brand-new-password", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a reset sent to the left address redeemed: err = %v", err)
	}
	if _, err := f.svc.Login(ctx, "new@example.org", emailChangeTestPassword, "ua", "ip"); err != nil {
		t.Fatalf("the password changed under a refused reset: %v", err)
	}
	// The refusal comes before the revocation: a stale link signs no one out.
	if _, err := f.svc.Refresh(ctx, live.RefreshToken, "ua", "ip"); err != nil {
		t.Fatalf("a refused stale reset link ended the account's sessions: %v", err)
	}
}

// moveBeforeResetCommit is the memory store on which the account's address
// moves right before the reset's password write: a change committed between
// the reset's check and its commit.
type moveBeforeResetCommit struct {
	*identity.MemoryStore
	userID, to, from string
}

func (m *moveBeforeResetCommit) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if id == m.userID && p.PasswordHash != nil && m.to != "" {
		to, from := m.to, m.from
		m.to = ""
		if _, err := m.MemoryStore.PatchUser(ctx, id, identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
			return identity.User{}, err
		}
	}
	return m.MemoryStore.PatchUser(ctx, id, p)
}

func TestAResetCommitLosesToAnAddressChangeThatLandedFirst(t *testing.T) {
	ctx := context.Background()
	mem := identity.NewMemoryStore()
	st := &moveBeforeResetCommit{MemoryStore: mem}
	resets := NewMemoryPasswordResetStore()
	mailer := &captureMailer{}
	svc := newTestServiceOn(t, st, NewMemorySessionStore())
	svc.resets, svc.mailer, svc.publicURL = resets, mailer, "https://iterion.example.org"
	kim, err := svc.Register(ctx, "kim@example.org", "correcthorse", "Kim", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RequestPasswordReset(ctx, "kim@example.org"); err != nil {
		t.Fatal(err)
	}
	msg, ok := mailer.last()
	if !ok {
		t.Fatal("no reset mailed")
	}
	st.userID, st.to, st.from = kim.User.ID, "kim-new@example.org", "kim@example.org"
	if _, err := svc.ConfirmPasswordReset(ctx, extractResetToken(t, msg), "brand-new-password", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the reset committed over an address change that landed first: err = %v", err)
	}
	if _, err := svc.Login(ctx, "kim-new@example.org", "correcthorse", "ua", "ip"); err != nil {
		t.Fatalf("the password changed: %v", err)
	}
}

// statusAfterPutChanges is the email-change store on which a disable lands
// right after the request's Put: a revocation between its read and its write.
type statusAfterPutChanges struct {
	*MemoryEmailChangeStore
	after func()
}

func (s *statusAfterPutChanges) Put(ctx context.Context, c EmailChange) error {
	err := s.MemoryEmailChangeStore.Put(ctx, c)
	if s.after != nil {
		s.after()
	}
	return err
}

func TestRequestEmailChangeTakesBackAChangeARevocationOutran(t *testing.T) {
	hooked := &statusAfterPutChanges{MemoryEmailChangeStore: NewMemoryEmailChangeStore()}
	f := newEmailChangeFixture(t, func(c *Config) { c.EmailChanges = hooked })
	ctx := context.Background()
	hooked.after = func() {
		disabled := identity.UserStatusDisabled
		if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Status: &disabled}); err != nil {
			t.Errorf("disable: %v", err)
		}
	}
	if _, err := f.svc.RequestEmailChange(ctx, "u1", emailChangeTestPassword, "new@example.org"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v, want the refusal of an account no longer active", err)
	}
	if n, _ := hooked.DeleteByUser(ctx, "u1"); n != 0 {
		t.Fatal("the change outlived the revocation that outran it")
	}
	if len(f.sentTo("new@example.org")) != 0 {
		t.Fatal("the link was mailed for an account no longer active")
	}
}

func TestAnInvitationToAnAddressAnErasedAccountHeldIsRefused(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	to, from := "u1-new@example.org", "old@example.org"
	if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MarkUserErased(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.refuseAddressUnderErasure(ctx, "old@example.org"); !errors.Is(err, ErrGrantRefused) {
		t.Fatalf("an invitation to a past address of an account under erasure: err = %v, want ErrGrantRefused", err)
	}
}

// anotherHolderStore answers addr's current holder as other: the state only
// a writer predating email_history can leave.
type anotherHolderStore struct {
	*identity.MemoryStore
	addr  string
	other identity.User
}

func (s anotherHolderStore) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	if identity.NormalizeEmail(email) == s.addr {
		return s.other, nil
	}
	return s.MemoryStore.GetUserByEmail(ctx, email)
}

func TestEraseUserLeavesOutAPastAddressAnotherAccountHolds(t *testing.T) {
	ctx := context.Background()
	mem := identity.NewMemoryStore()
	st := anotherHolderStore{MemoryStore: mem, addr: "kim@example.org", other: identity.User{ID: "someone-else", Email: "kim@example.org"}}
	svc := newTestServiceOn(t, st, NewMemorySessionStore())
	kim, err := svc.Register(ctx, "kim@example.org", "correcthorse", "Kim", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	to, from := "kim-new@example.org", "kim@example.org"
	if _, err := mem.PatchUser(ctx, kim.User.ID, identity.UserPatch{Email: &to, IfEmail: &from}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := mem.CreateInvitation(ctx, identity.Invitation{ID: "inv-theirs", TeamID: "t-x", Email: "kim@example.org", Role: identity.RoleMember,
		TokenHash: "h-theirs", InvitedBy: "x", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.ErasureAddressesOf(ctx, f2user(t, mem, kim.User.ID))
	if err != nil || !slices.Equal(got, []string{"kim-new@example.org"}) {
		t.Fatalf("addresses = %v (%v), want the current one only", got, err)
	}
	if _, err := svc.EraseUser(ctx, kim.User.ID, EraseOptions{}); err != nil {
		t.Fatalf("EraseUser: %v", err)
	}
	if _, err := mem.GetInvitation(ctx, "inv-theirs"); err != nil {
		t.Fatalf("the erasure deleted an invitation to another account's current address: %v", err)
	}
}

func f2user(t *testing.T, st identity.Store, id string) identity.User {
	t.Helper()
	u, err := st.GetUser(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestConfirmEmailChangeReadsTheBootstrapDeclarationAgain(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	tok := f.request(t, "elsewhere@example.org")
	f.svc.bootstrapAdminEmail = "old@example.org" // the declaration took effect since the request
	if _, err := f.svc.ConfirmEmailChange(context.Background(), tok); !errors.Is(err, ErrEmailDeclaredByOperator) {
		t.Fatalf("err = %v, want ErrEmailDeclaredByOperator", err)
	}
	if u := f.user(t, "u1"); u.Email != "old@example.org" {
		t.Fatalf("the declared account moved: %s", u.Email)
	}
}

// ctxMailer refuses a send whose context is done, as the SMTP dial does.
type ctxMailer struct{ captureMailer }

func (c *ctxMailer) Send(ctx context.Context, m mail.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.captureMailer.Send(ctx, m)
}

func TestTheChangeNoticeOutlivesTheRequestThatCommittedIt(t *testing.T) {
	m := &ctxMailer{}
	f := newEmailChangeFixture(t, func(c *Config) { c.Mailer = m })
	f.mailer = &m.captureMailer
	tok := f.request(t, "new@example.org")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client hung up; the memory stores ignore the context
	if _, err := f.svc.ConfirmEmailChange(ctx, tok); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if len(f.sentTo("old@example.org")) != 1 {
		t.Fatal("a client hanging up after the commit cancelled the notice to the address left")
	}
}

// TestASignOutEverywhereRacingTheRequestTakesItBack: a sign-out everywhere
// that lands between the request's proof and its write leaves the account
// active, and its deletion ran before the row existed; the request reads
// the generation again and takes its change back.
func TestASignOutEverywhereRacingTheRequestTakesItBack(t *testing.T) {
	hooked := &statusAfterPutChanges{MemoryEmailChangeStore: NewMemoryEmailChangeStore()}
	f := newEmailChangeFixture(t, func(c *Config) { c.EmailChanges = hooked })
	ctx := context.Background()
	hooked.after = func() {
		hooked.after = nil
		if err := f.svc.RevokeUserSessions(ctx, "u1"); err != nil {
			t.Errorf("sign out everywhere: %v", err)
		}
	}
	if _, err := f.svc.RequestEmailChange(ctx, "u1", emailChangeTestPassword, "new@example.org"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v, want the request taken back", err)
	}
	if len(f.sentTo("new@example.org")) != 0 {
		t.Fatal("a link was mailed for a change a sign-out everywhere outran")
	}
}

// TestAChangeAskedBeforeARevocationIsRedeemedByNobody: a pending row that
// survived an account revocation (its delete raced the row's write) still
// redeems nothing — the confirmation reads the generation.
func TestAChangeAskedBeforeARevocationIsRedeemedByNobody(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	tok := f.request(t, "attacker@example.org")
	rec, err := f.changes.GetByTokenHash(ctx, HashRefreshToken(tok))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RevokeUserSessions(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := f.changes.Put(ctx, rec); err != nil { // the row the delete missed
		t.Fatal(err)
	}
	if _, err := f.svc.ConfirmEmailChange(ctx, tok); !errors.Is(err, ErrEmailChangeLinkInvalid) {
		t.Fatalf("err = %v, want ErrEmailChangeLinkInvalid", err)
	}
	if u := f.user(t, "u1"); u.Email != "old@example.org" {
		t.Fatalf("the account moved after the owner signed out everywhere: %s", u.Email)
	}
}
