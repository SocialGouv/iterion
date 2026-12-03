package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/cli"
)

// cliTokenAgainstRealServer signs email in on the real server at base the way
// `iterion remote login --email` does and answers a client holding the
// minted personal access token, the credential the CLI stores.
func cliTokenAgainstRealServer(t *testing.T, base, email, password string) *cli.RemoteClient {
	t.Helper()
	token, _, err := cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: base}).
		LoginWithPassword(context.Background(), email, password, "iterion-cli-test", "")
	if err != nil {
		t.Fatalf("mint the CLI's token: %v", err)
	}
	return cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: base, Token: token})
}

// signsIn reports whether password signs email in on the real server at base.
func signsIn(t *testing.T, base, email, password string) bool {
	t.Helper()
	_, _, err := cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: base}).
		LoginWithPassword(context.Background(), email, password, "probe", "")
	return err == nil
}

// TestRemoteMePassword_ChangesThePasswordFromTheStoredToken drives the command's
// client path against the real server: the token the CLI stores cannot change
// its own account's credentials (the route answers it 403, which is what the
// command used to send), so the change signs in with the current password and
// runs under that session. The new password signs in, the old one no longer
// does, and the stored token still answers.
func TestRemoteMePassword_ChangesThePasswordFromTheStoredToken(t *testing.T) {
	const email, oldPw, newPw = "rotate@example.test", "the-old-password-1", "the-new-password-2"
	base, _ := realIterionServer(t, email, oldPw)
	c := cliTokenAgainstRealServer(t, base, email, oldPw)
	ctx := context.Background()

	direct, _ := json.Marshal(map[string]string{"current_password": oldPw, "new_password": newPw})
	if code, _, err := c.API(ctx, "POST", "/api/me/password", direct); err != nil || code != 403 {
		t.Fatalf("POST /api/me/password under the stored token = %d, %v; want 403 (a personal access token changes no credential of its account)", code, err)
	}

	if err := c.ChangePassword(ctx, oldPw, newPw); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if !signsIn(t, base, email, newPw) {
		t.Fatalf("the new password does not sign in after the change")
	}
	if signsIn(t, base, email, oldPw) {
		t.Fatalf("the old password still signs in after the change")
	}
	if code, body, err := c.API(ctx, "GET", "/api/auth/me", nil); err != nil || code != 200 {
		t.Fatalf("the stored token after the change: GET /api/auth/me = %d, %v (%s); want 200", code, err, body)
	}
}

// TestRemoteMePassword_AWrongCurrentPasswordChangesNothing: the sign-in refuses
// a wrong current password, the error says how an SSO-only account gets a
// password, and the password is unchanged.
func TestRemoteMePassword_AWrongCurrentPasswordChangesNothing(t *testing.T) {
	const email, pw = "keep@example.test", "the-right-password-1"
	base, _ := realIterionServer(t, email, pw)
	c := cliTokenAgainstRealServer(t, base, email, pw)

	err := c.ChangePassword(context.Background(), "not-the-password", "a-new-password-3")
	if err == nil {
		t.Fatalf("ChangePassword with a wrong current password succeeded")
	}
	if !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "Forgot password") {
		t.Fatalf("error = %q; want the sign-in's 401 and the Forgot password hint", err)
	}
	if !signsIn(t, base, email, pw) {
		t.Fatalf("the password changed although the current one was wrong")
	}
	if signsIn(t, base, email, "a-new-password-3") {
		t.Fatalf("the refused new password signs in")
	}
}
