package usecase_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestInvitationTokenComparedInConstantTimeSourceCheck is a SOURCE-LEVEL
// check of this package's code, not a timing test and not a proof: it
// guards against accidental regressions of one shape, and deliberate
// evasion will get past it. ADR-0083 Phase 7 says an invitation token is
// kept only as its SHA-256 hash, looked up by that hash, and compared in
// constant time. Every behavioural test still passes if a later edit swaps
// the comparison for bytes.Equal or ==, compares the hash with itself,
// ignores the comparison's result or looks the invitation up by the plain
// token, so this fails instead when, in a non-test file of this package:
//   - an invitation's TokenHash is read anywhere but as an argument of
//     crypto/subtle.ConstantTimeCompare or crypto/hmac.Equal (writes, and
//     len, are allowed);
//   - such a comparison's other argument isn't the token's hash: HashToken
//     (of gorbital.dev/modules/auth) called inline, or a variable assigned
//     from it and never assigned again;
//   - the comparison isn't a refusal: ConstantTimeCompare(...) != 1 (or
//     == 0), or !hmac.Equal(...), as the whole condition of an if or as one
//     of the conditions it joins with ||, where the if returns an error;
//   - no such comparison exists;
//   - SelectInvitationByTokenHash is given anything but the token's hash,
//     in the same sense.
//
// Import aliases are resolved by import path. If the code is restructured
// on purpose, rewrite this check to match; don't loosen it until it passes.
func TestInvitationTokenComparedInConstantTimeSourceCheck(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	at := func(n ast.Node) token.Position { return fset.Position(n.Pos()) }
	compares, lookups := 0, 0
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		c := tokenCheck{t: t, at: at, imports: importNames(f)}
		c.file(f)
		compares += c.compares
		lookups += c.lookups
	}
	if compares == 0 {
		t.Error("no constant-time comparison refuses an invitation whose TokenHash differs from the token's hash")
	}
	if lookups == 0 {
		t.Error("no call to SelectInvitationByTokenHash: update this check to how invitations are found now")
	}
}

type tokenCheck struct {
	t                 *testing.T
	at                func(ast.Node) token.Position
	imports           map[string]string // local name → import path
	compares, lookups int
}

// isPkgFunc reports whether e is the function name of the package imported
// from path, under whatever name the file imports it.
func (c *tokenCheck) isPkgFunc(e ast.Expr, path, name string) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && c.imports[id.Name] == path
}

func (c *tokenCheck) isHashTokenCall(e ast.Expr) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	return ok && c.isPkgFunc(call.Fun, "gorbital.dev/modules/auth", "HashToken")
}

// ctCompare returns the arguments of a constant-time comparison call, and
// whether a match is 1 (ConstantTimeCompare) rather than true (hmac.Equal).
func (c *tokenCheck) ctCompare(e ast.Expr) (args []ast.Expr, returnsInt, ok bool) {
	call, isCall := ast.Unparen(e).(*ast.CallExpr)
	switch {
	case !isCall || len(call.Args) != 2:
		return nil, false, false
	case c.isPkgFunc(call.Fun, "crypto/subtle", "ConstantTimeCompare"):
		return call.Args, true, true
	case c.isPkgFunc(call.Fun, "crypto/hmac", "Equal"):
		return call.Args, false, true
	}
	return nil, false, false
}

func (c *tokenCheck) file(f *ast.File) {
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
			c.function(fn)
		}
	}
}

