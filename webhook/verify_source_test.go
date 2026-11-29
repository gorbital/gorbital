package webhook_test

import (
	"errors"
	"fmt"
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
//     or crypto/subtle.ConstantTimeCompare(...) == 1 (or 1 == ...), or
//     anywhere uses
//     bytes.Equal, bytes.Compare, strings.Compare, strings.EqualFold,
//     slices.Equal, reflect.DeepEqual or == / != on a string conversion;
//   - records a match other than as the whole condition of an if whose body
//     only assigns or increments plain variables, or as
//     v = <comparison> || v;
//   - doesn't run that comparison inside a loop over the entries (the
//     result of strings.Fields) and a loop over a slice it made itself,
//     each a range loop or a plain index loop (i := 0; i < len(x); i++)
//     over a variable assigned once, the slice from make and then changed,
//     if at all, only by x = append(x, ...) before the comparison loops;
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
	checkVerify(t, "webhook.go", nil)
}

// reporter is where a check reports: the test, or a collector for the
// check's own cases.
type reporter interface {
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// checkVerify checks func (*HMAC) Verify in the file at path, or in src
// when it isn't nil.
func checkVerify(t reporter, path string, src any) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		t.Fatalf("%v", err)
	}
	verify := hmacVerify(file)
	if verify == nil || verify.Body == nil {
		t.Fatalf("%s has no func (*HMAC) Verify: update this check to the new verifier", path)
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
	t       reporter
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
			// == 1, either way round: anything else, such as != 1 or
			// == 0, is true for a signature that doesn't match.
			b, ok := parent[n].(*ast.BinaryExpr)
			if ok && b.Op == token.EQL && (ast.Unparen(b.X) == n && isIntLit(b.Y, "1") || ast.Unparen(b.Y) == n && isIntLit(b.X, "1")) {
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
	origins, appends := c.collections(fn)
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
			t.Errorf("%s: a loop around the comparison must range, or count with i := 0; i < len(x); i++, over the entries (strings.Fields) or a slice Verify makes, assigned once and grown only by x = append(x, ...)", c.at(l))
		}
		over[origin] = true
	}
	if len(loops) < 2 || !over["fields"] || !over["make"] {
		t.Fatalf("the comparison must run inside a loop over the signature entries (strings.Fields) and one over the expected signatures (a slice Verify makes); found %d loops", len(loops))
	}
	outer := loops[0]
	c.noEarlyExit(outer)
	// A slice it made grows only before the loops compare against it: an
	// append inside or after them changes what is compared, or with what.
	for _, a := range appends {
		if a.End() > outer.Pos() {
			t.Errorf("%s: a slice the comparison loops go over is appended to inside or after them; build it before they start", c.at(a))
		}
	}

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
		t.Fatalf("Verify is too short to end with a check of the match and return nil")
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
// strings.Fields or make, to "fields" or "make". A slice from make may also
// grow by appending to itself, x = append(x, ...), which doesn't count as
// an assignment; those appends are returned, for the caller to check
// where they are.
func (c *verifyCheck) collections(fn *ast.FuncDecl) (map[string]string, []*ast.AssignStmt) {
	origin, count := map[string]string{}, map[string]int{}
	grown := map[string][]*ast.AssignStmt{}
	selfAppends := map[*ast.Ident]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok {
			if id := selfAppend(a); id != nil {
				selfAppends[id] = true
				grown[id.Name] = append(grown[id.Name], a)
			}
		}
		return true
	})
	for _, id := range c.writes(fn.Body) {
		if !selfAppends[id] {
			count[id.Name]++
		}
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
	var appends []*ast.AssignStmt
	for name := range origin {
		if count[name] != 1 || origin[name] != "make" && len(grown[name]) > 0 {
			delete(origin, name)
			continue
		}
		appends = append(appends, grown[name]...)
	}
	return origin, appends
}

// selfAppend returns x when a is x = append(x, ...), a plain variable
// appended to itself.
func selfAppend(a *ast.AssignStmt) *ast.Ident {
	if a.Tok != token.ASSIGN || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return nil
	}
	lhs, ok := a.Lhs[0].(*ast.Ident)
	if !ok {
		return nil
	}
	call, ok := ast.Unparen(a.Rhs[0]).(*ast.CallExpr)
	if !ok || len(call.Args) < 2 || call.Ellipsis.IsValid() {
		return nil
	}
	if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "append" {
		return nil
	}
	if first, ok := call.Args[0].(*ast.Ident); !ok || first.Name != lhs.Name {
		return nil
	}
	return lhs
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

