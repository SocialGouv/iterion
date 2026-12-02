package migrate

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/internal/dsltest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
)

// profile1Corpus holds headerless fixtures frozen in profile 1, byte for
// byte as the repository shipped them before it moved to profile 2: the
// input the migrator exists for. The shipped corpus is written in profile 2,
// so it only proves the migration leaves a profile-2 file alone; this one
// proves it rewrites a profile-1 file. It goes with profile 1 (L4-02).
const profile1Corpus = "testdata/profile1"

// checkCorpusMigration migrates one corpus file and holds what every corpus
// file owes: no refusal, a profile-2 file back byte-identical, a profile-1
// file changed, the rewrite limited to the header and the literals that hold
// a backslash, and a result that reads as profile 2 without a parse error.
// It returns the result, nil when the migration refused the file.
func checkCorpusMigration(t *testing.T, path string, src []byte) *Result {
	t.Helper()
	res, err := Bytes(path, src, Options{})
	if err != nil {
		t.Errorf("%s: %v", path, err)
		return nil
	}
	before := parsertest.Parse(path, string(src))
	if before.File.EffectiveProfile() == 2 {
		if res.Changed || !bytes.Equal(src, res.Migrated) || len(res.Changes) != 0 || len(res.Prompts) != 0 {
			t.Errorf("%s: migrating an already-profile-2 file must be byte-idempotent", path)
		}
	} else if !res.Changed {
		t.Errorf("%s: a profile-1 file that did not change", path)
		return res
	}
	for _, c := range res.Changes {
		switch c.Kind {
		case "header":
		case "literal":
			// The re-spelling itself is witnessed by the unit tests on a
			// fixture; the corpus only says which literals it touches.
			if !strings.Contains(c.From, `\`) {
				t.Errorf("%s:%d: a literal without a backslash was rewritten: %s", path, c.Line, c.From)
			}
		default:
			t.Errorf("%s:%d: unexpected change %s (the corpus has no directive)", path, c.Line, c.Kind)
		}
	}
	after := parsertest.Parse(path, string(res.Migrated))
	if after.File.EffectiveProfile() != 2 || len(parseErrors(after.Diagnostics)) > 0 {
		t.Errorf("%s: migrated text reads as profile %d with %v", path, after.File.EffectiveProfile(), after.Diagnostics)
	}
	return res
}

// Every shipped bot, example and fixture migrates without a refusal: the
// corpus is the proof the migrator is safe to run on the catalogue. A file
// already on profile 2 must come back byte-identical.
func TestMigrateDryRunOverTheCorpus(t *testing.T) {
	for _, path := range dsltest.CorpusFiles(t, "../../..") {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		checkCorpusMigration(t, path, src)
	}
}

// compileAsProfileOne compiles a parse, its named prompts first brought back
// to the profile-1 reading (the paragraph breaks profile 2 keeps are the one
// reading the migration is allowed to change, and Bytes reports them).
func compileAsProfileOne(pr *parser.ParseResult) *ir.CompileResult {
	f := *pr.File
	f.Prompts = make([]*ast.PromptDecl, len(pr.File.Prompts))
	for i, p := range pr.File.Prompts {
		q := *p
		if !q.Inline {
			q.Body = parser.CanonicalPromptBody(q.Body)
		}
		f.Prompts[i] = &q
	}
	return ir.Compile(&f)
}

// Every file of the frozen profile-1 corpus is read as profile 1, migrates
// to profile 2 with exactly the literal re-spellings and the prompt
// paragraph breaks it holds, compiles to the program its profile-1 text
// compiles to, and migrates a second time byte-identical. The compiler
// comparison is the corpus's own witness of the literal re-spellings, apart
// from the document oracle Bytes runs. It compares workflows only for the
// files the table says compile one alone: a library file, or a unit's main
// compiled outside its unit, stops at a diagnostic on both sides, so the
// table pins which files compile and a file that stops compiling turns the
// test red instead of leaving the comparison with no workflow to read.
func TestMigrateTheFrozenProfile1Corpus(t *testing.T) {
	want := map[string]struct {
		literals, prompts int
		compiles          bool
	}{
		"async_await_mini.bot":        {0, 0, true},
		"ci_fix_until_green.bot":      {0, 4, true},
		"claw_reasoning_effort.bot":   {0, 1, true},
		"copilot/main.bot":            {0, 0, true},
		"exhaustive_dsl_coverage.bot": {0, 6, true},
		"feat_sandbox_image_env.bot":  {1, 0, true},
		"feat_sched.bot":              {0, 0, true},
		"feat_verified_action.bot":    {1, 0, true},
		"feat_worktree.bot":           {1, 0, true},
		"multi-bot/lib/schemas.bot":   {0, 0, false},
		"pr_review.bot":               {1, 5, true},
		"pr_review_fix.bot":           {1, 10, true},
		"unit/lib/nodes.bot":          {0, 0, false},
		"unit/main.bot":               {0, 0, false},
	}
	seen := map[string]bool{}
	err := filepath.WalkDir(profile1Corpus, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".bot") {
			return nil
		}
		rel, err := filepath.Rel(profile1Corpus, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		seen[rel] = true
		w, ok := want[rel]
		if !ok {
			t.Errorf("%s: a corpus file this test names no expected changes for", rel)
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if p := parsertest.Parse(path, string(src)).File.EffectiveProfile(); p != 1 {
			t.Errorf("%s reads as profile %d: the frozen corpus holds profile-1 files only", rel, p)
			return nil
		}
		res := checkCorpusMigration(t, path, src)
		if res == nil || !res.Changed {
			return nil
		}
		headers, literals := 0, 0
		for _, c := range res.Changes {
			switch c.Kind {
			case "header":
				headers++
			case "literal":
				literals++
			}
		}
		if headers != 1 || literals != w.literals || len(res.Prompts) != w.prompts {
			t.Errorf("%s: %d header, %d literal and %d prompt changes, want 1, %d and %d", rel, headers, literals, len(res.Prompts), w.literals, w.prompts)
		}
		direct := ir.Compile(parsertest.Parse(path, string(src)).File)
		if (direct.Workflow != nil) != w.compiles {
			t.Errorf("%s: its profile-1 text compiles a workflow = %v, want %v (%v)", rel, direct.Workflow != nil, w.compiles, direct.Diagnostics)
		}
		dsltest.AssertSameProgram(t, rel, direct, compileAsProfileOne(parsertest.Parse(path, string(res.Migrated))))
		again, err := Bytes(path, res.Migrated, Options{})
		if err != nil {
			t.Errorf("%s: the migrated text is refused: %v", rel, err)
			return nil
		}
		if again.Changed || len(again.Changes) != 0 {
			t.Errorf("%s: a second migration changed the text again: %v", rel, again.Changes)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", profile1Corpus, err)
	}
	for rel := range want {
		if !seen[rel] {
			t.Errorf("%s: named by this test, missing from %s", rel, profile1Corpus)
		}
	}
}
