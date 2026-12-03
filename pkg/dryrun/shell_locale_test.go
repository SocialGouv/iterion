package dryrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The checker runs its interpreter under the C locale, whatever the
// operator's: a fake bash on the PATH answers with the locale it was given.
// This holds on every host, including those with only English installed.
func TestTheShellCheckerRunsUnderTheCLocale(t *testing.T) {
	bin := t.TempDir()
	fake := "#!/bin/sh\necho \"locale LC_ALL=$LC_ALL\" >&2\nexit 2\n"
	if err := os.WriteFile(filepath.Join(bin, "bash"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	err := (Bash{}).Check("bash", "echo")
	if err == nil || !strings.Contains(err.Error(), "locale LC_ALL=C") {
		t.Fatalf("the checker's interpreter ran under %v, want LC_ALL=C", err)
	}
}

// Under a French locale the real bash still answers in English, so a dry
// run's finding reads the same on every host. Skipped where no French
// locale is installed: there bash answers in English anyway.
func TestABrokenTextIsRefusedInEnglishUnderAFrenchLocale(t *testing.T) {
	probe := exec.Command("bash", "-n")
	probe.Stdin = strings.NewReader("if [ -f x ]; then echo")
	probe.Env = append(os.Environ(), "LC_ALL=fr_FR.UTF-8")
	out, _ := probe.CombinedOutput()
	if strings.Contains(string(out), "syntax error") {
		t.Skip("bash answers in English under fr_FR.UTF-8 here: no French locale to resist")
	}
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	t.Setenv("LANG", "fr_FR.UTF-8")
	err := (Bash{}).Check("bash", "if [ -f x ]; then echo")
	if err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("under a French locale the refusal reads %v, want bash's English message", err)
	}
}
