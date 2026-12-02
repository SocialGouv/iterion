package bots

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDepUpdateGuardVerifyPrechecks covers the two verify-script states that
// are AUTHORSHIP defects rather than red builds: no script at all, and a script
// that runs nothing.
//
// The difference matters. A red build is a fact about the bump; a step the
// agent skipped is not, and reported as a red build the two are
// indistinguishable — the operator reads "this bump breaks the repo" about a
// bump that breaks nothing. Reported as a precheck rejection they loop back
// into verify_build with the reason and self-heal, while the commit path stays
// just as closed.
//
// Both conditions are decidable from the file alone, which is why they are the
// only two here. A third check, rejecting a script whose lines are paths rather
// than commands (iterion#398), was written and removed: judging shell text
// statically produced a false positive on every review round — a leading `cd`,
// a here-doc body, a subdirectory helper, a backslash continuation, an artifact
// the script builds first — and a guard that holds a bump which builds inflicts
// exactly the failure it was added to prevent. What remains of it lives in the
// verify-build skill, as the rule that every line must be a command.
func TestDepUpdateGuardVerifyPrechecks(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	command := verifyRunCommand(t, "dep-update-guard/main.bot")

	runWithTimeout := func(t *testing.T, ws, scratch, timeoutS string) dugVerifyResult {
		t.Helper()
		return runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, timeoutS: timeoutS})
	}
	run := func(t *testing.T, ws, scratch string) dugVerifyResult {
		t.Helper()
		return runWithTimeout(t, ws, scratch, "1200")
	}

	// iterion#390: a base-image digest refresh on an unchanged tag. The
	// alignment analysis was right that nothing needed changing — and the run
	// then died because no script was written, with no way back. A bump whose
	// correct alignment is empty could never clear the gate.
	t.Run("no script: rejected for a rewrite, not reported as a red build", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		res := run(t, ws, scratch)
		if res.Passed {
			t.Error("a missing script must not open the commit path")
		}
		if !res.PrecheckRejected {
			t.Error("a missing script is an authorship defect: it must loop back to verify_build, not terminate as a red build")
		}
		if !strings.Contains(res.PrecheckReason, "NO SCRIPT") {
			t.Errorf("the reason must name the defect so the rewrite is targeted, got %q", res.PrecheckReason)
		}
	})

	// Revi's R510ffe: the loop-back added above asks an agent that already
	// skipped authorship to write SOMETHING. A script that runs nothing exits
	// 0, which the gate reads as a verified build — so the cheapest way to
	// satisfy that pressure would be a green commit certifying no verification
	// at all. This is the floor that makes the loop-back safe to offer.
	for _, tc := range []struct {
		name, body string
	}{
		{"empty", ""},
		{"shebang and comments only", "#!/bin/sh\n# nothing to verify for this bump\n"},
		{"no-ops only", "#!/bin/sh\nset -e\ncd /tmp\nexit 0\n"},
		{"a bare true", "#!/bin/sh\ntrue\n"},
	} {
		t.Run("a vacuous script is rejected: "+tc.name, func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(tc.body), 0o755); err != nil {
				t.Fatal(err)
			}
			res := run(t, ws, scratch)
			if res.Passed {
				t.Error("a script that runs nothing must not certify a build — it exits 0 for the same reason a passing one does")
			}
			if !res.PrecheckRejected {
				t.Errorf("it is an authorship defect and must be sent back, got exit %d: %s", res.ExitCode, res.LogTail)
			}
			if !strings.Contains(res.PrecheckReason, "EMPTY SCRIPT") {
				t.Errorf("the reason must name the defect, got %q", res.PrecheckReason)
			}
		})
	}

	// Revi's R78f11d. verify_system step 5 tells the agent, verbatim, that a
	// repo with genuinely no build or test system gets a script echoing that
	// and exiting 0. Counting echo as a no-op rejected the one shape the prompt
	// prescribes — and the rejection then asked for "the repo own build and
	// test commands", advice unfollowable for a repo that has none, so the loop
	// exhausted and held a bump that broke nothing.
	t.Run("the shape verify_system prescribes for a repo with no build system", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		body := "#!/bin/sh\necho 'this repo has no build or test system'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		res := run(t, ws, scratch)
		if res.PrecheckRejected {
			t.Errorf("the guard rejects the script its own prompt asks for: %q", res.PrecheckReason)
		}
		if !res.Passed {
			t.Errorf("it exits 0 and must pass, got exit %d: %s", res.ExitCode, res.LogTail)
		}
	})

	// Revi's R12dc35. The floor above judged a line by its first word, so the
	// most ordinary script shape there is — a no-op leading a chain — counted
	// as running nothing and was sent back twice, then held. That is the exact
	// failure this PR exists to remove, reintroduced by its own guard.
	t.Run("a no-op leading a chained command still counts as running", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "run-tests.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// The shape Revi named: a no-op leads, the build follows.
		script := "#!/bin/sh\nset -e\ncd " + ws + " && ./run-tests.sh\n"
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		res := run(t, ws, scratch)
		if res.PrecheckRejected {
			t.Errorf("a chained command is not a vacuous script: %q", res.PrecheckReason)
		}
		if !res.Passed {
			t.Errorf("a green script must pass, got exit %d: %s", res.ExitCode, res.LogTail)
		}
	})

	// Revi's Reb56bb. The here-doc scan looks for << anywhere on a line, so a
	// quoted value or an end-of-line comment containing it would open a body
	// that never closes — swallowing the rest of the script, which then reads
	// as running nothing and is held as EMPTY SCRIPT.
	t.Run("a phantom here-doc must not swallow the script", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "run.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// The << never has a matching terminator line: it sits in a quoted
		// value, not a here-doc. It is carried by a no-op so that the only
		// line which counts as running is the one it would swallow.
		script := "#!/bin/sh\ncd " + ws + "\nexport MSG='a << b'\n./run.sh\n"
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		res := run(t, ws, scratch)
		if res.PrecheckRejected {
			t.Errorf("the commands after it are still commands: %q", res.PrecheckReason)
		}
		if !res.Passed {
			t.Errorf("a green script must pass, got exit %d: %s", res.ExitCode, res.LogTail)
		}
	})

	// The false positive that would matter: a script legitimately delegating to
	// the repo's own executable helpers. Rejecting those would break every repo
	// that wraps its build in a script.
	t.Run("a script calling executable helpers is not rejected", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"build.sh", "test.sh", "lint.sh", "vet.sh"} {
			p := filepath.Join(ws, "scripts", name)
			if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		script := "#!/bin/sh\nset -e\ncd " + ws + "\n./scripts/build.sh\n./scripts/test.sh\n./scripts/lint.sh\n./scripts/vet.sh\n"
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if res.PrecheckRejected {
			t.Errorf("executable helpers are how a repo legitimately wraps its build: %q", res.PrecheckReason)
		}
		if !res.Passed {
			t.Errorf("a green script must pass, got exit %d: %s", res.ExitCode, res.LogTail)
		}
	})

	// Observed live on iterion#394/#395/#411 (2026-08-12): three holds reported
	// "build/tests not green" over an excerpt containing nothing but a list of
	// `ok` lines and a bare `FAIL`. A test runner prints its per-package
	// successes AFTER the package that failed, so a blind tail of the output is
	// systematically the wrong excerpt — it keeps the successes and drops the
	// one line naming what broke. The operator then cannot tell a real
	// regression from an environment failure without a run log nobody kept.
	t.Run("the excerpt keeps the failing line, not just the trailing successes", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		// The shape `go test ./...` produces: the failure first, then far more
		// than the excerpt budget of passing packages after it.
		var b strings.Builder
		b.WriteString("#!/bin/sh\n")
		b.WriteString("echo '--- FAIL: TestAwaitTerminal_LoadRunMissTransient (0.42s)'\n")
		b.WriteString("echo 'FAIL\tgithub.com/SocialGouv/iterion/cmd/iterion\t0.51s'\n")
		for i := 0; i < 400; i++ {
			b.WriteString("echo 'ok  \tgithub.com/SocialGouv/iterion/pkg/filler" +
				strings.Repeat("x", 20) + "\t(cached)'\n")
		}
		b.WriteString("echo FAIL\n")
		b.WriteString("exit 1\n")
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(b.String()), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if res.Passed {
			t.Fatal("a script exiting 1 must not pass")
		}
		if !strings.Contains(res.LogTail, "TestAwaitTerminal_LoadRunMissTransient") {
			t.Errorf("the excerpt drops the name of what failed, so the hold cannot be diagnosed from the report; got:\n%s", res.LogTail)
		}
		if !strings.Contains(res.LogTail, "cmd/iterion") {
			t.Errorf("the excerpt drops the failing package; got:\n%s", res.LogTail)
		}
	})

	// Revi's R009763 on the fix above: keeping the LAST matches is the same
	// mistake as keeping the last lines. A cascade — a suite where one broken
	// package fails many subtests — pushes the first failure, the one that
	// usually explains the rest, out of any tail-shaped budget.
	t.Run("under a cascade the excerpt keeps the FIRST failures", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		var b strings.Builder
		b.WriteString("#!/bin/sh\n")
		for i := 0; i < 120; i++ {
			b.WriteString("echo '--- FAIL: TestCascade" + strings.Repeat("0", 3-len(itoa(i))) + itoa(i) + " (0.01s)'\n")
			b.WriteString("echo '    x_test.go:1: boom'\n")
		}
		b.WriteString("exit 1\n")
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(b.String()), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if !strings.Contains(res.LogTail, "TestCascade000") {
			t.Errorf("the first failure is the one that explains the cascade, and it was dropped; got:\n%s", res.LogTail)
		}
	})

	// Revi's second question on the same fix. A Go compile failure prints
	// `file.go:12:5: undefined: Baz` — matching no failure keyword — and only
	// then `FAIL pkg [build failed]`. Naming the package without the
	// diagnostic does not tell an operator what broke, which is the whole
	// point of the excerpt. Likewise `--- FAIL: TestX` without the assertion
	// that follows it.
	t.Run("the excerpt carries the diagnostic, not only the verdict line", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		var b strings.Builder
		b.WriteString("#!/bin/sh\n")
		b.WriteString("echo 'pkg/foo/bar.go:12:5: undefined: Baz'\n")
		b.WriteString("echo 'FAIL\tgithub.com/SocialGouv/iterion/pkg/foo [build failed]'\n")
		b.WriteString("echo '--- FAIL: TestThing (0.02s)'\n")
		b.WriteString("echo '    thing_test.go:41: got 3, want 4'\n")
		for i := 0; i < 300; i++ {
			b.WriteString("echo 'ok  \tgithub.com/SocialGouv/iterion/pkg/other\t(cached)'\n")
		}
		b.WriteString("exit 1\n")
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(b.String()), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if !strings.Contains(res.LogTail, "undefined: Baz") {
			t.Errorf("a compile diagnostic matches no failure keyword and must still survive; got:\n%s", res.LogTail)
		}
		if !strings.Contains(res.LogTail, "got 3, want 4") {
			t.Errorf("the assertion says WHY the test failed and is never on the --- FAIL line; got:\n%s", res.LogTail)
		}
	})

	// Revi's R253811, the counter-case to the head bias: a script chaining
	// install -> lint -> build -> test can match noisily in an early step that
	// does not fail the run (a resolver complaint, a deprecation banner), and
	// spending the whole budget there buries the step that actually failed.
	// Head-biased must not mean head-only.
	t.Run("a noisy early step does not bury the failure that ended the run", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		var b strings.Builder
		b.WriteString("#!/bin/sh\n")
		for i := 0; i < 200; i++ {
			b.WriteString("echo 'ERROR: pip dependency resolver complaint " + itoa(i) + "'\n")
		}
		b.WriteString("echo '--- FAIL: TestTheRealOne (0.03s)'\n")
		b.WriteString("echo '    real_test.go:9: the assertion that matters'\n")
		b.WriteString("exit 1\n")
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(b.String()), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if !strings.Contains(res.LogTail, "TestTheRealOne") {
			t.Errorf("200 non-fatal early matches crowded out the failing step; got:\n%s", res.LogTail)
		}
	})

	// Revi's R20320f, and the sharpest of the round: splitting the budget
	// between a digest and the tail makes the excerpt STRICTLY WORSE than the
	// blind tail it replaced whenever nothing matches — and the keyword list
	// is not exhaustive and never will be. A make/gradle/cmake failure reads
	// "Error 2", which matches nothing here, so the whole ceiling has to fall
	// back to the tail rather than being half-spent on an empty digest.
	t.Run("a failure matching no keyword is not worse off than before", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		var b strings.Builder
		b.WriteString("#!/bin/sh\n")
		for i := 0; i < 200; i++ {
			b.WriteString("echo 'make[1]: Leaving directory /src/sub" + itoa(i) + "'\n")
		}
		b.WriteString("echo 'the real one: recipe for target build failed at line 5'\n")
		// ~2900 chars of trailing noise: inside a 4000 budget, outside a 2000 one.
		for i := 0; i < 60; i++ {
			b.WriteString("echo 'make[1]: Leaving directory /src/after" + itoa(i) + "'\n")
		}
		b.WriteString("exit 2\n")
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(b.String()), 0o755); err != nil {
			t.Fatal(err)
		}

		res := run(t, ws, scratch)
		if !strings.Contains(res.LogTail, "recipe for target build failed") {
			t.Errorf("splitting the budget for a digest that does not exist lost the failure the old blind tail kept; got %d chars:\n%s", len(res.LogTail), res.LogTail)
		}
	})

	// Observed live on iterion#386 (2026-08-13): a verify that ran past the
	// limit ended the RUN, not the build. TimeoutExpired was caught, and then
	// the handler itself raised — e.output is bytes on the timeout path even
	// though text=True was passed, because the decode happens after
	// communicate() returns normally and a timeout attaches the raw buffer.
	// bytes + str is a TypeError, so a red build became a crashed node and a
	// failed_resumable run with a traceback where the verdict should be.
	t.Run("a verify that overruns is a red build, not a crashed node", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		// Emits output BEFORE hanging, so the partial-output path — the one
		// that raised — is the path under test.
		body := "#!/bin/sh\necho 'building the thing'\nsleep 30\n"
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}

		res := runWithTimeout(t, ws, scratch, "1")
		if res.Passed {
			t.Error("a verify that never finished must not certify a build")
		}
		if res.ExitCode != 124 {
			t.Errorf("a timeout is a red build with exit 124, got %d: %s", res.ExitCode, res.LogTail)
		}
		if !strings.Contains(res.LogTail, "timed out") {
			t.Errorf("the excerpt must say the verify timed out, else the hold is unexplainable; got:\n%s", res.LogTail)
		}
		if !strings.Contains(res.LogTail, "building the thing") {
			t.Errorf("the output produced before the timeout is the only clue to where it hung, and it was dropped; got:\n%s", res.LogTail)
		}
	})
}

