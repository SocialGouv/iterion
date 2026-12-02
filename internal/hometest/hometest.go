// Package hometest keeps a test binary off the operator's homes: the iterion
// home (ITERION_HOME) and the user home (HOME).
package hometest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/envtrust"
	"github.com/SocialGouv/iterion/pkg/store"
)

const (
	homePrefix     = "iterion-test-home-"
	userHomePrefix = "iterion-test-user-home-"
)

// removeAttempts and removeBackoff bound how long a home is waited on for a
// goroutine a test left running to stop writing into it.
const (
	removeAttempts = 5
	removeBackoff  = 100 * time.Millisecond
)

// inheritedRealIterionHome is the iterion home the binary inherited — the
// operator's real one, captured before any TestMain replaces the
// environment. Empty when none resolves. Patchable in tests: the guard's
// witnesses point it at a directory they own, never at the real one.
var inheritedRealIterionHome = inheritedRealHome(store.HomeEnvName())

// inheritedRealHome resolves the iterion home from the inherited environment
// the way pkg/store does: ITERION_HOME, else .iterion under the user home
// named by homeEnv — the variable os.UserHomeDir reads on this platform,
// USERPROFILE on Windows, where HOME is normally unset.
func inheritedRealHome(homeEnv string) string {
	if v := strings.TrimSpace(envtrust.Inherited("ITERION_HOME")); v != "" {
		return filepath.Clean(v)
	}
	if h := strings.TrimSpace(envtrust.Inherited(homeEnv)); h != "" {
		return filepath.Join(filepath.Clean(h), store.StoreDirName)
	}
	return ""
}

// realHomeTestEntries names the test-key stores sitting in the real home's
// projects directory. The keys are exact (#2011): "-tmp-Test*" for a
// workdir under the default temp root, "-<temp-root-encoded>-Test*" for one
// under the temp dir this process inherited. A blanket "-tmp-*" would name
// real projects too — real ones live under /tmp as well. A home that does
// not exist names nothing; an unreadable one is reported, not failed on —
// an unreadable home is not a leak.
func realHomeTestEntries() map[string]bool {
	if inheritedRealIterionHome == "" {
		return nil
	}
	projects := filepath.Join(inheritedRealIterionHome, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "hometest: scan the real home's projects %s: %v\n", projects, err)
		}
		return nil
	}
	tmpPrefix := store.EncodeWorkDirKey(os.TempDir()) + "-Test"
	out := make(map[string]bool)
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "-tmp-Test") || strings.HasPrefix(n, tmpPrefix) {
			out[n] = true
		}
	}
	return out
}

// Isolate points ITERION_HOME at a directory it creates for this test
// process, runs run, then removes that directory and the one pkg/store
// creates for a test that clears ITERION_HOME. It returns run's exit code,
// or 1 when a home cannot be created or is left behind. Wrap the TestMain of
// a package whose tests reach the iterion home — run stores, installed
// plugins, the global runs view:
//
//	func TestMain(m *testing.M) { os.Exit(hometest.Isolate(m.Run)) }
//
// An ITERION_HOME already set in the environment is replaced for the
// process: it names the operator's real data, which no test may touch. A
// test that needs its own home still t.Setenv's one over this. The
// planted-names marker an iterion process above the test run may have exported
// (internal/envtrust) is dropped too: it would make the home set here read as
// one a project `.env` planted.
//
// After the run, the real home's projects directory is scanned again: a
// test-key store that GAINED an entry over the run fails the suite — a
// test pointed a workdir's store at the operator's data (#2714). Entries
// the home already held fail nothing: the home is shared with the
// operator's live studio, whose legitimate writes are not leaks.
func Isolate(run func() int) int {
	before := realHomeTestEntries()
	code := isolateHome("ITERION_HOME", homePrefix, "test iterion home", func() int {
		if err := os.Unsetenv(envtrust.EnvPlantedNames); err != nil {
			fmt.Fprintf(os.Stderr, "hometest: drop %s: %v\n", envtrust.EnvPlantedNames, err)
			return 1
		}
		return run()
	})
	if err := store.ReleaseTestIterionHomeForTests(); err != nil {
		fmt.Fprintf(os.Stderr, "hometest: %v\n", err)
		code = failed(code)
	}
	after := realHomeTestEntries()
	leaked := make([]string, 0, len(after))
	for n := range after {
		if !before[n] {
			leaked = append(leaked, n)
		}
	}
	if len(leaked) > 0 {
		sort.Strings(leaked)
		fmt.Fprintf(os.Stderr, "hometest: the suite leaked %d test store(s) into the real iterion home %s: %s — a test pointed a workdir's store at the operator's data (#2714)\n", len(leaked), inheritedRealIterionHome, strings.Join(leaked, "; "))
		code = failed(code)
	}
	return code
}

