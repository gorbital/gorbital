package usecase_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// TestInvitationTokenComparedInConstantTimeSourceCheck is a SOURCE-LEVEL
// check, not a timing test: timing can't be measured reliably in a unit
// test, so it reads this package's code. ADR-0083 Phase 7 claims invitation
// tokens are kept as a SHA-256 hash, looked up by that hash and compared in
// constant time. A switch to bytes.Equal, ==, or a lookup by the plain token
// would leave every behavioural test passing, so this fails instead when:
//   - an invitation's TokenHash is read anywhere except as an argument of
//     subtle.ConstantTimeCompare or hmac.Equal;
//   - no such comparison of TokenHash exists;
//   - SelectInvitationByTokenHash is called with anything but a variable
//     assigned from HashToken in the same function.
//
// If the code is restructured on purpose, rewrite this check to match;
// don't loosen it until it passes.
func TestInvitationTokenComparedInConstantTimeSourceCheck(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no source files found")
	}
	at := func(n ast.Node) token.Position { return fset.Position(n.Pos()) }

	compares, lookups := 0, 0
	for _, f := range files {
		// Where TokenHash may appear: a constant-time comparison's argument,
		// or a value being written (an assignment's left side or a composite
		// literal's key).
		allowed := map[ast.Node]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if isPkgCall(n, "subtle", "ConstantTimeCompare") || isPkgCall(n, "hmac", "Equal") {
					for _, a := range n.Args {
						if isTokenHash(a) {
							allowed[a] = true
							compares++
						}
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if isTokenHash(lhs) {
						allowed[lhs] = true
					}
				}
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok && id.Name == "TokenHash" {
					allowed[n.Key] = true
				}
			}
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "TokenHash" && !allowed[n] {
				t.Errorf("%s: TokenHash is read outside subtle.ConstantTimeCompare or hmac.Equal", at(n))
			}
			return true
		})

		// The store is only asked for the token's hash.
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			hashed := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
					for i, rhs := range a.Rhs {
						if call, ok := rhs.(*ast.CallExpr); ok && funcName(call) == "HashToken" {
							if id, ok := a.Lhs[i].(*ast.Ident); ok {
								hashed[id.Name] = true
							}
						}
					}
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || funcName(call) != "SelectInvitationByTokenHash" {
					return true
				}
				lookups++
				if len(call.Args) < 2 {
					t.Errorf("%s: SelectInvitationByTokenHash called with %d arguments", at(call), len(call.Args))
					return true
				}
				if id, ok := call.Args[1].(*ast.Ident); !ok || !hashed[id.Name] {
					t.Errorf("%s: SelectInvitationByTokenHash must be given the token's HashToken, assigned in %s", at(call.Args[1]), fn.Name.Name)
				}
				return true
			})
		}
	}
	if compares == 0 {
		t.Error("no subtle.ConstantTimeCompare or hmac.Equal compares an invitation's TokenHash")
	}
	if lookups == 0 {
		t.Error("no call to SelectInvitationByTokenHash: update this check to how invitations are found now")
	}
}

// isTokenHash reports whether e is x.TokenHash.
func isTokenHash(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "TokenHash"
}

// isPkgCall reports whether call calls pkg.name.
func isPkgCall(call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

// funcName is the name a call calls: f for f(), x.f() or pkg.f().
func funcName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}
