//go:build desktop

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startStopWaiter runs TestHelperDaemonWaitingForStop as a child that
// exits 0 on a stop request (SIGTERM, or its stop event on Windows) and
// returns its pid with a channel that reports its exit.
func startStopWaiter(t *testing.T) (int, <-chan error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDaemonWaitingForStop$")
	cmd.Env = append(os.Environ(), stopHelperEnv+"=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper did not get ready: %q, %v", line, err)
	}
	// The exit is sent once, then the channel closes: a test may read the
	// exit and the cleanup still returns.
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd.Process.Pid, done
}

// closedPortURL is a loopback URL nothing listens on: the port of a
// listener that has been closed.
func closedPortURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String() + "/"
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return url
}

// assertStillRunning fails the test with failure, which names the call
// and the process it had to leave alone, if that process exits.
func assertStillRunning(t *testing.T, done <-chan error, failure string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s (exit %v)", failure, err)
	case <-time.After(2 * time.Second):
	}
}

// A registry entry outlives a daemon that died without cleaning up, and
// its pid may since belong to an unrelated process. Removing the project
// must not stop that process.
func TestStopDaemonForRemovedProject_LeavesAReusedPidAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	project := filepath.Join(home, "project")
	pid, done := startStopWaiter(t)
	writeStaleRegistryEntry(t, project, daemonInfo{URL: closedPortURL(t), PID: pid, ProjectDir: project})

	(&App{}).stopDaemonForRemovedProject(project)

	assertStillRunning(t, done, "stopDaemonForRemovedProject stopped the process behind a stale registry entry")
	if _, err := os.Stat(daemonInfoPath(project)); !os.IsNotExist(err) {
		t.Fatalf("registry entry of the removed project still there: %v", err)
	}
}

// The quit dialog lists live daemons, then waits for the operator: a
// daemon listed may die, and its pid be reused, before the answer.
func TestStopAllDaemons_LeavesAReusedPidAlone(t *testing.T) {
	pid, done := startStopWaiter(t)
	stopAllDaemons([]daemonInfo{{PID: pid, URL: closedPortURL(t), ProjectDir: "/gone"}})
	assertStillRunning(t, done, "stopAllDaemons stopped the process behind a stale registry entry")
}

// The guard still lets a live daemon (its pid running, its port
// answering) be stopped.
func TestStopRegisteredDaemon_StopsALiveDaemon(t *testing.T) {
	pid, done := startStopWaiter(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := stopRegisteredDaemon(daemonInfo{PID: pid, URL: "http://" + ln.Addr().String() + "/"}); err != nil {
		t.Fatalf("stopRegisteredDaemon(live daemon) = %v, want nil", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon exited with %v, want a clean exit on the stop request", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon still running 10s after stopRegisteredDaemon")
	}
}

// writeStaleRegistryEntry writes a project's registry entry as a daemon
// that died without cleaning up leaves it.
func writeStaleRegistryEntry(t *testing.T, project string, info daemonInfo) {
	t.Helper()
	target := daemonInfoPath(project)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

// listeningURL is a loopback URL a listener answers on until the test ends.
func listeningURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return "http://" + ln.Addr().String() + "/"
}

// "/a/b" and "/a-b" share one registry key, so removing the first project
// reads the second one's entry: its live daemon is not the removed
// project's, and neither is its entry.
func TestStopDaemonForRemovedProject_LeavesAnotherProjectsDaemonAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	removed := filepath.Join(home, "a", "b")
	other := filepath.Join(home, "a-b")
	if daemonInfoPath(removed) != daemonInfoPath(other) {
		t.Fatalf("test premise: %s and %s no longer share a registry file", removed, other)
	}
	pid, done := startStopWaiter(t)
	writeStaleRegistryEntry(t, other, daemonInfo{URL: listeningURL(t), PID: pid, ProjectDir: other})

	(&App{}).stopDaemonForRemovedProject(removed)

	assertStillRunning(t, done, "stopDaemonForRemovedProject of an aliased project stopped the live daemon of the project sharing its registry key")
	if _, err := os.Stat(daemonInfoPath(other)); err != nil {
		t.Fatalf("registry entry of project %s removed with project %s: %v", other, removed, err)
	}
}

// A live daemon the stop request does not reach (on Windows, one started
// by an older Studio) still holds its project: its entry stays, so the
// quit dialog still lists it.
func TestStopDaemonForRemovedProject_KeepsTheEntryOfADaemonItCouldNotStop(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	project := filepath.Join(home, "project")
	orig := requestDaemonStop
	t.Cleanup(func() { requestDaemonStop = orig })
	requestDaemonStop = func(pid int) error { return fmt.Errorf("daemon pid=%d accepts no stop request", pid) }
	writeStaleRegistryEntry(t, project, daemonInfo{URL: listeningURL(t), PID: os.Getpid(), ProjectDir: project})

	(&App{}).stopDaemonForRemovedProject(project)

	if _, err := os.Stat(daemonInfoPath(project)); err != nil {
		t.Fatalf("registry entry of a live daemon the stop did not reach was removed: %v", err)
	}
}
