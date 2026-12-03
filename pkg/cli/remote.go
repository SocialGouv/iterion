package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"strings"
	"time"
)

// RemoteConfig is the stored credential for talking to a remote iterion
// instance over its HTTP API. The token is an `iap_` personal access token sent
// as a Bearer header; long-lived, so the CLI never juggles refresh tokens.
type RemoteConfig struct {
	BaseURL string `json:"base_url"`
	Token   string `json:"token"`
	Email   string `json:"email,omitempty"`
	// TeamID / OrgID are the default tenant scope for team-/org-scoped
	// commands. Persisted by `iterion remote teams|orgs switch`; a
	// per-command --team/--org flag or ITERION_REMOTE_TEAM/_ORG wins.
	TeamID string `json:"team_id,omitempty"`
	OrgID  string `json:"org_id,omitempty"`
}

// ErrNotLoggedIn reports that no remote credential is stored.
var ErrNotLoggedIn = errors.New("not logged in — run `iterion remote login <url>` first")

// RemoteConfigPath is where the CLI stores the remote credential.
func RemoteConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".iterion", "cli-auth.json"), nil
}

func SaveRemoteConfig(c RemoteConfig) error {
	p, err := RemoteConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func LoadRemoteConfig() (RemoteConfig, error) {
	p, err := RemoteConfigPath()
	if err != nil {
		return RemoteConfig{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return RemoteConfig{}, ErrNotLoggedIn
		}
		return RemoteConfig{}, err
	}
	var c RemoteConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return RemoteConfig{}, fmt.Errorf("read %s: %w", p, err)
	}
	return c, nil
}

// ClearRemoteConfig removes the stored credential, returning its path.
func ClearRemoteConfig() (string, error) {
	p, err := RemoteConfigPath()
	if err != nil {
		return "", err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return p, err
	}
	return p, nil
}

// RemoteClient does authenticated requests to a configured instance.
type RemoteClient struct {
	cfg  RemoteConfig
	http *http.Client
	// gate caches the instance's version for the major gate (checkMajor).
	gate majorGate
}

func NewRemoteClient() (*RemoteClient, error) {
	cfg, err := ResolveRemoteConfig()
	if err != nil {
		return nil, err
	}
	return NewRemoteClientFor(cfg), nil
}

// ResolveRemoteConfig resolves the remote credential for a command.
// ITERION_REMOTE_URL switches to a pure-environment config (token from
// ITERION_REMOTE_TOKEN, falling back to ITERION_TOKEN) so CI can drive
// an instance with zero config file — and so a stored token is never
// sent to a different host than the one it was minted for. Without the
// env URL the stored ~/.iterion/cli-auth.json is used. ITERION_REMOTE_TEAM
// / ITERION_REMOTE_ORG override the persisted default scope either way.
func ResolveRemoteConfig() (RemoteConfig, error) {
	var cfg RemoteConfig
	if envURL := os.Getenv("ITERION_REMOTE_URL"); envURL != "" {
		tok := os.Getenv("ITERION_REMOTE_TOKEN")
		if tok == "" {
			tok = os.Getenv("ITERION_TOKEN")
		}
		cfg = RemoteConfig{BaseURL: strings.TrimRight(envURL, "/"), Token: tok}
	} else {
		loaded, err := LoadRemoteConfig()
		if err != nil {
			if errors.Is(err, ErrNotLoggedIn) {
				return RemoteConfig{}, fmt.Errorf("%w (or set ITERION_REMOTE_URL + ITERION_REMOTE_TOKEN for env-only use)", ErrNotLoggedIn)
			}
			return RemoteConfig{}, err
		}
		cfg = loaded
	}
	if t := os.Getenv("ITERION_REMOTE_TEAM"); t != "" {
		cfg.TeamID = t
	}
	if o := os.Getenv("ITERION_REMOTE_ORG"); o != "" {
		cfg.OrgID = o
	}
	return cfg, nil
}

func NewRemoteClientFor(cfg RemoteConfig) *RemoteClient {
	return &RemoteClient{cfg: cfg, http: &http.Client{Timeout: 120 * time.Second}}
}

func (c *RemoteClient) BaseURL() string { return c.cfg.BaseURL }

// do performs a request; bearer overrides the stored token when non-empty.
// Deliberately sends no Origin/Sec-Fetch headers so the server treats the CLI as
// a non-browser client (login then returns the access_token in the body).
func (c *RemoteClient) do(ctx context.Context, method, path string, body []byte, bearer string) (int, []byte, error) {
	contentType := ""
	if body != nil {
		contentType = "application/json"
	}
	return c.doRequest(ctx, method, path, body, bearer, contentType)
}

