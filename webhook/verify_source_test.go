package webhook_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// TestVerifyComparesEverySignatureSourceCheck is a SOURCE-LEVEL check of
// webhook.go, not a timing test and not a proof: it guards against
// accidental regressions of one shape, and deliberate evasion will get past
// it. ADR-0085 says HMAC.Verify compares every signature entry with every
// secret in constant time. A break, an early return, a short-circuit or a
// plain byte comparison would make the work depend on which entry or secret
// matched, and every behavioural test would still pass, so this fails when
// Verify:
//   - compares signatures other than in one place, with crypto/hmac.Equal
//     or crypto/subtle.ConstantTimeCompare(...) == 1, or anywhere uses
//     bytes.Equal, bytes.Compare, strings.Compare, strings.EqualFold,
//     slices.Equal, reflect.DeepEqual or == / != on a string conversion;
//   - records a match other than as the whole condition of an if whose body
//     only assigns or increments plain variables, or as
//     v = <comparison> || v;
//   - doesn't run that comparison inside a loop over the entries (the
//     result of strings.Fields) and a loop over a slice it made itself,
//     each a range loop or a plain index loop (i := 0; i < len(x); i++)
//     over a variable assigned once;
//   - has a return, break, goto or labelled continue inside those loops, or
//     a continue inside the inner one;
//   - reads the recorded match inside the loops;
//   - returns nil anywhere but as its last statement, after an if on the
//     recorded match that returns an error.
//
// Import aliases are resolved by import path, and a local name shadowing a
// package it relies on fails. If Verify is restructured on purpose, rewrite
// this check to match; don't loosen it until it passes.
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
	c := verifyCheck{t: t, fset: fset, imports: map[string]string{}}
	for _, imp := range file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		c.imports[name] = path
	}
	c.run(verify)
}

type verifyCheck struct {
	t       *testing.T
	fset    *token.FileSet
	imports map[string]string // local name → import path
}

func (c *verifyCheck) at(n ast.Node) token.Position { return c.fset.Position(n.Pos()) }

// pkgFunc returns the import path and name of a call to a package's
// function, under whatever name the file imports the package.
func (c *verifyCheck) pkgFunc(n ast.Node) (path, name string) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return "", ""
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", ""
	}
	return c.imports[id.Name], sel.Sel.Name
}

