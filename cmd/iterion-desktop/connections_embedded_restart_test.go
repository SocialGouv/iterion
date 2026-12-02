//go:build desktop

package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// forbidDaemonSpawn stands in a daemon child that fails the test: with
// daemons off, no path may start one.
func forbidDaemonSpawn(t *testing.T) *atomic.Int32 {
	t.Helper()
	var spawns atomic.Int32
	orig := startDaemonChild
	t.Cleanup(func() { startDaemonChild = orig })
	startDaemonChild = func(dir string) (<-chan error, int, string, error) {
		spawns.Add(1)
		t.Errorf("a daemon was spawned for %s with ITERION_DESKTOP_ATTACH_DAEMON=0", dir)
		return nil, 0, "", context.Canceled
	}
	return &spawns
}

// A restart of the embedded server (a project switch, the first-run wizard,
// removing the current project) brings it back on another port. The panes
// registered on the stopped server leave the registry, so the reloaded
// workspace does not mount them on a closed port; the project the server now
// serves is registered on its new URL, as at startup; a cloud pane stays.
// Both settings: with daemons on, the embedded server is the fallback when
// attach fails at startup, and restarts the same way.
func TestRestartEmbeddedServer_DropsThePanesOfTheStoppedServer(t *testing.T) {
	for _, attach := range []string{"0", "1"} {
		t.Run("ITERION_DESKTOP_ATTACH_DAEMON="+attach, func(t *testing.T) {
			t.Setenv("ITERION_HOME", t.TempDir())
			t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", attach)
			forbidDaemonSpawn(t)
			orig := windowReloader
			windowReloader = nil
			t.Cleanup(func() { windowReloader = orig })

			cfg := NewConfig()
			alpha := cfg.AddProject(filepath.Join(t.TempDir(), "alpha"))
			srv := &fakeEmbeddedServer{addr: "127.0.0.1:7777"}
			app := &App{config: cfg, server: srv}
			if err := app.startServerForCurrentProject(context.Background()); err != nil {
				t.Fatal(err)
			}
			app.mu.Lock()
			app.registerConnLocked(&activeConn{id: alpha.ID, kind: ProjectKindLocal, serverURL: app.serverURL})
			app.registerConnLocked(&activeConn{id: "cloud", kind: ProjectKindCloud, serverURL: "https://cloud.example/"})
			app.mu.Unlock()

			beta := cfg.AddProject(filepath.Join(t.TempDir(), "beta")) // now current
			srv.addr = "127.0.0.1:8888"
			if _, err := app.restartServerForCurrentProject(context.Background()); err != nil {
				t.Fatal(err)
			}

			open := app.GetOpenConnections()
			slices.Sort(open)
			want := []string{beta.ID, "cloud"}
			slices.Sort(want)
			if !slices.Equal(open, want) {
				t.Fatalf("open connections after the restart = %v, want %v (alpha=%s on the stopped server)", open, want, alpha.ID)
			}
			if c := app.lookupConn(beta.ID); c == nil || c.serverURL != "http://127.0.0.1:8888/" {
				t.Fatalf("switched-to project registered as %+v, want the restarted server", c)
			}
		})
	}
}

// With daemons on and the embedded server as the startup fallback, a pane
// opened while the server restarts finds its entry still registered and
// reuses it: no daemon is spawned for a project the server is coming back
// on. The entry leaves the registry once the restart is through.
func TestRestartEmbeddedServer_AnOpenMidRestartSpawnsNoDaemon(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "1")
	var spawns atomic.Int32
	origSpawn := startDaemonChild
	t.Cleanup(func() { startDaemonChild = origSpawn })
	startDaemonChild = func(dir string) (<-chan error, int, string, error) {
		spawns.Add(1)
		return nil, 0, "", context.Canceled
	}
	origReload := windowReloader
	windowReloader = nil
	t.Cleanup(func() { windowReloader = origReload })

	cfg := NewConfig()
	alpha := cfg.AddProject(filepath.Join(t.TempDir(), "alpha"))
	srv := &fakeEmbeddedServer{addr: "127.0.0.1:7777"}
	app := &App{config: cfg, server: srv}
	if err := app.startServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.registerConnLocked(&activeConn{id: alpha.ID, kind: ProjectKindLocal, serverURL: app.serverURL})
	app.mu.Unlock()

	cfg.AddProject(filepath.Join(t.TempDir(), "beta")) // now current
	srv.addr = "127.0.0.1:8888"
	var midErr error
	srv.onStart = func() { midErr = app.openLocalConn(&alpha) }
	if _, err := app.restartServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := spawns.Load(); n != 0 {
		t.Fatalf("an open during the restart spawned %d daemon(s) (open error: %v), want 0", n, midErr)
	}
	if midErr != nil {
		t.Fatalf("openLocalConn(alpha) during the restart = %v, want the registered entry reused", midErr)
	}
	if c := app.lookupConn(alpha.ID); c != nil {
		t.Fatalf("alpha still registered after the restart as %+v, want it gone with the stopped server", c)
	}
}

