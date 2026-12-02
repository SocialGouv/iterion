//go:build desktop

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	iserver "github.com/SocialGouv/iterion/pkg/server"
	"github.com/SocialGouv/iterion/pkg/server/projects"
)

// serveStudio starts a real local studio server on dir, the server the
// desktop embeds: its GET /api/server/info is what the attach-off gate reads,
// and its POST /api/projects/switch is the switch a pane's project switcher
// sends. It returns the server's URL with a trailing slash, as embeddedURL
// holds it.
func serveStudio(t *testing.T, dir string) string {
	t.Helper()
	s := iserver.New(iserver.Config{WorkDir: dir, StoreDir: filepath.Join(dir, ".iterion"), DisableAuth: true, SkipProjectRegistration: true}, iterlog.New(iterlog.LevelError, os.Stderr))
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		hs.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return hs.URL + "/"
}

// With daemons opted out, a project other than the current one cannot open
// in a pane: the refusal says why instead of spawning the daemon the
// operator turned off.
func TestOpenLocalConn_AttachOffRefusesAnotherProject(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	app := &App{embeddedURL: serveStudio(t, t.TempDir())}
	err := app.openLocalConn(&Project{ID: "other", Name: "other", Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "ITERION_DESKTOP_ATTACH_DAEMON") {
		t.Fatalf("openLocalConn with daemons off = %v, want a refusal naming ITERION_DESKTOP_ATTACH_DAEMON", err)
	}
	if app.lookupConn("other") != nil {
		t.Fatal("a refused project was registered as a connection")
	}
}

// The project the embedded server serves opens on it — even with nothing in
// the registry (after the first-run wizard or a switch restarted the server)
// or with a stale entry on the previous port — and on the embedded server's
// own URL, not serverURL (which a cloud connection may have taken over).
func TestOpenLocalConn_AttachOffOpensTheEmbeddedProject(t *testing.T) {
	scratchUserDirs(t)
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	dir := t.TempDir()
	embedded := serveStudio(t, dir)
	for name, app := range map[string]*App{
		"empty registry": {},
		"stale entry":    withConn(&App{}, &activeConn{id: "current", kind: ProjectKindLocal, serverURL: "http://127.0.0.1:5555/"}),
	} {
		app.embeddedURL = embedded
		app.serverURL = "https://cloud.example/"
		if err := app.openLocalConn(&Project{ID: "current", Name: "current", Dir: dir}); err != nil {
			t.Fatalf("%s: openLocalConn(embedded project) with daemons off = %v, want nil", name, err)
		}
		if c := app.lookupConn("current"); c == nil || c.serverURL != embedded {
			t.Fatalf("%s: registered %+v, want the embedded server %s", name, c, embedded)
		}
	}
}

// fakeEmbeddedServer stands in the embedded server's lifecycle: Start
// returns addr (a real studio server's address when the test opens a pane on
// it) or err.
type fakeEmbeddedServer struct {
	addr string
	err  error
	// onStart, when set, runs inside Start: the window in which the stopped
	// server is not yet back.
	onStart func()
}

func (f *fakeEmbeddedServer) Start(context.Context, string, string) (string, error) {
	if f.onStart != nil {
		f.onStart()
	}
	return f.addr, f.err
}

// A restart that stops the embedded server and fails to start it again
// leaves nothing to open a pane on: the previous project is refused, not
// registered on the dead port.
func TestOpenLocalConn_AttachOffRefusesAfterAFailedRestart(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	orig := windowReloader
	windowReloader = nil
	t.Cleanup(func() { windowReloader = orig })
	cfg := NewConfig()
	a := cfg.AddProject(t.TempDir())
	srv := &fakeEmbeddedServer{addr: "127.0.0.1:7777"}
	app := &App{config: cfg, server: srv}
	if _, err := app.restartServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg.AddProject(t.TempDir())
	srv.err = errors.New("bind failed")
	if _, err := app.restartServerForCurrentProject(context.Background()); err == nil {
		t.Fatal("restart with a failing Start = nil error")
	}
	if c := app.lookupConn(a.ID); c != nil {
		t.Fatalf("%s still registered after a failed restart as %+v, want it gone with the stopped server", a.ID, c)
	}
	if err := app.openLocalConn(&a); err == nil {
		t.Fatalf("openLocalConn(%s) after a failed restart = nil, want a refusal (registered %+v)", a.ID, app.lookupConn(a.ID))
	}
}
func (f *fakeEmbeddedServer) Stop() {}

// A project switch restarts the embedded server on a new port without
// touching the registry: with daemons off, the switched-to project still
// opens, on the new port.
func TestOpenLocalConn_AttachOffOpensTheProjectASwitchRestartedOn(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	orig := windowReloader
	windowReloader = nil // no webview here
	t.Cleanup(func() { windowReloader = orig })
	cfg := NewConfig()
	p := cfg.AddProject(t.TempDir())
	studio := serveStudio(t, p.Dir)
	addr := strings.TrimSuffix(strings.TrimPrefix(studio, "http://"), "/")
	app := &App{config: cfg, server: &fakeEmbeddedServer{addr: addr}}
	if _, err := app.restartServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.openLocalConn(&p); err != nil {
		t.Fatalf("openLocalConn(switched-to project) with daemons off = %v, want nil", err)
	}
	if c := app.lookupConn(p.ID); c == nil || c.serverURL != studio {
		t.Fatalf("registered %+v, want the restarted embedded server %s", c, studio)
	}
}

// With daemons off, a run served from another project's store deep-links to
// the embedded server, never to that project's daemon nor to a cloud
// connection holding serverURL; with no embedded server running, to ""
// (relative links).
func TestGetDaemonURLForStore_AttachOffStaysOnTheEmbeddedServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	project := filepath.Join(home, "other")
	writeDaemonInfo(project, "http://"+ln.Addr().String()+"/")
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)

	store := filepath.Join(home, "projects", encodeProjectDirKey(project))
	for name, app := range map[string]*App{
		"embedded current":        {serverURL: "http://127.0.0.1:2/", embeddedURL: "http://127.0.0.1:2/"},
		"cloud current":           {serverURL: "https://cloud.example/", embeddedURL: "http://127.0.0.1:2/"},
		"after a failed restart":  {serverURL: "http://127.0.0.1:3/", embeddedURL: ""},
		"cloud, nothing embedded": {serverURL: "https://cloud.example/"},
	} {
		got, err := app.GetDaemonURLForStore(store)
		if err != nil || got != app.embeddedURL {
			t.Errorf("%s: GetDaemonURLForStore with daemons off = %q, %v; want the embedded server's %q", name, got, err, app.embeddedURL)
		}
	}
}