// isIntLit reports whether e is the integer literal value.
func isIntLit(e ast.Expr, value string) bool {
	lit, ok := ast.Unparen(e).(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == value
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

// verifySource is Verify as webhook.go has it, for the check's own cases.
const verifySource = `package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"strings"
)

func (v *HMAC) Verify(_ context.Context, header http.Header, body []byte) error {
	c := &v.cfg
	var id, timestamp string
	signatures := header.Get(c.SignatureHeader)
	if signatures == "" {
		return ErrInvalidSignature
	}
	expected := make([][]byte, len(c.Secrets))
	for i, secret := range c.Secrets {
		mac := hmac.New(sha256.New, secret)
		c.Signed(mac, id, timestamp, body)
		expected[i] = mac.Sum(nil)
	}
	valid := false
	for _, entry := range strings.Fields(signatures) {
		encoded, ok := strings.CutPrefix(entry, c.SignaturePrefix)
		if !ok {
			continue
		}
		sig, err := c.decode(encoded)
		if err != nil {
			continue
		}
		for _, e := range expected {
			if hmac.Equal(sig, e) {
				valid = true
			}
		}
	}
	if !valid {
		return ErrInvalidSignature
	}
	return nil
}
`

// The forms of building the expected signatures and comparing them that
// the cases below use.
const (
	buildExpected = `	expected := make([][]byte, len(c.Secrets))
	for i, secret := range c.Secrets {
		mac := hmac.New(sha256.New, secret)
		c.Signed(mac, id, timestamp, body)
		expected[i] = mac.Sum(nil)
	}`
	compareEntry = `			if hmac.Equal(sig, e) {
				valid = true
			}`
)

// collected is a reporter that keeps what a check reports.
type collected struct{ problems []string }

// errStopped is what Fatalf panics with, to end the check as t.Fatalf would.
var errStopped = errors.New("check stopped")

func (c *collected) Errorf(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

func (c *collected) Fatalf(format string, args ...any) {
	c.Errorf(format, args...)
	panic(errStopped)
}

// collect runs check and returns what it reported.
func collect(check func(reporter)) (problems []string) {
	c := &collected{}
	defer func() {
		if r := recover(); r != nil && r != errStopped { //nolint:errorlint // the sentinel itself, never wrapped
			panic(r)
		}
		problems = c.problems
	}()
	check(c)
	return c.problems
}

// TestVerifySourceCheckCases runs the check on variants of Verify: forms a
// refactor may legitimately take pass it, and each regression it was
// written to catch, along with the near misses of those forms, fails it.
func TestVerifySourceCheckCases(t *testing.T) {
	for _, tt := range []struct {
		name  string
		edits []string // pairs of text in verifySource and what replaces it
		pass  bool
	}{
		{name: "Verify as it is", pass: true},

		// Equivalent forms.
		{name: "make with a capacity, then append", edits: []string{buildExpected, `	expected := make([][]byte, 0, len(c.Secrets))
	for _, secret := range c.Secrets {
		mac := hmac.New(sha256.New, secret)
		c.Signed(mac, id, timestamp, body)
		expected = append(expected, mac.Sum(nil))
	}`}, pass: true},
		{name: "subtle.ConstantTimeCompare(...) == 1", edits: []string{compareEntry, `			if subtle.ConstantTimeCompare(sig, e) == 1 {
				valid = true
			}`}, pass: true},
		{name: "1 == subtle.ConstantTimeCompare(...)", edits: []string{compareEntry, `			if 1 == subtle.ConstantTimeCompare(sig, e) {
				valid = true
			}`}, pass: true},
		{name: "counting matches", edits: []string{compareEntry, `			if hmac.Equal(sig, e) {
				matches++
			}`, "\tvalid := false\n", "\tmatches := 0\n", "\tif !valid {\n", "\tif matches == 0 {\n"}, pass: true},
		{name: "valid = comparison || valid", edits: []string{compareEntry, `			valid = hmac.Equal(sig, e) || valid`}, pass: true},

		// Appending, but not as a slice built before the comparison.
		{name: "the slice cut after it is built", edits: []string{"\tvalid := false\n", "\texpected = expected[:1]\n\tvalid := false\n"}},
		{name: "append to a slice of another", edits: []string{buildExpected, `	expected := make([][]byte, 0, len(c.Secrets))
	for _, secret := range c.Secrets {
		mac := hmac.New(sha256.New, secret)
		c.Signed(mac, id, timestamp, body)
		expected = append(expected[:0], mac.Sum(nil))
	}`}},
		{name: "append to a slice not from make", edits: []string{buildExpected, `	var expected [][]byte
	for _, secret := range c.Secrets {
		mac := hmac.New(sha256.New, secret)
		c.Signed(mac, id, timestamp, body)
		expected = append(expected, mac.Sum(nil))
	}`}},
		{name: "append inside the comparison loops", edits: []string{compareEntry, `			expected = append(expected, sig)
			if hmac.Equal(sig, e) {
				valid = true
			}`}},
		{name: "append after the comparison loops", edits: []string{"\tif !valid {\n", "\texpected = append(expected, nil)\n\tif !valid {\n"}},

		// The wrong polarity.
		{name: "subtle.ConstantTimeCompare(...) != 1 as a match", edits: []string{compareEntry, `			if subtle.ConstantTimeCompare(sig, e) != 1 {
				valid = true
			}`}},
		{name: "1 != subtle.ConstantTimeCompare(...) as a match", edits: []string{compareEntry, `			if 1 != subtle.ConstantTimeCompare(sig, e) {
				valid = true
			}`}},
		{name: "0 == subtle.ConstantTimeCompare(...) as a match", edits: []string{compareEntry, `			if 0 == subtle.ConstantTimeCompare(sig, e) {
				valid = true
			}`}},

		// The regressions the check was written for.
		{name: "bytes.Equal", edits: []string{"hmac.Equal(sig, e)", "bytes.Equal(sig, e)"}},
		{name: "== on strings", edits: []string{"hmac.Equal(sig, e)", "string(sig) == string(e)"}},
		{name: "break after a match", edits: []string{"\t\t\t\tvalid = true\n", "\t\t\t\tvalid = true\n\t\t\t\tbreak\n"}},
		{name: "return on a match", edits: []string{"\t\t\t\tvalid = true\n", "\t\t\t\treturn nil\n"}},
		{name: "the result discarded", edits: []string{compareEntry, `			_ = hmac.Equal(sig, e)
			valid = true`}},
		{name: "&& false", edits: []string{"if hmac.Equal(sig, e) {", "if hmac.Equal(sig, e) && false {"}},
		{name: "a match flag in a struct field", edits: []string{"\t\t\t\tvalid = true\n", "\t\t\t\tv.matched = true\n"}},
		{name: "a fast path before the loops", edits: []string{"\tvalid := false\n", "\tif len(expected) == 1 && hmac.Equal([]byte(signatures), expected[0]) {\n\t\treturn nil\n\t}\n\tvalid := false\n"}},
		{name: "the match read inside the loops", edits: []string{"\t\tfor _, e := range expected {\n", "\t\tif valid {\n\t\t\tcontinue\n\t\t}\n\t\tfor _, e := range expected {\n"}},
		{name: "a loop over only the first secret", edits: []string{"for _, e := range expected {", "for _, e := range expected[:1] {"}},
		{name: "hmac shadowed", edits: []string{"\tvalid := false\n", "\thmac := fakeHMAC{}\n\tvalid := false\n"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := verifySource
			for i := 0; i+1 < len(tt.edits); i += 2 {
				if !strings.Contains(src, tt.edits[i]) {
					t.Fatalf("the case's text to replace isn't in verifySource:\n%s", tt.edits[i])
				}
				src = strings.Replace(src, tt.edits[i], tt.edits[i+1], 1)
			}
			problems := collect(func(r reporter) { checkVerify(r, "case.go", src) })
			switch {
			case tt.pass && len(problems) > 0:
				t.Errorf("the check refuses an equivalent form:\n%s", strings.Join(problems, "\n"))
			case !tt.pass && len(problems) == 0:
				t.Errorf("the check accepts it:\n%s", src)
			}
		})
	}
}
