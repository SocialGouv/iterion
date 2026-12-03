// Package astexpr reads the few go/ast expression shapes the source sweeps
// compare by spelling: the dotted text of a qualified name and the name a
// call resolves to by its syntax.
//
// The sweeps that judge a package from inside it and their twins under
// internal/sweep read the same shapes; they import one reading so that the
// two sides cannot answer differently about one expression. It is a non-test
// package because a _test.go helper cannot be imported across packages, and
// a copy would certify a twin (internal/sweep/sweepguard refuses such twins).
package astexpr

import "go/ast"

// Text renders an identifier, a selector chain or a pointer to either the
// way the source spells it ("auth.MintTeamToken", "*forge.Orchestrator").
// Any other shape renders as "".
func Text(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return Text(v.X) + "." + v.Sel.Name
	case *ast.StarExpr:
		return "*" + Text(v.X)
	}
	return ""
}

// CalleeName is the name a call resolves to by its syntax: the selector of
// a qualified or method call, or the identifier of a plain one. Any other
// callee (a function literal, an index expression) names "".
func CalleeName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel.Name
	case *ast.Ident:
		return fun.Name
	}
	return ""
}
