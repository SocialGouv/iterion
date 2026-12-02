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

// With daemons off, the refusal of another project names a way out the
// desktop offers. The workspace has no project switch (a pane cannot call
// the bindings), so it names the setting and a restart, not a switch.
func TestOpenLocalConn_AttachOffRefusalNamesAWayOut(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	forbidDaemonSpawn(t)
	app := &App{embeddedProjectID: "current", embeddedURL: "http://127.0.0.1:6666/"}
	err := app.openLocalConn(&Project{ID: "other", Name: "beta", Dir: t.TempDir()})
	if err == nil {
		t.Fatal("openLocalConn(another project) with daemons off = nil, want a refusal")
	}
	msg := err.Error()
	for _, want := range []string{`"beta"`, "unset ITERION_DESKTOP_ATTACH_DAEMON", "restart Studio"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(strings.ToLower(msg), "switch") {
		t.Errorf("refusal %q points at a project switch the workspace does not offer", msg)
	}
}

// With daemons off, neither a pane's open nor a run deep-link starts a
// daemon, whether or not one is registered for the project.
func TestAttachOff_NoPathSpawnsADaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	t.Setenv("ITERION_DESKTOP_ATTACH_DAEMON", "0")
	spawns := forbidDaemonSpawn(t)

	app := &App{embeddedProjectID: "current", embeddedURL: "http://127.0.0.1:6666/", serverURL: "http://127.0.0.1:6666/"}
	other := filepath.Join(home, "other")
	if err := app.openLocalConn(&Project{ID: "other", Name: "other", Dir: other}); err == nil {
		t.Errorf("openLocalConn(other) with daemons off = nil, want a refusal")
	}
	store := filepath.Join(home, "projects", encodeProjectDirKey(other))
	if got, err := app.GetDaemonURLForStore(store); err != nil || got != app.serverURL {
		t.Errorf("GetDaemonURLForStore(other) with daemons off = %q, %v; want the embedded %q", got, err, app.serverURL)
	}
	if n := spawns.Load(); n != 0 {
		t.Fatalf("%d daemon spawn(s) with daemons off, want 0", n)
	}
}
