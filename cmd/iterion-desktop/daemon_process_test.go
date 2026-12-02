//go:build desktop

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const stopHelperEnv = "ITERION_DESKTOP_TEST_STOP_HELPER"

// TestHelperDaemonWaitingForStop is not a test: run as a child process by
// TestStopDaemonProcess_StopsADaemonWaitingForIt, it arms its stop
// requests with runHeadless's daemonStopSignals, reports ready (as the
// daemon becomes discoverable) and exits 0 when a stop arrives.
func TestHelperDaemonWaitingForStop(t *testing.T) {
	if os.Getenv(stopHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	stop := daemonStopSignals()
	os.Stdout.WriteString("ready\n")
	select {
	case <-stop:
	case <-time.After(30 * time.Second):
		os.Exit(3)
	}
	os.Exit(0)
}

const exitHelperEnv = "ITERION_DESKTOP_TEST_EXIT_HELPER"

// TestHelperDaemonLosingTheProjectLock is not a test: run as a child
// process with the project lock held by its parent, it runs the daemon.
func TestHelperDaemonLosingTheProjectLock(t *testing.T) {
	if os.Getenv(exitHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	runHeadless()
	os.Exit(0)
}

const serveHelperEnv = "ITERION_DESKTOP_TEST_SERVE_HELPER"

// TestHelperDaemonServing is not a test: run as a child process, it runs
// the daemon for $ITERION_PROJECT until a stop request.
func TestHelperDaemonServing(t *testing.T) {
	if os.Getenv(serveHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	runHeadless()
	os.Exit(0)
}

// A stopped daemon leaves the registry at once, then exits only once its
// server has shut down: the lame-duck delay (ITERION_SHUTDOWN_DELAY) and
// the drain that turns in-flight runs failed_resumable.
func TestRunHeadless_DrainsItsServerAfterLeavingTheRegistry(t *testing.T) {
	const shutdownDelay = 2 * time.Second
	home := scratchUserDirs(t)
	project := filepath.Join(home, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperDaemonServing$")
	child.Env = append(os.Environ(), serveHelperEnv+"=1", "ITERION_PROJECT="+project,
		"ITERION_SHUTDOWN_DELAY="+shutdownDelay.String())
	var daemonLog strings.Builder
	child.Stdout = &daemonLog
	child.Stderr = &daemonLog
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-done
	})

	var info daemonInfo
	for found := false; !found; {
		select {
		case err := <-done:
			t.Fatalf("daemon exited before serving: %v\n%s", err, daemonLog.String())
		case <-time.After(50 * time.Millisecond):
		}
		if raw, err := os.ReadFile(daemonInfoPath(project)); err == nil && json.Unmarshal(raw, &info) == nil {
			found = true
		}
	}

	stoppedAt := time.Now()
	if err := stopDaemonProcess(info.PID); err != nil {
		t.Fatalf("stopDaemonProcess(%d) = %v", info.PID, err)
	}
	var leftRegistry time.Duration = -1
	for exited := false; !exited; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("daemon exited with %v, want a clean exit on the stop request", err)
			}
			exited = true
		case <-time.After(20 * time.Millisecond):
		}
		if _, err := os.Stat(daemonInfoPath(project)); os.IsNotExist(err) && leftRegistry < 0 {
			leftRegistry = time.Since(stoppedAt)
		}
	}
	ranFor := time.Since(stoppedAt)
	if ranFor < shutdownDelay-200*time.Millisecond {
		t.Fatalf("daemon exited %s after the stop request, within its %s shutdown delay: its server never shut down", ranFor, shutdownDelay)
	}
	if leftRegistry < 0 || leftRegistry > ranFor-time.Second {
		t.Fatalf("registry entry gone %s after the stop request, daemon exited after %s: a GUI could attach to it while it drained", leftRegistry, ranFor)
	}
}

// scratchUserDirs points every per-user directory the daemon resolves
// (config dir for the project lock, data dir for the registry) into the
// test's temp dir.
func scratchUserDirs(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("APPDATA", filepath.Join(home, "appdata"))
	t.Setenv("ITERION_HOME", filepath.Join(home, "iterion"))
	return home
}

