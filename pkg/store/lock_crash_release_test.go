package store

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A lock held by a process that dies is free again: the OS releases flock and
// LockFileEx with the holder's handle, so nothing has to reclaim it.
func TestLockFileReleasedWhenItsHolderDies(t *testing.T) {
	const envPath = "ITERION_TEST_LOCK_CRASH_PATH"
	if path := os.Getenv(envPath); path != "" {
		lock, err := lockFile(path, "crash probe")
		if err != nil {
			t.Fatalf("child lock: %v", err)
		}
		os.Stdout.WriteString("locked\n")
		time.Sleep(time.Minute)
		runtime.KeepAlive(lock)
		t.Fatal("child outlived its kill")
	}
	path := filepath.Join(t.TempDir(), ".lock")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestLockFileReleasedWhenItsHolderDies$")
	cmd.Env = append(os.Environ(), childHomeEnv(t), envPath+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "locked\n" {
		t.Fatalf("child never reported its lock: %q %v", line, err)
	}
	if held, err := lockFile(path, "parent"); err == nil {
		_ = held.Unlock()
		t.Fatal("parent locked a path its live child holds")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waited = true
	// Windows documents the release of a dead process's LockFileEx ranges as
	// prompt but not synchronous with its exit: bounded wait, as contenders do.
	again, err := acquireFileLockRetry(path, "parent", 5*time.Second)
	if err != nil {
		t.Fatalf("lock after its holder died = %v, want free", err)
	}
	_ = again.Unlock()
}
