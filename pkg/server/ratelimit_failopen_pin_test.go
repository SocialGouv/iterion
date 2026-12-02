package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	cloudmetrics "github.com/SocialGouv/iterion/pkg/cloud/metrics"
)

// stringConsts reads this package's string constants whose name starts with
// prefix, by name.
func stringConsts(t *testing.T, files []*ast.File, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if !strings.HasPrefix(n.Name, prefix) || len(n.Name) == len(prefix) || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote %s: %v", n.Name, err)
					}
					out[n.Name] = v
				}
			}
		}
	}
	return out
}

// inspectCalls walks every call in this package's non-test functions,
// handing the enclosing function's name with it.
func inspectCalls(files []*ast.File, visit func(fn string, call *ast.CallExpr, sel *ast.SelectorExpr)) {
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					visit(fd.Name.Name, call, sel)
				}
				return true
			})
		}
	}
}

// Every fail-open arm the gate counts is a gateFailOpen* constant, and a
// fresh registry serves every one of them at 0, and nothing else. Red when an
// arm is added without its child (its first fail-open would be invisible to
// IterionLaunchGateFailingOpen), when the registry keeps an arm the gate no
// longer has, or when a count names something that is not a gateFailOpen*
// constant.
func TestGateFailOpenArms_AreServedAtZeroByAFreshRegistry(t *testing.T) {
	files := parsedSourceFiles(t)
	arms := stringConsts(t, files, "gateFailOpen")
	if _, ok := arms["gateFailOpenTeamRead"]; !ok {
		t.Fatal("gateFailOpenTeamRead is not read as an arm: the source scan is broken")
	}
	calls := 0
	inspectCalls(files, func(fn string, call *ast.CallExpr, sel *ast.SelectorExpr) {
		if sel.Sel.Name != "countGateFailOpen" {
			return
		}
		calls++
		id, ok := call.Args[0].(*ast.Ident)
		if !ok {
			t.Errorf("%s: countGateFailOpen's arm is not a gateFailOpen* constant", fn)
			return
		}
		if _, known := arms[id.Name]; !known {
			t.Errorf("%s: countGateFailOpen(%s) names no gateFailOpen* constant", fn, id.Name)
		}
	})
	if calls < len(arms) {
		t.Errorf("%d countGateFailOpen calls for %d arms: an arm is never counted", calls, len(arms))
	}
	served := servedChildren(t, cloudmetrics.New().LaunchGateFailOpenTotal, "arm")
	for name, arm := range arms {
		if v, ok := served[arm]; !ok || v != 0 {
			t.Errorf("%s (%q): a fresh registry serves (%v, %v), want 0 — its first fail-open would be invisible to increase()", name, arm, v, ok)
		}
	}
	for arm := range served {
		found := false
		for _, v := range arms {
			found = found || v == arm
		}
		if !found {
			t.Errorf("a fresh registry serves the arm %q, which no gateFailOpen* constant names", arm)
		}
	}
}

// limiterReference reports whether sel reaches the rate limiter: the
// server's rateLimit or limitRoute, or a backend's allow or refund — the
// latter on a receiver that names the limiter (s.authLimiter, a limiter
// local, the admission's rate field), so an unrelated `allow` field or
// method of another type is not mistaken for it. Name-based: a backend
// reached through a local named otherwise escapes it.
func limiterReference(sel *ast.SelectorExpr, text func(ast.Node) string) bool {
	switch sel.Sel.Name {
	case "rateLimit", "limitRoute":
		return true
	case "allow", "refund":
		recv := text(sel.X)
		return strings.Contains(strings.ToLower(recv), "limiter") || strings.HasSuffix(recv, ".rate")
	}
	return false
}

// The limiter is asked through Server.rateLimit only, with a literal bucket
// — limitRoute hands its tier through, and each limitRoute call names a
// literal tier — and a fresh registry serves every such bucket's fail-open
// child at 0, and no other. The key each rateLimit call asks carries its
// bucket's namespace, followed through locals. Red when a site asks the
// limiter directly (its errors would be neither logged nor counted), reaches
// it through a method value, files a key under another bucket, adds a bucket
// without its child, or when the registry keeps a bucket no site asks.
func TestRateLimitBuckets_AreAskedThroughOneHelperAndServedAtZero(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		text := func(n ast.Node) string {
			return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
		}
		// The whole file, package-level function literals included: a
		// `var f = func(...) { s.authLimiter.allow(...) }` is a site too.
		called := map[*ast.SelectorExpr]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					called[sel] = true
				}
			}
			return true
		})
		inRateLimit := func(pos token.Pos) bool {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "rateLimit" && fn.Pos() <= pos && pos < fn.End() {
					return true
				}
			}
			return false
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !limiterReference(sel, text) {
				return true
			}
			if !called[sel] {
				t.Errorf("%s:%d: %s reaches the limiter through a method value: call it in place, so the guards read its arguments",
					name, fset.Position(sel.Pos()).Line, text(sel))
			}
			if sel.Sel.Name == "allow" && !inRateLimit(sel.Pos()) {
				t.Errorf("%s:%d: %s asks the rate limiter directly: go through Server.rateLimit, which logs and counts the limiter's errors",
					name, fset.Position(sel.Pos()).Line, text(sel))
			}
			return true
		})
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "rateLimit" || fn.Name.Name == "limitRoute" || len(call.Args) < 2 {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true // reported below
				}
				if !flowsFrom(fn, text, strings.TrimSuffix(lit.Value, `"`)+`:`)(call.Args[1]) {
					t.Errorf("%s:%d: rateLimit(%s, %s, …) asks a key that does not carry its bucket's namespace",
						name, fset.Position(call.Pos()).Line, lit.Value, text(call.Args[1]))
				}
				return true
			})
		}
	}

	files := parsedSourceFiles(t)
	buckets := map[string]bool{}
	inspectCalls(files, func(fn string, call *ast.CallExpr, sel *ast.SelectorExpr) {
		switch sel.Sel.Name {
		case "rateLimit", "limitRoute":
			if len(call.Args) < 2 {
				return
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				if fn == "limitRoute" && sel.Sel.Name == "rateLimit" {
					return // the tier its own callers name
				}
				t.Errorf("%s: %s's bucket is not a string literal", fn, sel.Sel.Name)
				return
			}
			bucket, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("unquote %s: %v", lit.Value, err)
			}
			buckets[bucket] = true
		}
	})
	for _, want := range []string{"login", "orglaunch", "wh"} {
		if !buckets[want] {
			t.Fatalf("the bucket %q is not read from the source: the scan is broken", want)
		}
	}
	served := servedChildren(t, cloudmetrics.New().RateLimitFailOpenTotal, "bucket")
	for bucket := range buckets {
		if v, ok := served[bucket]; !ok || v != 0 {
			t.Errorf("bucket %q: a fresh registry serves (%v, %v), want 0 — its first fail-open would be invisible to increase()", bucket, v, ok)
		}
	}
	for bucket := range served {
		if !buckets[bucket] {
			t.Errorf("a fresh registry serves the bucket %q, which no rateLimit or limitRoute call names", bucket)
		}
	}
}
