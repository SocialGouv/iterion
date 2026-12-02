//go:build desktop

package main

import (
	"context"
	"path/filepath"
	"slices"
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