func (c *verifyCheck) run(fn *ast.FuncDecl) {
	t := c.t
	c.noShadowedImports(fn)

	// Parent links, to see where the comparison sits.
	parent := map[ast.Node]ast.Node{}
	var stack []ast.Node
	ast.Inspect(fn, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if len(stack) > 0 {
			parent[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		return true
	})

	// The one comparison, and no plain byte comparison anywhere.
	var matches []ast.Expr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch path, name := c.pkgFunc(n); {
		case path == "crypto/hmac" && name == "Equal":
			matches = append(matches, n.(ast.Expr))
		case path == "crypto/subtle" && name == "ConstantTimeCompare":
			b, ok := parent[n].(*ast.BinaryExpr)
			if lit, isLit := unparenLit(b); ok && b.Op == token.EQL && ast.Unparen(b.X) == n && isLit && lit == "1" {
				matches = append(matches, b)
			} else {
				t.Errorf("%s: use subtle.ConstantTimeCompare(...) == 1", c.at(n))
			}
		case path == "bytes" && (name == "Equal" || name == "Compare"),
			path == "strings" && (name == "Compare" || name == "EqualFold"),
			path == "slices" && name == "Equal", path == "reflect" && name == "DeepEqual":
			t.Errorf("%s: %s.%s compares bytes in variable time", c.at(n), path, name)
		}
		if b, ok := n.(*ast.BinaryExpr); ok && (b.Op == token.EQL || b.Op == token.NEQ) && (isStringConversion(b.X) || isStringConversion(b.Y)) {
			t.Errorf("%s: == on a string conversion compares bytes in variable time", c.at(n))
		}
		return true
	})
	if len(matches) != 1 {
		t.Fatalf("Verify compares signatures in %d places, want exactly 1 (hmac.Equal or subtle.ConstantTimeCompare(...) == 1)", len(matches))
	}
	match := matches[0]
	for p := parent[match]; p != nil; p = parent[p] {
		if paren, ok := p.(*ast.ParenExpr); ok {
			match = paren
			continue
		}
		break
	}

	// How the match is recorded.
	results := map[string]bool{}
	allowedRead := map[*ast.Ident]bool{}
	switch p := parent[match].(type) {
	case *ast.IfStmt:
		if p.Cond != match {
			t.Fatalf("%s: the comparison must be the whole condition of its if", c.at(match))
		}
		if p.Else != nil {
			t.Fatalf("%s: the if around the comparison has an else branch", c.at(p.Else))
		}
		for _, s := range p.Body.List {
			for _, target := range c.targets(s) {
				results[target.Name] = true
			}
		}
	case *ast.BinaryExpr:
		v, ok := p.Y.(*ast.Ident)
		a, isAssign := parent[p].(*ast.AssignStmt)
		if !ok || p.Op != token.LOR || p.X != match || !isAssign || a.Tok != token.ASSIGN || len(a.Lhs) != 1 || len(a.Rhs) != 1 || a.Rhs[0] != p {
			t.Fatalf("%s: record the comparison as the condition of an if, or as v = <comparison> || v; anything else can skip it", c.at(match))
		}
		if lhs, ok := a.Lhs[0].(*ast.Ident); !ok || lhs.Name != v.Name {
			t.Fatalf("%s: record the comparison as v = <comparison> || v", c.at(a))
		}
		results[v.Name] = true
		allowedRead[v] = true
	default:
		t.Fatalf("%s: record the comparison as the condition of an if, or as v = <comparison> || v; anything else can skip it", c.at(match))
	}
	if len(results) == 0 {
		t.Fatalf("%s: the comparison's result is never recorded", c.at(match))
	}

	// The loops around it.
	origins := c.collections(fn)
	var loops []ast.Node
	for p := parent[match]; p != nil && p != fn; p = parent[p] {
		switch p.(type) {
		case *ast.RangeStmt, *ast.ForStmt:
			loops = append([]ast.Node{p}, loops...)
		case *ast.FuncLit:
			t.Fatalf("%s: the comparison is inside a function literal", c.at(p))
		}
	}
	over := map[string]bool{}
	for _, l := range loops {
		origin := c.loopOrigin(l, origins)
		if origin == "" {
			t.Errorf("%s: a loop around the comparison must range, or count with i := 0; i < len(x); i++, over the entries (strings.Fields) or a slice Verify makes, assigned once", c.at(l))
		}
		over[origin] = true
	}
	if len(loops) < 2 || !over["fields"] || !over["make"] {
		t.Fatalf("the comparison must run inside a loop over the signature entries (strings.Fields) and one over the expected signatures (a slice Verify makes); found %d loops", len(loops))
	}
	outer := loops[0]
	c.noEarlyExit(outer)

	// The match isn't read inside the loops.
	for _, n := range c.writes(outer) {
		allowedRead[n] = true
	}
	ast.Inspect(outer, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && results[id.Name] && !allowedRead[id] {
			t.Errorf("%s: %s is read inside the comparison loops, so a match can skip the remaining comparisons", c.at(id), id.Name)
		}
		return true
	})

	// Only the end returns nil, after checking the match.
	body := fn.Body.List
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		r, ok := n.(*ast.ReturnStmt)
		if ok && len(r.Results) == 1 && isNil(r.Results[0]) && (len(body) == 0 || r != body[len(body)-1]) {
			t.Errorf("%s: Verify returns nil before its final check", c.at(r))
		}
		return true
	})
	if len(body) < 2 {
		t.Fatal("Verify is too short to end with a check of the match and return nil")
	}
	last, ok := body[len(body)-1].(*ast.ReturnStmt)
	check, isIf := body[len(body)-2].(*ast.IfStmt)
	if !ok || len(last.Results) != 1 || !isNil(last.Results[0]) || !isIf || !mentions(check.Cond, results) || !returnsNonNil(check.Body) {
		t.Errorf("Verify must end with an if on the recorded match that returns an error, then return nil")
	}
}