type dugVerifyResult struct {
	Passed           bool   `json:"passed"`
	Skipped          bool   `json:"skipped"`
	ExitCode         int    `json:"exit_code"`
	PrecheckRejected bool   `json:"precheck_rejected"`
	PrecheckReason   string `json:"precheck_reason"`
	LogTail          string `json:"log_tail"`
}

// dugVerifyEnv is what the engine substitutes into Vetty's verify_run.
// cgroupRoot defaults to an empty scratch dir, so the CPU budget is nproc
// and no test reads the host's own cgroup tree.
type dugVerifyEnv struct {
	ws, scratch, timeoutS, cpus, cgroupRoot, memPerJobMiB string
	env                                                   []string
}

// runDugVerify executes Vetty's REAL compiled verify_run through `sh -c`,
// the shell the engine's tool nodes use.
func runDugVerify(t *testing.T, command string, e dugVerifyEnv) dugVerifyResult {
	t.Helper()
	if e.timeoutS == "" {
		e.timeoutS = "1200"
	}
	if e.cpus == "" {
		e.cpus = "0"
	}
	if e.cgroupRoot == "" {
		e.cgroupRoot = t.TempDir()
	}
	if e.memPerJobMiB == "" {
		e.memPerJobMiB = "2048"
	}
	cmd := command
	for k, v := range map[string]string{
		"{{vars.workspace_dir}}": e.ws, "{{vars.scratch_dir}}": e.scratch, "{{vars.verify_timeout_s}}": e.timeoutS,
		"{{vars.verify_cpus}}": e.cpus, "{{vars.verify_cgroup_root}}": e.cgroupRoot,
		"{{vars.verify_mem_per_job_mib}}": e.memPerJobMiB,
	} {
		cmd = strings.ReplaceAll(cmd, k, v)
	}
	if i := strings.Index(cmd, "{{vars."); i >= 0 {
		t.Fatalf("a {{vars.…}} placeholder survived substitution near %q", cmd[i:min(i+60, len(cmd))])
	}
	c := exec.Command("sh", "-c", cmd)
	if e.env != nil {
		c.Env = append(os.Environ(), e.env...)
	}
	out, err := c.Output()
	if err != nil {
		t.Fatalf("verify_run failed to execute: %v (out %q)", err, out)
	}
	var res dugVerifyResult
	if uerr := json.Unmarshal(out, &res); uerr != nil {
		t.Fatalf("verify_run output is not verify_result JSON: %v (out %q)", uerr, out)
	}
	return res
}

