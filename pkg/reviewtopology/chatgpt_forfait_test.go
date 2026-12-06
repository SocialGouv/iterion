package reviewtopology

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/detect"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// The ChatGPT forfait is read from the credential — the openai row, which
// detect marks available on a ChatGPT login — never from the codex CLI: the
// CLI is a harness. InventoryFromReport does not read which credential the
// openai row carries (its Source): that the login alone makes the row
// available is detect's to prove
// (TestOpenAIRowIsTheCredentialNotTheCodexCLI). The discriminating case here
// is the codex row available with no openai credential; the other cases pin
// the gpt family an available openai row keeps.
func TestChatGPTForfaitIsTheLoginNotTheCodexCLI(t *testing.T) {
	cases := []struct {
		name string
		rep  detect.Report
		want FamilySet
	}{
		{
			name: "an available openai row without the codex CLI backs gpt",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex}},
				Providers: []detect.ProviderStatus{{Name: "openai", Available: true}},
			},
			want: FamilySet{FamilyGPT: true},
		},
		{
			name: "the codex CLI without an openai credential backs nothing",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex, Available: true, BinaryFound: true, Auth: detect.AuthOAuth}},
				Providers: []detect.ProviderStatus{{Name: "openai"}},
			},
			want: FamilySet{},
		},
		{
			name: "the codex CLI beside an openai credential backs gpt",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex, Available: true, BinaryFound: true, Auth: detect.AuthOAuth}},
				Providers: []detect.ProviderStatus{{Name: "openai", Available: true}},
			},
			want: FamilySet{FamilyGPT: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertFamilies(t, InventoryFromReport(tc.rep).Families(), tc.want)
		})
	}
}

// The cloud inventory reads the bundle's OAuth kinds as secrets.OAuthKind:
// each kind backs its vendor's family.
func TestCloudInventoryReadsTheOAuthKinds(t *testing.T) {
	cases := []struct {
		kind secrets.OAuthKind
		want FamilySet
	}{
		{secrets.OAuthKindCodex, FamilySet{FamilyGPT: true}},
		{secrets.OAuthKindClaudeCode, FamilySet{FamilyClaude: true}},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			assertFamilies(t, InventoryFromCredentialNames(nil, []string{string(tc.kind)}).Families(), tc.want)
		})
	}
}

// The OAuth kinds and the backend names happen to share their spelling today
// ("codex", "claude_code"); the cloud inventory must match the kinds by the
// secrets.OAuthKind constants so that a backend rename or the codex backend's
// removal cannot silently drop a sealed forfait from the family set. Neither
// a string literal nor a detect backend name may stand in for a kind.
func TestCloudInventoryMatchesTheOAuthKindConstants(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "routes.go", nil, 0)
	if err != nil {
		t.Fatalf("parse routes.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == "InventoryFromCredentialNames" {
			fn = d
		}
	}
	if fn == nil {
		t.Fatal("InventoryFromCredentialNames not found in routes.go")
	}
	kinds := map[string]bool{}
	for _, k := range []secrets.OAuthKind{secrets.OAuthKindCodex, secrets.OAuthKindClaudeCode} {
		kinds[string(k)] = true
	}
	named := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BasicLit:
			if v, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && kinds[v] {
				t.Errorf("%s: OAuth kind matched by the literal %s, want the secrets.OAuthKind constant", fset.Position(n.Pos()), n.Value)
			}
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok {
				named[x.Name+"."+n.Sel.Name] = true
				if x.Name == "detect" {
					t.Errorf("%s: the cloud inventory reads detect.%s — a harness name, not a credential kind", fset.Position(n.Pos()), n.Sel.Name)
				}
			}
		}
		return true
	})
	for _, want := range []string{"secrets.OAuthKindCodex", "secrets.OAuthKindClaudeCode"} {
		if !named[want] {
			t.Errorf("InventoryFromCredentialNames does not match on %s", want)
		}
	}
}

func assertFamilies(t *testing.T, got, want FamilySet) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("families = %v, want %v", got, want)
	}
	for f := range want {
		if !got[f] {
			t.Fatalf("families = %v, want %v", got, want)
		}
	}
}
