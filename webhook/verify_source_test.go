package webhook_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestVerifyComparesEverySignatureSourceCheck is a SOURCE-LEVEL check, not a
// timing test: timing can't be measured reliably in a unit test, so it reads
// webhook.go and fails when HMAC.Verify could stop comparing early. ADR-0085
// claims "every entry is compared with every secret in constant time"; a
// break, a return, a short-circuit or a check of the result inside the
// comparison loops would make the number of comparisons depend on which
// entry or secret matched, and every behavioural test would still pass.
//
// The rules, each of which a removed protection breaks:
//   - Verify calls hmac.Equal exactly once (bytes.Equal or == fails here);
//   - that call is the whole condition of an if whose body only assigns;
//   - every loop around it is a range loop over its whole input;
//   - inside the outermost of those loops there is no return, break, goto
//     or labelled continue, and no continue inside an inner loop;
//   - inside those loops the variables the if assigns are never read, so
//     no condition can skip the remaining comparisons once one matched.
//
// If Verify is restructured on purpose, rewrite this check to match; don't
// loosen it until it passes.
func TestVerifyComparesEverySignatureSourceCheck(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "webhook.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	verify := hmacVerify(file)
	if verify == nil || verify.Body == nil {
		t.Fatal("webhook.go has no func (*HMAC) Verify: update this check to the new verifier")
	}

	// Find hmac.Equal and the path of nodes leading to it.
	var calls [][]ast.Node
	var stack []ast.Node
	ast.Inspect(verify.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if isCall(n, "hmac", "Equal") {
			calls = append(calls, append([]ast.Node(nil), stack...))
		}
		return true
	})
	if len(calls) != 1 {
		t.Fatalf("Verify calls hmac.Equal %d times, want exactly 1 (signatures must be compared with hmac.Equal, in one place)", len(calls))
	}
	path := calls[0]
	call := path[len(path)-1]
	at := func(n ast.Node) token.Position { return fset.Position(n.Pos()) }

	// The call is the whole condition of an if whose body only assigns.
	var cond *ast.IfStmt
	for i := len(path) - 2; i >= 0; i-- {
		if s, ok := path[i].(*ast.IfStmt); ok {
			cond = s
			break
		}
	}
	if cond == nil || ast.Unparen(cond.Cond) != call {
		t.Fatalf("%s: hmac.Equal must be the whole condition of an if, not part of an expression that can short-circuit", at(call))
	}
	results := map[string]bool{}
	for _, s := range cond.Body.List {
		a, ok := s.(*ast.AssignStmt)
		if !ok {
			t.Fatalf("%s: the if around hmac.Equal may only record the match, found %T", at(s), s)
		}
		for _, lhs := range a.Lhs {
			if id, ok := lhs.(*ast.Ident); ok {
				results[id.Name] = true
			}
		}
	}
	if cond.Else != nil {
		t.Fatalf("%s: the if around hmac.Equal has an else branch", at(cond.Else))
	}

	// Every loop around the call is a range loop.
	var loops []ast.Node
	for _, n := range path {
		switch n.(type) {
		case *ast.RangeStmt:
			loops = append(loops, n)
		case *ast.ForStmt:
			t.Fatalf("%s: a for loop with a condition encloses hmac.Equal; only range loops can't stop early", at(n))
		}
	}
	if len(loops) < 2 {
		t.Fatalf("hmac.Equal is inside %d range loops, want one over the entries and one over the secrets", len(loops))
	}
	outer := loops[0]

	// Nothing inside the outermost loop leaves it, or an inner loop, early.
	var inner []ast.Node // loops nested in outer, innermost last
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		ast.Inspect(n, func(c ast.Node) bool {
			if c == n {
				return true
			}
			switch c := c.(type) {
			case *ast.FuncLit:
				return false
			case *ast.RangeStmt, *ast.ForStmt:
				inner = append(inner, c)
				walk(c)
				inner = inner[:len(inner)-1]
				return false
			case *ast.ReturnStmt:
				t.Errorf("%s: return inside the signature comparison loops", at(c))
			case *ast.BranchStmt:
				switch {
				case c.Tok == token.BREAK || c.Tok == token.GOTO:
					t.Errorf("%s: %s inside the signature comparison loops", at(c), c.Tok)
				case c.Tok == token.CONTINUE && c.Label != nil:
					t.Errorf("%s: labelled continue inside the signature comparison loops", at(c))
				case c.Tok == token.CONTINUE && len(inner) > 0:
					t.Errorf("%s: continue inside the loop over the secrets skips the remaining secrets", at(c))
				}
			}
			return true
		})
	}
	walk(outer)

	// The recorded match is never read inside the loops.
	written := map[*ast.Ident]bool{}
	ast.Inspect(outer, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && a.Tok == token.ASSIGN {
			for _, lhs := range a.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					written[id] = true
				}
			}
		}
		return true
	})
	ast.Inspect(outer, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && results[id.Name] && !written[id] {
			t.Errorf("%s: %s is read inside the signature comparison loops, so a match can skip the remaining comparisons", at(id), id.Name)
		}
		return true
	})
}

// hmacVerify returns func (*HMAC) Verify in file.
func hmacVerify(file *ast.File) *ast.FuncDecl {
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Verify" || fn.Recv == nil || len(fn.Recv.List) != 1 {
			continue
		}
		if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "HMAC" {
				return fn
			}
		}
	}
	return nil
}

// isCall reports whether n calls pkg.name.
func isCall(n ast.Node, pkg, name string) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}