// itoa avoids pulling strconv in for one call site in a fixture generator.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var d []byte
	for i > 0 {
		d = append([]byte{byte('0' + i%10)}, d...)
		i /= 10
	}
	return string(d)
}

// TestDepUpdateGuardVerifySizing covers the parallelism precheck. Live on
// iterion#3785 (run 01a21d43, Vetty 2.13.1): verify_build mirrored the
// repository's CI gate into a verify.sh pinning GOMAXPROCS=16, verify_run ran
// it in a sandbox pod of 2 CPUs and 8 Gi, the pod was OOM-killed (exit 137),
// and the run ended failed_resumable with no verdict. A script forcing more
// parallelism than the sandbox has CPUs is an authorship defect: it loops back
// to verify_build naming the line and the budget, and is never rewritten.
func TestDepUpdateGuardVerifySizing(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	command := verifyRunCommand(t, "dep-update-guard/main.bot")
	nproc := runtime.NumCPU() // sched_getaffinity on Linux, what verify_run reads
	if nproc < 2 {
		t.Skipf("the fixtures need a 2-CPU budget below nproc, this host has %d", nproc)
	}

	// cgroup lays a fake cgroup tree: files maps a path under the root to
	// its content.
	cgroup := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		for rel, body := range files {
			p := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	twoCPUv2 := map[string]string{"cgroup.controllers": "cpu memory", "cpu.max": "200000 100000"}
	write := func(t *testing.T, scratch, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// fakeGo is an executable named go: a line invoking it is scanned for
	// -p and -parallel, and it exits 0 when the line is allowed to run.
	fakeGo := func(t *testing.T, ws string) string {
		t.Helper()
		p := filepath.Join(ws, "bin", "go")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// The shape run 01a21d43 wrote, in a 2-CPU sandbox.
	t.Run("GOMAXPROCS above the cgroup v2 quota is rejected and loops back", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		root := cgroup(t, twoCPUv2)
		write(t, scratch, "#!/bin/sh\nset -e\nexport GOMAXPROCS=16\necho build\n")
		res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: root})
		if res.Passed {
			t.Error("an oversized script must not run, let alone certify a build")
		}
		if !res.PrecheckRejected {
			t.Fatalf("an oversized script is an authorship defect and must loop back to verify_build, got exit %d: %s", res.ExitCode, res.LogTail)
		}
		for _, want := range []string{"OVERSIZED PARALLELISM", "line 3: export GOMAXPROCS=16", "[GOMAXPROCS 16 > 2]",
			"the budget is 2", filepath.Join(root, "cpu.max") + " = 200000 100000"} {
			if !strings.Contains(res.PrecheckReason, want) {
				t.Errorf("the rejection must name the line and the quota (%q missing), got:\n%s", want, res.PrecheckReason)
			}
		}
		t.Logf("rejection text:\n%s", res.PrecheckReason)
		if _, err := os.Stat(filepath.Join(scratch, "verify.sh")); err != nil {
			t.Errorf("the script is left in place for verify_build to amend: %v", err)
		}
	})

	for _, tc := range []struct{ name, line string }{
		{"at the quota", "export GOMAXPROCS=2"},
		{"below the quota", "GOMAXPROCS=1 sh -c true"},
		{"inherited, not forced", "echo GOMAXPROCS=${GOMAXPROCS:-16}"},
		{"commented out", "# export GOMAXPROCS=16"},
		{"a diagnostic that prints nproc", "echo \"GOMAXPROCS=$GOMAXPROCS nproc=$(nproc)\""},
	} {
		t.Run("not rejected: "+tc.name, func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			write(t, scratch, "#!/bin/sh\nset -e\n"+tc.line+"\necho build\n")
			res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: cgroup(t, twoCPUv2)})
			if res.PrecheckRejected || !res.Passed {
				t.Errorf("%q fits a 2-CPU sandbox and must pass, got exit %d: %s", tc.line, res.ExitCode, res.LogTail)
			}
		})
	}

	// Each form a Go parallelism setting takes, one guard each.
	for _, tc := range []struct{ name, line, mark string }{
		{"go -p N", "{go} test -p 16 ./...", "[-p 16 > 2]"},
		{"go -p=N", "{go} build -p=8 ./...", "[-p 8 > 2]"},
		{"GOFLAGS -p", "export GOFLAGS=\"-mod=vendor -p=16\"", "[-p 16 > 2]"},
		{"test -parallel", "{go} test -parallel 16 ./...", "[-parallel 16 > 2]"},
		{"GOMAXPROCS from nproc", "export GOMAXPROCS=$(nproc)", "[GOMAXPROCS from the host CPU count"},
		{"go -p from getconf", "{go} test -p \"$(getconf _NPROCESSORS_ONLN)\" ./...", "[-p from the host CPU count"},
	} {
		t.Run("rejected: "+tc.name, func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			line := strings.ReplaceAll(tc.line, "{go}", fakeGo(t, ws))
			write(t, scratch, "#!/bin/sh\nset -e\n"+line+"\necho build\n")
			res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: cgroup(t, twoCPUv2)})
			if !res.PrecheckRejected || res.Passed {
				t.Fatalf("%q forces more than 2 CPUs and must be rejected, got exit %d: %s", line, res.ExitCode, res.LogTail)
			}
			if !strings.Contains(res.PrecheckReason, "line 3: ") || !strings.Contains(res.PrecheckReason, tc.mark) {
				t.Errorf("the rejection must name line 3 and %q, got:\n%s", tc.mark, res.PrecheckReason)
			}
		})
	}

	t.Run("go -p within the budget runs", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		write(t, scratch, "#!/bin/sh\nset -e\n"+fakeGo(t, ws)+" test -p 2 -parallel 2 ./...\n")
		res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: cgroup(t, twoCPUv2)})
		if res.PrecheckRejected || !res.Passed {
			t.Errorf("-p 2 -parallel 2 fits a 2-CPU sandbox, got exit %d: %s", res.ExitCode, res.LogTail)
		}
	})

	// The production shape before the sandbox CPU limit: a CPU request, no
	// CPU limit, an 8Gi memory limit. The memory cap is named only when it
	// sits strictly below the CPU budget, which is nproc here: at 4096 MiB
	// per job it holds the budget to 2, below every host this test runs on,
	// a 4-CPU CI runner included (at the 2048 MiB default it would be 4, a
	// tie with such a runner's nproc, and the verdict would name nproc).
	t.Run("GOMAXPROCS=16 with no CPU quota is rejected by the memory cap", func(t *testing.T) {
		if nproc <= 2 {
			t.Skipf("the memory cap of 2 jobs must sit below nproc, this host has %d", nproc)
		}
		ws, scratch := t.TempDir(), t.TempDir()
		write(t, scratch, "#!/bin/sh\nset -e\nexport GOMAXPROCS=16\necho build\n")
		root := cgroup(t, map[string]string{"cgroup.controllers": "cpu memory", "cpu.max": "max 100000", "memory.max": "8589934592"})
		res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: root, memPerJobMiB: "4096"})
		if !res.PrecheckRejected || res.Passed {
			t.Fatalf("GOMAXPROCS=16 in 8Gi must be rejected, got exit %d: %s", res.ExitCode, res.LogTail)
		}
		if !strings.Contains(res.PrecheckReason, "memory: cgroup v2 limit ") || !strings.Contains(res.PrecheckReason, "[GOMAXPROCS 16 > ") {
			t.Errorf("the rejection must name the memory limit and the line, got:\n%s", res.PrecheckReason)
		}
	})

	// The budget's sources in order. Each case reads the budget back from the
	// sizing line every run logs, which also names the source.
	big := itoa(nproc + 7) // a quota above nproc is bounded by nproc
	for _, tc := range []struct {
		name    string
		files   map[string]string
		cpus    string
		want    string
		wantSrc string
	}{
		{"operator override first", twoCPUv2, "3", "3", "verify_cpus=3, the operator override"},
		{"cgroup v2 quota, rounded up", map[string]string{"cgroup.controllers": "cpu", "cpu.max": "150000 100000",
			"cpu/cpu.cfs_quota_us": "400000", "cpu/cpu.cfs_period_us": "100000"}, "0", "2", "cgroup v2 quota "},
		{"cgroup v2 quota bounded by nproc", map[string]string{"cgroup.controllers": "cpu", "cpu.max": big + "00000 100000"},
			"0", itoa(nproc), ", below the cgroup v2 quota "},
		{"cgroup v2 without a quota falls to nproc, not v1", map[string]string{"cgroup.controllers": "cpu", "cpu.max": "max 100000",
			"cpu/cpu.cfs_quota_us": "100000", "cpu/cpu.cfs_period_us": "100000"}, "0", itoa(nproc), "sets no CPU quota (cpu.max is max or absent)"},
		{"cgroup v1 quota", map[string]string{"cpu,cpuacct/cpu.cfs_quota_us": "300000", "cpu,cpuacct/cpu.cfs_period_us": "100000"},
			"0", "3", "cgroup v1 quota "},
		{"cgroup v1 without a quota falls to nproc", map[string]string{"cpu/cpu.cfs_quota_us": "-1", "cpu/cpu.cfs_period_us": "100000"},
			"0", itoa(nproc), "cpu.cfs_quota_us = -1 sets no CPU quota"},
		{"no cgroup at all falls to nproc", map[string]string{}, "0", itoa(nproc), "no cgroup v2 (cgroup.controllers) nor v1 cpu controller"},
		{"cgroup v2 memory limit caps a sandbox with no CPU quota", map[string]string{"cgroup.controllers": "cpu memory",
			"cpu.max": "max 100000", "memory.max": "2147483648"}, "0", "1", "memory: cgroup v2 limit "},
		{"cgroup v2 memory max is no cap", map[string]string{"cgroup.controllers": "cpu memory", "cpu.max": "max 100000",
			"memory.max": "max"}, "0", itoa(nproc), "sets no CPU quota (cpu.max is max or absent)"},
		{"the memory cap only lowers a CPU quota", map[string]string{"cgroup.controllers": "cpu memory", "cpu.max": "200000 100000",
			"memory.max": "8589934592"}, "0", "2", "cgroup v2 quota "},
		{"cgroup v1 memory limit caps", map[string]string{"memory/memory.limit_in_bytes": "2147483648"}, "0", "1", "memory: cgroup v1 limit "},
		{"cgroup v1 unlimited memory is no cap", map[string]string{"memory/memory.limit_in_bytes": "9223372036854771712"},
			"0", itoa(nproc), "no cgroup v2 (cgroup.controllers) nor v1 cpu controller"},
		{"the operator override wins over the memory cap", map[string]string{"cgroup.controllers": "cpu memory",
			"cpu.max": "max 100000", "memory.max": "2147483648"}, "3", "3", "verify_cpus=3, the operator override"},
	} {
		t.Run("budget source: "+tc.name, func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			write(t, scratch, "#!/bin/sh\nset -e\necho build\n")
			res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: cgroup(t, tc.files), cpus: tc.cpus})
			if !res.Passed {
				t.Fatalf("a green script must pass, got exit %d: %s", res.ExitCode, res.LogTail)
			}
			head := "VERIFY SIZING: GOMAXPROCS=" + tc.want + " exported to verify.sh as its default, from "
			i := strings.Index(res.LogTail, head)
			if i < 0 {
				t.Fatalf("want the budget %s logged (%q), got:\n%s", tc.want, head, res.LogTail)
			}
			if src := res.LogTail[i+len(head):]; !strings.Contains(src, tc.wantSrc) {
				t.Errorf("the budget must name its source %q, got %q", tc.wantSrc, src)
			}
		})
	}

	// The budget is the script's default: a script that sets nothing inherits
	// it, whatever GOMAXPROCS the runner process itself carries.
	t.Run("the default GOMAXPROCS reaches the script and replaces the inherited one", func(t *testing.T) {
		ws, scratch := t.TempDir(), t.TempDir()
		write(t, scratch, "#!/bin/sh\nset -e\necho \"seen GOMAXPROCS=$GOMAXPROCS\"\ntest \"$GOMAXPROCS\" = 2\n")
		res := runDugVerify(t, command, dugVerifyEnv{ws: ws, scratch: scratch, cgroupRoot: cgroup(t, twoCPUv2),
			env: []string{"GOMAXPROCS=" + big}})
		if !res.Passed {
			t.Fatalf("the script must see GOMAXPROCS=2, got exit %d: %s", res.ExitCode, res.LogTail)
		}
		if !strings.Contains(res.LogTail, "seen GOMAXPROCS=2") {
			t.Errorf("the script's own view of GOMAXPROCS is missing, got:\n%s", res.LogTail)
		}
		if !strings.Contains(res.LogTail, "(replacing the inherited GOMAXPROCS="+big+")") {
			t.Errorf("the log must say the inherited value was replaced, got:\n%s", res.LogTail)
		}
	})
}
