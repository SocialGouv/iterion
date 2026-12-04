package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/configshare"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
)

// A disk-backed CAS double at the forge seam only. Auth cookies, current team
// membership, projection, validation, handlers and delivery audit are real.
// This does not claim a GitHub commit or Mongo durability proof.
type pilotFile struct {
	mu   sync.Mutex
	path string
}

func (f *pilotFile) read() (forge.FileRef, error) {
	b, err := os.ReadFile(f.path)
	return forge.FileRef{Content: b, SHA: fmt.Sprintf("%x", sha256.Sum256(b))}, err
}
func (f *pilotFile) GetFile(context.Context, string, string, string) (forge.FileRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.read()
}
func (f *pilotFile) PutFile(_ context.Context, _ string, in forge.PutFile) (forge.FileRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, err := f.read()
	if err != nil {
		return forge.FileRef{}, err
	}
	if cur.SHA != in.PrevSHA {
		return forge.FileRef{}, forge.ErrFileConflict
	}
	if err := os.WriteFile(f.path, in.Content, 0600); err != nil {
		return forge.FileRef{}, err
	}
	return f.read()
}

func TestConfigEditorPilotHTTP(t *testing.T) {
	f := teamTokenMintFixture(t)
	s := f.s
	ctx := context.Background()
	seedTeam(t, s, "t1", "pilot")
	user, err := f.svc.Register(ctx, "pilot@example.test", "pilot-test-password-9", "", "", "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	membership := identity.Membership{UserID: user.User.ID, TeamID: "t1", Role: identity.RoleConfigEditor}
	if err := s.authStore().UpsertMembership(ctx, membership); err != nil {
		t.Fatal(err)
	}
	file := &pilotFile{path: filepath.Join(t.TempDir(), "feed-watch.json")}
	if err := os.WriteFile(file.path, []byte(shareTestConfig), 0600); err != nil {
		t.Fatal(err)
	}
	s.configShareFC = func(context.Context, *configshare.Share) (forge.FileClient, error) { return file, nil }
	sh := &configshare.Share{ID: "vigie", TenantID: "t1", BotID: "feed-watch", Label: "Veille accessibilité", Category: "a11y", ConfigPath: "feed-watch.json", RepoURL: "https://github.com/pilot/fixture", RepoRef: "main", AllowedPaths: []string{"categories.a11y.feeds", "categories.a11y.editorial"}, VisiblePaths: []string{"categories.a11y.feeds", "categories.a11y.editorial", "categories.a11y.digest_title"}, Enabled: true}
	if err := s.configShares.Create(ctx, sh); err != nil {
		t.Fatal(err)
	}
	server := f.srv
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	call := func(method, path, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", server.URL)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.StatusCode, status, data)
		}
		return data
	}
	call("POST", "/api/auth/login", `{"email":"pilot@example.test","password":"pilot-test-password-9"}`, 200)
	const endpoint = "/api/teams/t1/config-editor/shares/vigie/config"
	read := call("GET", endpoint, "", 200)
	for _, secret := range []string{"cyber", "sinks", "internal"} {
		if strings.Contains(string(read), secret) {
			t.Fatalf("projection leaked %s", secret)
		}
	}
	var got struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(read, &got); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"sha":%q,"patch":{"categories":{"a11y":{"editorial":"pilot persisted"}}}}`, got.SHA)
	call("PATCH", endpoint, payload, 200)
	call("PATCH", endpoint, payload, 409)
	fresh := call("GET", endpoint, "", 200)
	if !strings.Contains(string(fresh), "pilot persisted") {
		t.Fatal("write not persisted")
	}
	if err := json.Unmarshal(fresh, &got); err != nil {
		t.Fatal(err)
	}
	call("PATCH", endpoint, fmt.Sprintf(`{"sha":%q,"patch":{"categories":{"cyber":{"editorial":"escape"}}}}`, got.SHA), 400)
	membership.Role = identity.RoleViewer
	if err := s.authStore().UpsertMembership(ctx, membership); err != nil {
		t.Fatal(err)
	}
	call("PATCH", endpoint, payload, 403)
	call("GET", endpoint, "", 403)
	membership.Role = identity.RoleConfigEditor
	if err := s.authStore().UpsertMembership(ctx, membership); err != nil {
		t.Fatal(err)
	}
	sh.ReadOnly = true
	if err := s.configShares.Update(ctx, sh); err != nil {
		t.Fatal(err)
	}
	call("PATCH", endpoint, payload, 403)
	sh.ReadOnly = false
	if err := s.configShares.Update(ctx, sh); err != nil {
		t.Fatal(err)
	}
	deliveries, err := s.configShares.ListDeliveries(ctx, "vigie", 20)
	if err != nil || len(deliveries) != 3 {
		t.Fatalf("expected success, conflict and rejected patch audit: %d %v", len(deliveries), err)
	}
	serveConfigEditorFixture(t, s, "ITERION_CONFIG_PILOT_SERVE")
}

func serveConfigEditorFixture(t *testing.T, s *Server, variable string) {
	t.Helper()
	// Optional browser bridge: ephemeral loopback server and synthetic account.
	// No test bypass endpoint is added to production. The normal suite never waits.
	if os.Getenv(variable) == "1" {
		listener, err := net.Listen("tcp", "127.0.0.1:5195")
		if err != nil {
			t.Fatal(err)
		}
		browserServer := httptest.NewUnstartedServer(s.Handler())
		_ = browserServer.Listener.Close()
		browserServer.Listener = listener
		browserServer.Start()
		defer browserServer.Close()
		// Playwright owns the process group and its cancellation/teardown.
		// This deadline also bounds a manually launched fixture.
		<-time.After(10 * time.Minute)
		t.Fatal("browser pilot timed out")
	}
}