// The shell activates the first open connection after a reload, so the
// order is a fact, not map iteration: the current connection first, then the
// others by id.
func TestGetOpenConnections_CurrentFirstThenByID(t *testing.T) {
	cfg := NewConfig()
	cur := cfg.AddProject(filepath.Join(t.TempDir(), "current"))
	app := &App{config: cfg}
	app.mu.Lock()
	// "!a" and "!b" sort before any hex project id: the current one is
	// first only because it is current.
	for _, id := range []string{"!b", cur.ID, "!a"} {
		app.registerConnLocked(&activeConn{id: id, kind: ProjectKindLocal, serverURL: "http://127.0.0.1:7777/"})
	}
	app.mu.Unlock()
	want := []string{cur.ID, "!a", "!b"}
	for range 20 {
		if got := app.GetOpenConnections(); !slices.Equal(got, want) {
			t.Fatalf("GetOpenConnections() = %v, want %v", got, want)
		}
	}
}

// With daemons on and the embedded server as the startup fallback, a restart
// onto a project already open on its own daemon leaves that pane on the
// daemon: its runs keep their pane, and the embedded server does not take
// the entry over.
func TestRestartEmbeddedServer_KeepsTheCurrentProjectsDaemonPane(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "1")
	origReload := windowReloader
	windowReloader = nil
	t.Cleanup(func() { windowReloader = origReload })

	cfg := NewConfig()
	cfg.AddProject(filepath.Join(t.TempDir(), "alpha"))
	srv := &fakeEmbeddedServer{addr: "127.0.0.1:7777"}
	app := &App{config: cfg, server: srv}
	if err := app.startServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	beta := cfg.AddProject(filepath.Join(t.TempDir(), "beta")) // now current
	const daemon = "http://127.0.0.1:9999/"
	app.mu.Lock()
	app.registerConnLocked(&activeConn{id: beta.ID, kind: ProjectKindLocal, serverURL: daemon})
	app.mu.Unlock()

	srv.addr = "127.0.0.1:8888"
	if _, err := app.restartServerForCurrentProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := app.lookupConn(beta.ID); c == nil || c.serverURL != daemon {
		t.Fatalf("beta registered as %+v after the restart, want its daemon %s kept", c, daemon)
	}
}

// With daemons off, the refusal of another project names the ways out the
// desktop offers: switching the embedded server from its pane, or turning
// daemons back on.
func TestOpenLocalConn_AttachOffRefusalNamesAWayOut(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	app := &App{embeddedURL: serveStudio(t, t.TempDir())}
	err := app.openLocalConn(&Project{ID: "other", Name: "beta", Dir: t.TempDir()})
	if err == nil {
		t.Fatal("openLocalConn(another project) with daemons off = nil, want a refusal")
	}
	msg := err.Error()
	for _, want := range []string{`"beta"`, "project switcher (Ctrl+P)", "unset ITERION_DESKTOP_ATTACH_DAEMON", "restart Studio"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not contain %q", msg, want)
		}
	}
}

// With daemons off, neither a pane's open nor a run deep-link starts a
// daemon, whether or not one is registered for the project.
func TestAttachOff_NoPathSpawnsADaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	spawns := forbidDaemonSpawn(t)

	app := &App{embeddedURL: serveStudio(t, t.TempDir())}
	app.serverURL = app.embeddedURL
	other := filepath.Join(home, "other")
	if err := app.openLocalConn(&Project{ID: "other", Name: "other", Dir: other}); err == nil {
		t.Errorf("openLocalConn(other) with daemons off = nil, want a refusal")
	}
	store := filepath.Join(home, "projects", encodeProjectDirKey(other))
	if got, err := app.GetDaemonURLForStore(store); err != nil || got != app.embeddedURL {
		t.Errorf("GetDaemonURLForStore(other) with daemons off = %q, %v; want the embedded %q", got, err, app.embeddedURL)
	}
	if n := spawns.Load(); n != 0 {
		t.Fatalf("%d daemon spawn(s) with daemons off, want 0", n)
	}
}