// A pane's project switcher swaps the embedded server's work dir in place,
// on the same URL, and the App does not hear of it. With daemons off, the
// project the server serves NOW opens, the one it started on is refused, and
// the refusal names that switch as a way out.
func TestOpenLocalConn_AttachOffFollowsAnInPaneProjectSwitch(t *testing.T) {
	home := scratchUserDirs(t)
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	cfg := NewConfig()
	alpha := cfg.AddProject(filepath.Join(home, "alpha"))
	beta := cfg.AddProject(filepath.Join(home, "beta"))
	for _, p := range []Project{alpha, beta} {
		if err := os.MkdirAll(p.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !cfg.SetCurrentProject(alpha.ID) {
		t.Fatal("set current alpha")
	}
	// The desktop config and the server's project registry are one file;
	// under go test the server keeps it in a directory of the test process.
	regPath, err := projects.Path()
	if err != nil {
		t.Fatal(err)
	}
	cfg.path = regPath
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	studio := serveStudio(t, alpha.Dir)
	addr := strings.TrimSuffix(strings.TrimPrefix(studio, "http://"), "/")
	app := &App{config: cfg, server: &fakeEmbeddedServer{addr: addr}}
	if err := app.startServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.openLocalConn(&alpha); err != nil {
		t.Fatalf("openLocalConn(alpha) before the switch = %v, want nil", err)
	}

	resp, err := http.Post(studio+"api/projects/switch", "application/json", strings.NewReader(`{"id":"`+beta.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/projects/switch to beta = %s", resp.Status)
	}

	if err := app.openLocalConn(&beta); err != nil {
		t.Fatalf("openLocalConn(beta) after the pane switched the server to it = %v, want nil", err)
	}
	if c := app.lookupConn(beta.ID); c == nil || c.serverURL != studio {
		t.Fatalf("beta registered as %+v, want the embedded server %s", c, studio)
	}
	err = app.openLocalConn(&alpha)
	if err == nil {
		t.Fatal("openLocalConn(alpha) after the server switched to beta = nil, want a refusal")
	}
	for _, want := range []string{`"alpha"`, "project switcher (Ctrl+P)", "unset ITERION_DESKTOP_ATTACH_DAEMON"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}
}
