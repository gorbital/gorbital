package usecase_test

import (
	"errors"
	"fmt"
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
//     == 0, either way round), or !hmac.Equal(...), as the whole condition
//     of an if or as one of the conditions it joins with ||, where the if
//     returns an error;
//   - no such comparison exists;
//   - SelectInvitationByTokenHash is given anything but the token's hash,
//     in the same sense.
//
// The comparison may also be a match helper of this package: a function
// whose body is only return <comparison of p.TokenHash with q>, for two of
// its parameters p and q, where the comparison is ConstantTimeCompare(...)
// == 1 (either way round) or hmac.Equal(...) and the result is bool. A call
// of it counts as the comparison, under the same rules: !helper(...) is
// the refusal, and q's argument must be the token's hash.
//
// Import aliases are resolved by import path. If the code is restructured
// on purpose, rewrite this check to match; don't loosen it until it passes.
func TestInvitationTokenComparedInConstantTimeSourceCheck(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]any{}
	for _, p := range paths {
		if !strings.HasSuffix(p, "_test.go") {
			files[p] = nil
		}
	}
	checkTokenSources(t, files)
}

// reporter is where the check reports: the test, or a collector for the
// check's own cases.
type reporter interface {
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// checkTokenSources checks the files named in files, each read from disk
// when its source is nil.
func checkTokenSources(t reporter, files map[string]any) {
	fset := token.NewFileSet()
	at := func(n ast.Node) token.Position { return fset.Position(n.Pos()) }
	var parsed []*ast.File
	for path, src := range files {
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("%v", err)
		}
		parsed = append(parsed, f)
	}
	// Match helpers are found in every file first: a call can be in
	// another file than the helper.
	helpers := map[string]int{}
	for _, f := range parsed {
		c := tokenCheck{t: t, at: at, imports: importNames(f)}
		for name, hashArg := range c.matchHelpers(f) {
			helpers[name] = hashArg
		}
	}
	compares, lookups := 0, 0
	for _, f := range parsed {
		c := tokenCheck{t: t, at: at, imports: importNames(f), helpers: helpers}
		c.file(f)
		compares += c.compares
		lookups += c.lookups
	}
	if compares == 0 {
		t.Errorf("no constant-time comparison refuses an invitation whose TokenHash differs from the token's hash")
	}
	if lookups == 0 {
		t.Errorf("no call to SelectInvitationByTokenHash: update this check to how invitations are found now")
	}
}

type tokenCheck struct {
	t                 reporter
	at                func(ast.Node) token.Position
	imports           map[string]string // local name → import path
	helpers           map[string]int    // match helper → index of its hash argument
	compares, lookups int
}

// matchHelpers returns f's match helpers, with the index of the parameter
// TokenHash is compared with.
func (c *tokenCheck) matchHelpers(f *ast.File) map[string]int {
	found := map[string]int{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || len(fn.Body.List) != 1 {
			continue
		}
		if res := fn.Type.Results; res == nil || len(res.List) != 1 || len(res.List[0].Names) > 1 || !isIdent(res.List[0].Type, "bool") {
			continue
		}
		ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		args, ok := c.matchCall(ret.Results[0])
		if !ok {
			continue
		}
		params := paramIndexes(fn.Type.Params)
		for i, a := range args {
			sel, ok := ast.Unparen(a).(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "TokenHash" {
				continue
			}
			owner, ok := sel.X.(*ast.Ident)
			other, isIdent := ast.Unparen(args[1-i]).(*ast.Ident)
			if !ok || !isIdent || owner.Name == other.Name {
				continue
			}
			if _, isParam := params[owner.Name]; !isParam {
				continue
			}
			if hashArg, isParam := params[other.Name]; isParam {
				found[fn.Name.Name] = hashArg
			}
		}
	}
	return found
}

// matchCall returns the arguments of e when e is true exactly when they
// are equal: ConstantTimeCompare(...) == 1 either way round, or
// hmac.Equal(...).
func (c *tokenCheck) matchCall(e ast.Expr) ([]ast.Expr, bool) {
	if b, ok := ast.Unparen(e).(*ast.BinaryExpr); ok {
		call, lit := b.X, b.Y
		if _, isLit := ast.Unparen(call).(*ast.BasicLit); isLit {
			call, lit = lit, call
		}
		l, isLit := ast.Unparen(lit).(*ast.BasicLit)
		if args, returnsInt, ok := c.ctCompare(call); ok && returnsInt && isLit && l.Kind == token.INT && l.Value == "1" && b.Op == token.EQL {
			return args, true
		}
		return nil, false
	}
	if args, returnsInt, ok := c.ctCompare(e); ok && !returnsInt {
		return args, true
	}
	return nil, false
}

// isHelper reports whether fn is one of the match helpers.
func (c *tokenCheck) isHelper(fn *ast.FuncDecl) bool {
	_, ok := c.helpers[fn.Name.Name]
	return ok && fn.Recv == nil
}

// helperCall returns the hash argument of a call of a match helper.
func (c *tokenCheck) helperCall(e ast.Expr) (ast.Expr, bool) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return nil, false
	}
	hashArg, ok := c.helpers[id.Name]
	if !ok || hashArg >= len(call.Args) {
		return nil, false
	}
	return call.Args[hashArg], true
}