// doWithContentType is do with an explicit Content-Type (multipart uploads).
func (c *RemoteClient) doWithContentType(ctx context.Context, method, path string, body []byte, contentType string) (int, []byte, error) {
	return c.doRequest(ctx, method, path, body, "", contentType)
}

// errPathRetarget names a request whose path the server would rewrite.
var errPathRetarget = errors.New("remote: request path would be rewritten by the server")

// checkPathIsServed refuses a path the server would not serve as written.
//
// Every CLI command builds its URL by concatenating operator arguments into a
// path, and Go's ServeMux CLEANS the path and answers 307 — which net/http
// follows preserving method AND body. So `admin orgs delete
// '../users/u-victim'` deleted a USER and the CLI exited 0. The server
// re-authorises against the post-redirect path, so nothing is granted that
// the caller did not already hold; what is lost is the operator's ability to
// trust the target they typed.
//
// It lives here because this is the one function every request traverses:
// ~100 mutating call sites build their own paths, and a per-site escape is a
// guard that the next command added will not have. `url.PathEscape` at a call
// site is still worth having — it keeps an id with a slash inside its own
// segment — but it does NOT cover an id that IS `..`, since a dot is
// unreserved and travels unescaped.
//
// The predicate asks the SERVER's own cleaner which RESOURCE the path names,
// rather than listing the spellings that move one. Enumerating does not
// converge: the first version of this guard listed `.` and `..` and got both
// arms wrong — it skipped an EMPTY segment by construction
// (`/api/v1/bots//overlay` → `PUT /api/v1/bots/{name}`, a different route and
// a mutating one) and it refused `./report.md`, which addresses exactly the
// resource it spells.
//
// So: `.` is transparent — cleaning removes it and the resource is unchanged
// — while `..` and an empty segment SHIFT the segment list and land on
// another route. Dropping the transparent ones and comparing the rest against
// Clean separates the two without a list to widen next time.
//
// A segment merely CONTAINING a dot (`main.bot`, an email, a digest, a
// version) is untouched by cleaning and keeps working.
func checkPathIsServed(rawPath string) error {
	// Only the path is compared: cleaning a query string is meaningless, and
	// every typed command escapes a `/` inside a query value anyway.
	p, _, _ := strings.Cut(rawPath, "?")
	// Percent-decoded too: `%2e%2e` is the same segment spelled to slip past
	// a raw comparison, and net/url decodes it before the mux routes it.
	decoded := p
	if d, err := url.PathUnescape(p); err == nil {
		decoded = d
	}

	// The path as the operator meant it, with the transparent `.` segments
	// removed. Empty and `..` segments are KEPT, so Clean still has work to
	// do on them and the comparison below reddens.
	segs := strings.Split(decoded, "/")
	kept := make([]string, 0, len(segs))
	for i, seg := range segs {
		// The leading "" (from the root slash) and a single trailing "" (a
		// subtree pattern the mux treats as meaningful) are structural.
		if seg == "." && i != 0 && i != len(segs)-1 {
			continue
		}
		kept = append(kept, seg)
	}
	intended := strings.Join(kept, "/")

	cleaned := stdpath.Clean(intended)
	// Clean drops a trailing slash; the mux does not.
	if strings.HasSuffix(intended, "/") && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	if cleaned != intended {
		return fmt.Errorf("%w: wrote %q, the server would serve %q — "+
			"an argument escaped its position in the URL", errPathRetarget, decoded, cleaned)
	}
	return nil
}