// targets returns the plain variables s assigns, failing on anything else.
func (c *verifyCheck) targets(s ast.Stmt) []*ast.Ident {
	var lhs []ast.Expr
	switch s := s.(type) {
	case *ast.AssignStmt:
		if s.Tok != token.ASSIGN && s.Tok != token.ADD_ASSIGN {
			c.t.Fatalf("%s: the if around the comparison may only assign with = or +=", c.at(s))
		}
		lhs = s.Lhs
	case *ast.IncDecStmt:
		lhs = []ast.Expr{s.X}
	default:
		c.t.Fatalf("%s: the if around the comparison may only record the match, found %T", c.at(s), s)
	}
	var ids []*ast.Ident
	for _, e := range lhs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name == "_" {
			c.t.Fatalf("%s: record the match in a plain local variable, not %T", c.at(e), e)
		}
		ids = append(ids, id)
	}
	return ids
}

// writes returns the identifiers n assigns to.
func (c *verifyCheck) writes(n ast.Node) []*ast.Ident {
	var ids []*ast.Ident
	ast.Inspect(n, func(n ast.Node) bool {
		var lhs []ast.Expr
		switch n := n.(type) {
		case *ast.AssignStmt:
			lhs = n.Lhs
		case *ast.IncDecStmt:
			lhs = []ast.Expr{n.X}
		}
		for _, e := range lhs {
			if id, ok := e.(*ast.Ident); ok {
				ids = append(ids, id)
			}
		}
		return true
	})
	return ids
}

// collections maps each variable of fn assigned exactly once, from
// strings.Fields or make, to "fields" or "make".
func (c *verifyCheck) collections(fn *ast.FuncDecl) map[string]string {
	origin, count := map[string]string{}, map[string]int{}
	for _, id := range c.writes(fn.Body) {
		count[id.Name]++
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if s, ok := n.(*ast.RangeStmt); ok {
			for _, e := range []ast.Expr{s.Key, s.Value} {
				if id, ok := e.(*ast.Ident); ok {
					count[id.Name]++
				}
			}
		}
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
			return true
		}
		id, ok := a.Lhs[0].(*ast.Ident)
		if !ok {
			return true
		}
		if o := c.callOrigin(a.Rhs[0]); o != "" {
			origin[id.Name] = o
		}
		return true
	})
	for name := range origin {
		if count[name] != 1 {
			delete(origin, name)
		}
	}
	return origin
}

// callOrigin is "fields" for strings.Fields(...), "make" for make(...).
func (c *verifyCheck) callOrigin(e ast.Expr) string {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return ""
	}
	if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "make" {
		return "make"
	}
	if path, name := c.pkgFunc(call); path == "strings" && name == "Fields" {
		return "fields"
	}
	return ""
}

// loopOrigin returns what loop l goes over all of, or "".
func (c *verifyCheck) loopOrigin(l ast.Node, origins map[string]string) string {
	over := func(e ast.Expr) string {
		if id, ok := ast.Unparen(e).(*ast.Ident); ok {
			return origins[id.Name]
		}
		return c.callOrigin(e)
	}
	switch l := l.(type) {
	case *ast.RangeStmt:
		return over(l.X)
	case *ast.ForStmt:
		init, ok1 := l.Init.(*ast.AssignStmt)
		cond, ok2 := l.Cond.(*ast.BinaryExpr)
		post, ok3 := l.Post.(*ast.IncDecStmt)
		if !ok1 || !ok2 || !ok3 || init.Tok != token.DEFINE || len(init.Lhs) != 1 || len(init.Rhs) != 1 || cond.Op != token.LSS || post.Tok != token.INC {
			return ""
		}
		i, ok := init.Lhs[0].(*ast.Ident)
		zero, isLit := init.Rhs[0].(*ast.BasicLit)
		ci, ok4 := cond.X.(*ast.Ident)
		pi, ok5 := post.X.(*ast.Ident)
		length, ok6 := cond.Y.(*ast.CallExpr)
		if !ok || !isLit || zero.Value != "0" || !ok4 || !ok5 || ci.Name != i.Name || pi.Name != i.Name || !ok6 || len(length.Args) != 1 {
			return ""
		}
		if fn, ok := length.Fun.(*ast.Ident); !ok || fn.Name != "len" {
			return ""
		}
		for _, w := range c.writes(l.Body) {
			if w.Name == i.Name {
				c.t.Errorf("%s: the loop's index is changed inside the loop", c.at(w))
			}
		}
		return over(length.Args[0])
	}
	return ""
}