// A child that loses the project lock to a daemon still starting outside
// this GUI's spawn mutex (a manual --server-only, an earlier spawn that
// timed out): that daemon is waited for, not reported as a failed open.
func TestAwaitDaemon_WaitsForTheDaemonHoldingTheLock(t *testing.T) {
	home := scratchUserDirs(t)
	project := filepath.Join(home, "project")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	url := "http://" + ln.Addr().String() + "/"

	lock, err := acquireDaemonLockForProject(project)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperDaemonLosingTheProjectLock$")
	child.Env = append(os.Environ(), exitHelperEnv+"=1", "ITERION_PROJECT="+project)
	exitErr := child.Run()
	if !exitedOnHeldLock(exitErr) {
		t.Fatalf("daemon finding its project lock held exited with %v, want exit code %d", exitErr, daemonExitProjectHeld)
	}
	exited := make(chan error, 1)
	exited <- exitErr
	// The daemon holding the lock registers after the child is gone.
	registered := make(chan error, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		registered <- writeDaemonInfo(project, url)
	}()
	got, err := awaitDaemon(project, exited, 10*time.Second)
	if werr := <-registered; werr != nil {
		t.Fatal(werr)
	}
	if err != nil || got != url {
		t.Fatalf("awaitDaemon after the child lost the project lock = %q, %v; want %q, nil", got, err, url)
	}
}

func TestStopDaemonProcess_StopsADaemonWaitingForIt(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDaemonWaitingForStop$")
	cmd.Env = append(os.Environ(), stopHelperEnv+"=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper did not get ready: %q, %v", line, err)
	}
	if err := stopDaemonProcess(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("stopDaemonProcess(%d) = %v, want nil", cmd.Process.Pid, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("helper exited with %v, want a clean exit on the stop request", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("helper still running 10s after stopDaemonProcess")
	}
}

func TestProcessAlive_ThisProcessAndAnExitedChild(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatalf("processAlive(own pid %d) = false, want true", os.Getpid())
	}
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	if processAlive(child.Process.Pid) {
		t.Fatalf("processAlive(exited pid %d) = true, want false", child.Process.Pid)
	}
}

// The probe the GUI runs before attaching: a live pid with a listening
// port is a live daemon. On Windows the signal-0 probe made it false for
// every daemon, so the GUI spawned a second one per open.
func TestDaemonAlive_ALiveProcessWithAListeningPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	url := "http://" + ln.Addr().String() + "/"
	if !daemonAlive(os.Getpid(), url) {
		t.Fatalf("daemonAlive(own pid, %s) = false, want true", url)
	}
}

func TestWriteDaemonInfo_ReportsARegistryItCannotWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	// A file where the registry directory should be: MkdirAll fails.
	if err := os.WriteFile(filepath.Join(home, daemonRegistryDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonInfo(filepath.Join(home, "project"), "http://127.0.0.1:1/"); err == nil {
		t.Fatal("writeDaemonInfo into an unwritable registry = nil, want an error")
	}
}

func TestAwaitDaemon_AChildThatExitsFailsFast(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	exited := make(chan error, 1)
	exited <- errors.New("exit status 1")
	start := time.Now()
	_, err := awaitDaemon(filepath.Join(t.TempDir(), "project"), exited, 20*time.Second)
	if err == nil || !strings.Contains(err.Error(), "exited before serving") {
		t.Fatalf("awaitDaemon after the child exited = %v, want an exited-before-serving error", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("awaitDaemon waited %s after the child exited, want it to stop at once", waited)
	}
}

// Two opens of one project at once (startup and a pane, say): the second
// child would die on the project lock while the first is still starting.
// Serialized, the second caller finds the first daemon instead.
func TestSpawnDaemonForProject_ConcurrentSpawnsShareOneDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	project := filepath.Join(home, "project")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	url := "http://" + ln.Addr().String() + "/"

	var starts atomic.Int32
	orig := startDaemonChild
	t.Cleanup(func() { startDaemonChild = orig })
	startDaemonChild = func(dir string) (<-chan error, int, string, error) {
		exited := make(chan error, 1)
		if starts.Add(1) == 1 {
			// The first child takes a moment to start, then serves.
			go func() {
				time.Sleep(300 * time.Millisecond)
				_ = writeDaemonInfo(dir, url)
			}()
		} else {
			// A later child loses the project lock and dies at once.
			exited <- errors.New("exit status 1")
		}
		return exited, os.Getpid(), "(test)", nil
	}

	var wg sync.WaitGroup
	got := make([]string, 2)
	errs := make([]error, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = spawnDaemonForProject(project)
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] != url {
			t.Errorf("spawn %d = %q, %v; want %q, nil", i, got[i], errs[i], url)
		}
	}
	if n := starts.Load(); n != 1 {
		t.Errorf("%d daemon children started for one project, want 1", n)
	}
}

// The child dies on the project lock when a daemon already serves the
// project: that daemon is the answer, not an error.
func TestAwaitDaemon_AttachesToTheDaemonAlreadyServing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	project := filepath.Join(home, "project")
	url := "http://" + ln.Addr().String() + "/"
	if err := writeDaemonInfo(project, url); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	exited <- errors.New("exit status 1")
	got, err := awaitDaemon(project, exited, 20*time.Second)
	if err != nil || got != url {
		t.Fatalf("awaitDaemon = %q, %v; want %q, nil", got, err, url)
	}
}