func (c *RemoteClient) doRequest(ctx context.Context, method, path string, body []byte, bearer, contentType string) (int, []byte, error) {
	u := strings.TrimRight(c.cfg.BaseURL, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if err := checkPathIsServed(path); err != nil {
		return 0, nil, err
	}
	u += path
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return 0, nil, err
	}
	tok := bearer
	if tok == "" {
		tok = c.cfg.Token
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(RemoteClientHeader, RawVersion())
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// The major gate reads serverInfoPath through this same function, so
	// that route is exempt: the probe never waits on itself.
	if !isServerInfoPath(path) {
		if err := c.checkMajor(ctx); err != nil {
			return 0, nil, err
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err := c.afterResponse(ctx, method, path, resp.StatusCode, b); err != nil {
		return resp.StatusCode, b, err
	}
	return resp.StatusCode, b, nil
}

// API performs an authenticated request with the stored token.
func (c *RemoteClient) API(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	return c.do(ctx, method, path, body, "")
}

// LoginWithPassword exchanges email+password for an access JWT, then mints a
// long-lived PAT and returns it (the credential to store) with the team it is
// pinned to. teamID, when set, pins the minted token to that team: the mint
// runs under the LOGIN's JWT, which is the only credential allowed to derive
// another one, so a login is also the only way for the CLI to change the team
// its token carries.
//
// teamID may be a team UUID or a team SLUG. The mint pins the value verbatim,
// so a slug is resolved against the account's own org tree first — under the
// login's JWT, before anything is stored — the way every other command that
// sends a team_id resolves it: the slug `teams switch` prints in its advice is
// the slug this login takes. The RESOLVED id comes back, so the caller
// persists the scope the token actually carries and not the argument as typed.
func (c *RemoteClient) LoginWithPassword(ctx context.Context, email, password, patName, teamID string) (string, string, error) {
	accessToken, _, err := c.signIn(ctx, email, password)
	if err != nil {
		return "", "", err
	}
	patReq := map[string]any{"name": patName, "expires_in_days": 0}
	if teamID != "" {
		resolved, rerr := resolveRemoteTeamIDAs(ctx, c, accessToken, teamID)
		if rerr != nil {
			return "", "", rerr
		}
		teamID = resolved
		patReq["team_id"] = teamID
	}
	patBody, _ := json.Marshal(patReq)
	code, body, err := c.do(ctx, "POST", "/api/me/tokens", patBody, accessToken)
	if err != nil {
		return "", "", err
	}
	if code/100 != 2 {
		if teamID != "" {
			return "", "", fmt.Errorf("could not mint a token pinned to team %s (HTTP %d): %s — check the team id with `iterion remote teams list` after a login without --team", teamID, code, describeErrorBody(body))
		}
		return "", "", fmt.Errorf("could not mint a token (HTTP %d): %s", code, describeErrorBody(body))
	}
	var pr struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &pr); err != nil || pr.Token == "" {
		return "", "", fmt.Errorf("token endpoint returned no token")
	}
	return pr.Token, teamID, nil
}

// signIn exchanges email+password for the access token of a fresh session.
// It never presents the stored token: a sign-in proves the password alone.
// A refusal answers the HTTP status beside the error, so a caller can tell a
// wrong password (401) from the rest.
func (c *RemoteClient) signIn(ctx context.Context, email, password string) (string, int, error) {
	anon := &RemoteClient{cfg: RemoteConfig{BaseURL: c.cfg.BaseURL}, http: c.http}
	loginBody, _ := json.Marshal(map[string]string{"email": email, "password": password})
	code, body, err := anon.do(ctx, "POST", "/api/auth/login", loginBody, "")
	if err != nil {
		return "", code, err
	}
	if code/100 != 2 {
		return "", code, fmt.Errorf("login failed (HTTP %d): %s", code, describeErrorBody(body))
	}
	var lr struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &lr); err != nil || lr.AccessToken == "" {
		return "", code, fmt.Errorf("login succeeded but no access token was returned (cloud-mode instance required)")
	}
	return lr.AccessToken, code, nil
}

// ChangePassword changes the password of the account the stored token
// belongs to. A personal access token never changes a credential of its own
// account (the server's derivation chokepoint answers 403), so the change
// rides a session the current password signs in, the studio's path: the
// address is read from /api/auth/me (the account as it is now, not the
// address the login was typed with), the sign-in proves the password, and
// POST /api/me/password runs under that session's access token. The change
// ends the account's other sessions, not its personal access tokens: the
// stored token keeps working. The session's refresh token stays in a cookie
// the CLI does not keep, as with `remote login --email`.
func (c *RemoteClient) ChangePassword(ctx context.Context, current, next string) error {
	code, body, err := c.do(ctx, "GET", "/api/auth/me", nil, "")
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return fmt.Errorf("read your account (HTTP %d): %s", code, describeErrorBody(body))
	}
	var me struct {
		User struct {
			Email string `json:"email"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &me); err != nil || me.User.Email == "" {
		return fmt.Errorf("read your account: the answer names no email address")
	}
	accessToken, code, err := c.signIn(ctx, me.User.Email, current)
	if err != nil {
		if code == http.StatusUnauthorized {
			return fmt.Errorf("sign in with the current password: %w (an account that signs in only through SSO has no password yet: set one with Forgot password on the sign-in page)", err)
		}
		return fmt.Errorf("sign in with the current password: %w", err)
	}
	change, _ := json.Marshal(map[string]string{"current_password": current, "new_password": next})
	code, body, err = c.do(ctx, "POST", "/api/me/password", change, accessToken)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return fmt.Errorf("change the password (HTTP %d): %s", code, describeErrorBody(body))
	}
	return nil
}

// firstLine is a body's first line, made fit for a terminal and bounded
// (terminalText).
func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return terminalText(strings.TrimSpace(s), 300)
}