// noEarlyExit fails on anything that leaves outer, or a loop inside it,
// before the loops have gone over everything.
func (c *verifyCheck) noEarlyExit(outer ast.Node) {
	var inner []ast.Node
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		ast.Inspect(n, func(x ast.Node) bool {
			if x == n {
				return true
			}
			switch x := x.(type) {
			case *ast.FuncLit:
				return false
			case *ast.RangeStmt, *ast.ForStmt:
				inner = append(inner, x)
				walk(x)
				inner = inner[:len(inner)-1]
				return false
			case *ast.ReturnStmt:
				c.t.Errorf("%s: return inside the signature comparison loops", c.at(x))
			case *ast.BranchStmt:
				switch {
				case x.Tok == token.BREAK || x.Tok == token.GOTO:
					c.t.Errorf("%s: %s inside the signature comparison loops", c.at(x), x.Tok)
				case x.Tok == token.CONTINUE && x.Label != nil:
					c.t.Errorf("%s: labelled continue inside the signature comparison loops", c.at(x))
				case x.Tok == token.CONTINUE && len(inner) > 0:
					c.t.Errorf("%s: continue inside the loop over the secrets skips the remaining secrets", c.at(x))
				}
			}
			return true
		})
	}
	walk(outer)
}

// noShadowedImports fails when fn declares a name the file imports a
// package under, so a call through that name reaches the package.
func (c *verifyCheck) noShadowedImports(fn *ast.FuncDecl) {
	check := func(id *ast.Ident) {
		if id != nil && c.imports[id.Name] != "" {
			c.t.Errorf("%s: %s shadows the import of %s", c.at(id), id.Name, c.imports[id.Name])
		}
	}
	fields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, id := range f.Names {
				check(id)
			}
		}
	}
	fields(fn.Recv)
	ast.Inspect(fn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncType:
			fields(n.Params)
			fields(n.Results)
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, e := range n.Lhs {
					if id, ok := e.(*ast.Ident); ok {
						check(id)
					}
				}
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				for _, e := range []ast.Expr{n.Key, n.Value} {
					if id, ok := e.(*ast.Ident); ok {
						check(id)
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range n.Names {
				check(id)
			}
		case *ast.TypeSpec:
			check(n.Name)
		}
		return true
	})
}

func unparenLit(b *ast.BinaryExpr) (string, bool) {
	if b == nil {
		return "", false
	}
	lit, ok := ast.Unparen(b.Y).(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return "", false
	}
	return lit.Value, true
}

func isStringConversion(e ast.Expr) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "string"
}

func isNil(e ast.Expr) bool {
	id, ok := ast.Unparen(e).(*ast.Ident)
	return ok && id.Name == "nil"
}

// mentions reports whether e uses one of names.
func mentions(e ast.Expr, names map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && names[id.Name] {
			found = true
		}
		return true
	})
	return found
}

// returnsNonNil reports whether body returns something other than nil.
func returnsNonNil(body *ast.BlockStmt) bool {
	for _, s := range body.List {
		if r, ok := s.(*ast.ReturnStmt); ok && len(r.Results) > 0 && !isNil(r.Results[len(r.Results)-1]) {
			return true
		}
	}
	return false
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