// paramIndexes maps each named parameter to its position.
func paramIndexes(fl *ast.FieldList) map[string]int {
	out := map[string]int{}
	i := 0
	for _, f := range fl.List {
		if len(f.Names) == 0 {
			i++
			continue
		}
		for _, n := range f.Names {
			out[n.Name] = i
			i++
		}
	}
	return out
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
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
		// A match helper is only its comparison, which its callers are
		// checked for.
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil && !c.isHelper(fn) {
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
			if hash, ok := c.helperCall(n); ok {
				switch {
				case !isHash(hash):
					t.Errorf("%s: %s is given %s, not the token's HashToken", c.at(hash), exprString(n.Fun), exprString(hash))
				case !refusal[n]:
					t.Errorf("%s: %s isn't a refusal: use it as !%s(...) in the condition of an if that returns an error", c.at(n), exprString(n.Fun), exprString(n.Fun))
				default:
					c.compares++
				}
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
// comparison fails: ConstantTimeCompare(...) != 1 or == 0, either way
// round, !hmac.Equal(...), or !helper(...) for a match helper.
func (c *tokenCheck) refusalCall(cond ast.Expr) ast.Expr {
	switch e := ast.Unparen(cond).(type) {
	case *ast.BinaryExpr:
		call, other := e.X, e.Y
		if _, isLit := ast.Unparen(call).(*ast.BasicLit); isLit {
			call, other = other, call
		}
		lit, ok := ast.Unparen(other).(*ast.BasicLit)
		if !ok || lit.Kind != token.INT {
			return nil
		}
		if refuses := e.Op == token.NEQ && lit.Value == "1" || e.Op == token.EQL && lit.Value == "0"; !refuses {
			return nil
		}
		if _, returnsInt, ok := c.ctCompare(call); ok && returnsInt {
			return ast.Unparen(call)
		}
	case *ast.UnaryExpr:
		if e.Op != token.NOT {
			return nil
		}
		if _, returnsInt, ok := c.ctCompare(e.X); ok && !returnsInt {
			return ast.Unparen(e.X)
		}
		if _, ok := c.helperCall(e.X); ok {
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

// acceptSource is the part of invitations.go the check reads, for the
// check's own cases: Accept looks the invitation up by the token's hash
// and, inside the transaction, refuses one whose hash differs.
const acceptSource = `package usecase

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/subtle"

	authlib "gorbital.dev/modules/auth"
)

func (s *Service) Accept(ctx context.Context, token string) error {
	now := s.clock()
	var inv orgsdomain.Invitation
	hash := authlib.HashToken(token)
	found, err := s.store.SelectInvitationByTokenHash(ctx, hash, false)
	if err != nil {
		return err
	}
	return s.store.InTx(ctx, func(tx Store) error {
		if inv, err = tx.SelectInvitation(ctx, found.OrgID, found.ID); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(inv.TokenHash, hash) != 1 || !inv.PendingAt(now) {
			return orgsdomain.ErrInvitationNotFound
		}
		return nil
	})
}
`

// The refusal acceptSource has, which most cases replace.
const refuseMismatch = "subtle.ConstantTimeCompare(inv.TokenHash, hash) != 1"

// tokenMatches is a match helper the cases call instead of comparing in
// Accept.
const tokenMatches = `

func tokenMatches(inv orgsdomain.Invitation, hash []byte) bool {
	return subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1
}
`

// collected is a reporter that keeps what the check reports.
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

// TestTokenSourceCheckCases runs the check on variants of Accept: forms a
// refactor may legitimately take pass it, and each regression it was
// written to catch, along with the near misses of those forms, fails it.
func TestTokenSourceCheckCases(t *testing.T) {
	for _, tt := range []struct {
		name  string
		edits []string // pairs of text in acceptSource and what replaces it
		other string   // a second file of the package, when not empty
		pass  bool
	}{
		{name: "Accept as it is", pass: true},

		// Equivalent forms.
		{name: "1 != subtle.ConstantTimeCompare(...)", edits: []string{refuseMismatch, "1 != subtle.ConstantTimeCompare(inv.TokenHash, hash)"}, pass: true},
		{name: "subtle.ConstantTimeCompare(...) == 0", edits: []string{refuseMismatch, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 0"}, pass: true},
		{name: "0 == subtle.ConstantTimeCompare(...)", edits: []string{refuseMismatch, "0 == subtle.ConstantTimeCompare(inv.TokenHash, hash)"}, pass: true},
		{name: "!hmac.Equal(...)", edits: []string{refuseMismatch, "!hmac.Equal(inv.TokenHash, hash)"}, pass: true},
		{name: "a tokenMatches helper", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: tokenMatches, pass: true},
		{name: "a helper with 1 == ...", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1", "1 == subtle.ConstantTimeCompare(inv.TokenHash, hash)", 1), pass: true},
		{name: "a helper with hmac.Equal", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1", "hmac.Equal(inv.TokenHash, hash)", 1), pass: true},
		{name: "a helper with the hash first", edits: []string{refuseMismatch, "!tokenMatches(hash, inv)"}, other: strings.Replace(tokenMatches, "inv orgsdomain.Invitation, hash []byte", "hash []byte, inv orgsdomain.Invitation", 1), pass: true},

		// The wrong polarity: these refuse the right token.
		{name: "subtle.ConstantTimeCompare(...) == 1 as the refusal", edits: []string{refuseMismatch, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1"}},
		{name: "1 == subtle.ConstantTimeCompare(...) as the refusal", edits: []string{refuseMismatch, "1 == subtle.ConstantTimeCompare(inv.TokenHash, hash)"}},
		{name: "0 != subtle.ConstantTimeCompare(...) as the refusal", edits: []string{refuseMismatch, "0 != subtle.ConstantTimeCompare(inv.TokenHash, hash)"}},
		{name: "hmac.Equal(...) as the refusal", edits: []string{refuseMismatch, "hmac.Equal(inv.TokenHash, hash)"}},
		{name: "a helper's result as the refusal", edits: []string{refuseMismatch, "tokenMatches(inv, hash)"}, other: tokenMatches},

		// Helpers that aren't match helpers.
		{name: "a helper with bytes.Equal", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1", "bytes.Equal(inv.TokenHash, hash)", 1)},
		{name: "a helper comparing the hash with itself", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "subtle.ConstantTimeCompare(inv.TokenHash, hash) == 1", "subtle.ConstantTimeCompare(inv.TokenHash, inv.TokenHash) == 1", 1)},
		{name: "a helper that returns the mismatch", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "== 1", "!= 1", 1)},
		{name: "a helper with a fast path", edits: []string{refuseMismatch, "!tokenMatches(inv, hash)"}, other: strings.Replace(tokenMatches, "\treturn subtle", "\tif len(hash) == 0 {\n\t\treturn true\n\t}\n\treturn subtle", 1)},
		{name: "a helper given the plain token", edits: []string{refuseMismatch, "!tokenMatches(inv, []byte(token))"}, other: tokenMatches},
		{name: "a helper's result discarded", edits: []string{refuseMismatch + " || ", "", "\t\treturn nil\n\t})", "\t\t_ = tokenMatches(inv, hash)\n\t\treturn nil\n\t})"}, other: tokenMatches},

		// The regressions the check was written for.
		{name: "bytes.Equal", edits: []string{refuseMismatch, "!bytes.Equal(inv.TokenHash, hash)"}},
		{name: "== on strings", edits: []string{refuseMismatch, "string(inv.TokenHash) != string(hash)"}},
		{name: "the hash compared with itself", edits: []string{refuseMismatch, "subtle.ConstantTimeCompare(inv.TokenHash, inv.TokenHash) != 1"}},
		{name: "the plain token compared", edits: []string{refuseMismatch, "subtle.ConstantTimeCompare(inv.TokenHash, []byte(token)) != 1"}},
		{name: "the result discarded", edits: []string{refuseMismatch + " || ", "", "\t\treturn nil\n\t})", "\t\t_ = subtle.ConstantTimeCompare(inv.TokenHash, hash)\n\t\treturn nil\n\t})"}},
		{name: "&& false", edits: []string{refuseMismatch, refuseMismatch + " && false"}},
		{name: "looked up by the plain token", edits: []string{"SelectInvitationByTokenHash(ctx, hash, false)", "SelectInvitationByTokenHash(ctx, []byte(token), false)"}},
		{name: "the hash reassigned", edits: []string{"\tif err != nil {\n\t\treturn err\n\t}\n\treturn s.store", "\tif err != nil {\n\t\treturn err\n\t}\n\thash = []byte(token)\n\treturn s.store"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := acceptSource
			for i := 0; i+1 < len(tt.edits); i += 2 {
				if !strings.Contains(src, tt.edits[i]) {
					t.Fatalf("the case's text to replace isn't in acceptSource:\n%s", tt.edits[i])
				}
				src = strings.Replace(src, tt.edits[i], tt.edits[i+1], 1)
			}
			files := map[string]any{"invitations.go": src}
			if tt.other != "" {
				files["helpers.go"] = "package usecase\n\nimport (\n\t\"bytes\"\n\t\"crypto/hmac\"\n\t\"crypto/subtle\"\n)\n" + tt.other
			}
			problems := collect(func(r reporter) { checkTokenSources(r, files) })
			switch {
			case tt.pass && len(problems) > 0:
				t.Errorf("the check refuses an equivalent form:\n%s", strings.Join(problems, "\n"))
			case !tt.pass && len(problems) == 0:
				t.Errorf("the check accepts it:\n%s\n%s", src, tt.other)
			}
		})
	}
}