// ChildHomeEnv is the ITERION_HOME entry for a test binary that re-executes
// itself: a fresh directory t owns. Append it after the inherited
// environment — os/exec keeps the last value of a repeated key:
//
//	cmd.Env = append(os.Environ(), hometest.ChildHomeEnv(t), "MY_CHILD=1")
//
// The child's Isolate reads the ITERION_HOME it inherits as the operator's
// real home and fails its run when a test-key store appears there. Inheriting
// the parent's isolated home, the child would report the store a parallel
// test of the parent creates in that home. The user home needs no entry: the
// real-home scan reads it only when ITERION_HOME is empty, which this entry
// never leaves, and the child's IsolateUserHome replaces HOME before any test.
func ChildHomeEnv(t testing.TB) string {
	t.Helper()
	return "ITERION_HOME=" + t.TempDir()
}

// IsolateUserHome points HOME at an empty directory it creates for this test
// process, runs run, then removes that directory. It returns run's exit code,
// or 1 when the home cannot be created or is left behind. Wrap the TestMain of
// a package whose tests spawn a login shell — `sh -lc` (dispatcher hooks,
// schedule guards), `$SHELL -l` (run shells) — which, as sh or bash, reads its
// profile from $HOME: an operator's profile runs pyenv init, direnv hooks and
// the like, it writes into the operator's home, and a spawn killed mid-profile
// leaves a host lock held — pyenv's rehash lock then stalls the login shells
// started in the next two minutes, each for up to 60s (#2231). Compose it
// with Isolate:
//
//	os.Exit(hometest.IsolateUserHome(func() int { return hometest.Isolate(m.Run) }))
//
// A test that needs a home of its own still t.Setenv's one over this. On
// Windows os.UserHomeDir reads USERPROFILE, which this leaves alone.
// RequireNoOperatorProfile is the check a package pins it with.
func IsolateUserHome(run func() int) int {
	return isolateHome("HOME", userHomePrefix, "test user home", run)
}

// inheritedUserHome is HOME as the test binary inherited it — the operator's —
// read when this package initialises, before any TestMain can replace it.
var inheritedUserHome = os.Getenv("HOME")

// RequireNoOperatorProfile fails t unless home — the HOME a login shell spawned
// by the test reported — is not the one the test binary inherited and holds no
// login profile for the shell to source. A home that is not absolute fails
// too: a shell whose environment lacks HOME reports it empty, and bash then
// reads the profile of the account's passwd home.
func RequireNoOperatorProfile(t testing.TB, home string) {
	t.Helper()
	if !filepath.IsAbs(home) {
		t.Fatalf("the login shell ran under HOME=%q, want the absolute directory IsolateUserHome made", home)
	}
	if inheritedUserHome != "" && filepath.Clean(home) == filepath.Clean(inheritedUserHome) {
		t.Fatalf("the login shell ran under the inherited HOME %s, and sources the profile there", home)
	}
	for _, rc := range []string{".profile", ".bash_profile", ".bash_login"} {
		_, err := os.Stat(filepath.Join(home, rc))
		if err == nil {
			t.Fatalf("the login shell's HOME %s holds a %s it sources", home, rc)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat %s in the login shell's HOME %s: %v", rc, home, err)
		}
	}
}

// isolateHome points the environment variable name at a directory it creates
// under the temp dir, runs run, then removes that directory — only that one.
// what names the directory in its errors.
func isolateHome(name, prefix, what string, run func() int) int {
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		fmt.Fprintf(os.Stderr, "hometest: resolve the temp dir: %v\n", err)
		return 1
	}
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hometest: create the %s: %v\n", what, err)
		return 1
	}
	code := 1
	if err := os.Setenv(name, dir); err != nil {
		fmt.Fprintf(os.Stderr, "hometest: point %s at %s: %v\n", name, dir, err)
	} else {
		code = run()
	}
	if err := removeHome(parent, dir, prefix, what); err != nil {
		fmt.Fprintf(os.Stderr, "hometest: %v\n", err)
		code = failed(code)
	}
	return code
}

// isTestHome reports whether dir is one isolateHome creates for prefix: a
// direct child of parent carrying that prefix.
func isTestHome(parent, dir, prefix string) bool {
	return filepath.Dir(dir) == filepath.Clean(parent) && strings.HasPrefix(filepath.Base(dir), prefix)
}

// removeHome removes the directory isolateHome created — only that one —
// retrying while a goroutine a test left running may still be writing into it.
func removeHome(parent, dir, prefix, what string) error {
	if !isTestHome(parent, dir, prefix) {
		return fmt.Errorf("refusing to remove %q: not a %s under %s", dir, what, parent)
	}
	var err error
	for attempt := 0; attempt < removeAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(removeBackoff)
		}
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
	}
	return fmt.Errorf("the %s %s is left behind: %w", what, dir, err)
}

func failed(code int) int {
	if code == 0 {
		return 1
	}
	return code
}