func (c *tokenCheck) function(fn *ast.FuncDecl) {
	t := c.t
	// Variables holding the token's hash: assigned once, from HashToken.
	hashed := map[string]bool{}
	assigned := map[string]int{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				assigned[id.Name]++
				if len(n.Lhs) == len(n.Rhs) && c.isHashTokenCall(n.Rhs[i]) {
					hashed[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				assigned[id.Name]++
				if i < len(n.Values) && len(n.Names) == len(n.Values) && c.isHashTokenCall(n.Values[i]) {
					hashed[id.Name] = true
				}
			}
		case *ast.IncDecStmt:
			if id, ok := n.X.(*ast.Ident); ok {
				assigned[id.Name]++
			}
		case *ast.UnaryExpr:
			if id, ok := n.X.(*ast.Ident); ok && n.Op == token.AND {
				assigned[id.Name]++ // its address can be written through
			}
		}
		return true
	})
	for name := range hashed {
		if assigned[name] != 1 {
			t.Errorf("%s: %s, the token's hash in %s, is assigned more than once", c.at(fn), name, fn.Name.Name)
			delete(hashed, name)
		}
	}
	isHash := func(e ast.Expr) bool {
		if id, ok := ast.Unparen(e).(*ast.Ident); ok {
			return hashed[id.Name]
		}
		return c.isHashTokenCall(e)
	}

	// The comparisons that count: refusals in an if that returns an error.
	refusal := map[ast.Expr]bool{} // the comparison calls in such ifs
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		s, ok := n.(*ast.IfStmt)
		if !ok || !returnsError(s.Body) {
			return true
		}
		for _, cond := range disjuncts(s.Cond) {
			if call := c.refusalCall(cond); call != nil {
				refusal[call] = true
			}
		}
		return true
	})

	// Every TokenHash read is an argument of a counted comparison with the
	// token's hash.
	allowed := map[ast.Node]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				allowed[lhs] = true
			}
		case *ast.KeyValueExpr:
			allowed[n.Key] = true
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "len" && len(n.Args) == 1 {
				allowed[n.Args[0]] = true // the length says nothing about the hash
				return true
			}
			args, _, ok := c.ctCompare(n)
			if !ok {
				return true
			}
			for i, a := range args {
				if !isTokenHash(a) {
					continue
				}
				other := args[1-i]
				switch {
				case !isHash(other):
					t.Errorf("%s: TokenHash is compared with %s, not with the token's HashToken", c.at(other), exprString(other))
				case !refusal[n]:
					t.Errorf("%s: the comparison of TokenHash isn't a refusal: use it as ConstantTimeCompare(...) != 1 or !hmac.Equal(...) in the condition of an if that returns an error", c.at(n))
				default:
					c.compares++
				}
				allowed[a] = true
			}
		}
		return true
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "TokenHash" && !allowed[n] {
			t.Errorf("%s: TokenHash is read outside crypto/subtle.ConstantTimeCompare or crypto/hmac.Equal", c.at(n))
		}
		return true
	})

	// The store is only asked for the token's hash.
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SelectInvitationByTokenHash" {
			return true
		}
		c.lookups++
		if len(call.Args) < 2 || !isHash(call.Args[1]) {
			t.Errorf("%s: SelectInvitationByTokenHash must be given the token's HashToken", c.at(call))
		}
		return true
	})
}

// refusalCall returns the comparison call when cond is true exactly when the
// comparison fails: ConstantTimeCompare(...) != 1 or == 0, or
// !hmac.Equal(...).
func (c *tokenCheck) refusalCall(cond ast.Expr) ast.Expr {
	switch e := ast.Unparen(cond).(type) {
	case *ast.BinaryExpr:
		lit, ok := ast.Unparen(e.Y).(*ast.BasicLit)
		if !ok || lit.Kind != token.INT {
			return nil
		}
		if refuses := e.Op == token.NEQ && lit.Value == "1" || e.Op == token.EQL && lit.Value == "0"; !refuses {
			return nil
		}
		if _, returnsInt, ok := c.ctCompare(e.X); ok && returnsInt {
			return ast.Unparen(e.X)
		}
	case *ast.UnaryExpr:
		if _, returnsInt, ok := c.ctCompare(e.X); ok && e.Op == token.NOT && !returnsInt {
			return ast.Unparen(e.X)
		}
	}
	return nil
}

// disjuncts splits a || b || c into its operands; anything else is one.
func disjuncts(e ast.Expr) []ast.Expr {
	if b, ok := ast.Unparen(e).(*ast.BinaryExpr); ok && b.Op == token.LOR {
		return append(disjuncts(b.X), disjuncts(b.Y)...)
	}
	return []ast.Expr{e}
}

// returnsError reports whether body returns, as its last result, something
// other than nil.
func returnsError(body *ast.BlockStmt) bool {
	for _, s := range body.List {
		r, ok := s.(*ast.ReturnStmt)
		if !ok || len(r.Results) == 0 {
			continue
		}
		if id, ok := r.Results[len(r.Results)-1].(*ast.Ident); !ok || id.Name != "nil" {
			return true
		}
	}
	return false
}

// isTokenHash reports whether e is x.TokenHash.
func isTokenHash(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "TokenHash"
}

// importNames maps each import's local name in f to its path.
func importNames(f *ast.File) map[string]string {
	names := map[string]string{}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = path
	}
	return names
}

func exprString(e ast.Expr) string {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		return exprString(e.Fun) + "(…)"
	}
	return "an expression"
}
