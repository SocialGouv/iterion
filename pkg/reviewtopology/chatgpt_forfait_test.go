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

// The ChatGPT forfait is read from the credential — the openai row's ChatGPT
// login — never from the codex CLI: the CLI is a harness, the subscription is
// what claw's chatgpt_forfait path spends.
func TestChatGPTForfaitIsTheLoginNotTheCodexCLI(t *testing.T) {
	cases := []struct {
		name        string
		rep         detect.Report
		wantForfait bool
		want        FamilySet
	}{
		{
			name: "a ChatGPT login without the codex CLI backs gpt",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex}},
				Providers: []detect.ProviderStatus{{Name: "openai", Available: true, ChatGPTOAuth: true}},
			},
			wantForfait: true,
			want:        FamilySet{FamilyGPT: true},
		},
		{
			name: "the codex CLI without a ChatGPT login backs nothing",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex, Available: true, BinaryFound: true, Auth: detect.AuthOAuth}},
				Providers: []detect.ProviderStatus{{Name: "openai"}},
			},
			want: FamilySet{},
		},
		{
			name: "the codex CLI beside an OPENAI_API_KEY is a key, not the forfait",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex, Available: true, BinaryFound: true, Auth: detect.AuthOAuth}},
				Providers: []detect.ProviderStatus{{Name: "openai", Available: true}},
			},
			want: FamilySet{FamilyGPT: true},
		},
		{
			name: "the codex CLI and a ChatGPT login keep the forfait",
			rep: detect.Report{
				Backends:  []detect.BackendStatus{{Name: detect.BackendCodex, Available: true, BinaryFound: true, Auth: detect.AuthOAuth}},
				Providers: []detect.ProviderStatus{{Name: "openai", Available: true, ChatGPTOAuth: true}},
			},
			wantForfait: true,
			want:        FamilySet{FamilyGPT: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := InventoryFromReport(tc.rep)
			if inv.facts.chatGPTForfait != tc.wantForfait {
				t.Errorf("chatGPTForfait = %v, want %v", inv.facts.chatGPTForfait, tc.wantForfait)
			}
			assertFamilies(t, inv.Families(), tc.want)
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
			inv := InventoryFromCredentialNames(nil, []string{string(tc.kind)})
			if got := inv.facts.chatGPTForfait; got != (tc.kind == secrets.OAuthKindCodex) {
				t.Errorf("chatGPTForfait = %v for kind %q", got, tc.kind)
			}
			assertFamilies(t, inv.Families(), tc.want)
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
