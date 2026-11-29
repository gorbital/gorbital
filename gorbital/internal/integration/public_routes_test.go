package integration_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The tests in this file pin which operations anybody may call without
// signing in (security review 2026-09 GUARD-2). Deny by default makes a
// route public only through guard.Public(), or through operation.Register
// with an operation that has no Security, and either shows in the OpenAPI
// document as x-gorbital-guards: ["public"]. The contract tests delete the
// extension before comparing with the frozen v0.1.0 documents, so without
// these lists a route that became public, by a mistaken guard.Public() or
// a Security dropped in a refactor, passed every test. An operation
// without the extension at all, such as GET /version, is served outside
// gorbital's router and its guards, and is pinned the same way.
//
// Making a route public, or serving one outside the router, is a
// deliberate edit to these lists.

// exposure is what a document says anybody may call: the operations whose
// x-gorbital-guards include "public" (with a rate limit or a webhook
// signature check, say), and the operations that carry no
// x-gorbital-guards.
type exposure struct {
	public, unguarded []string
}

// signInPublic are the sign-in operations a Full app serves to callers
// who haven't signed in: every way to sign in, register, verify an
// address, reset a password, and the identity providers' callbacks.
var signInPublic = []string{
	"GET /v1/auth/github/callback",
	"GET /v1/auth/google/callback",
	"GET /v1/auth/{provider}/start",
	"POST /v1/auth/apple/callback",
	"POST /v1/auth/apple/notifications",
	"POST /v1/auth/apple/token",
	"POST /v1/auth/google/token",
	"POST /v1/auth/login",
	"POST /v1/auth/login/mfa",
	"POST /v1/auth/login/mfa/passkey",
	"POST /v1/auth/passkeys/login",
	"POST /v1/auth/passkeys/login/options",
	"POST /v1/auth/password/forgot",
	"POST /v1/auth/password/reset",
	"POST /v1/auth/register",
	"POST /v1/auth/verify-email",
	"POST /v1/auth/verify-email/resend",
	"POST /v1/auth/{provider}/nonce",
}

// integrationExposure is the app of this package with every built-in
// module, single- and multi-tenant: sign-in's public operations and the
// mail provider's webhook, which checks its own signature.
var integrationExposure = exposure{
	public:    append(slices.Clone(signInPublic), "POST /v1/webhooks/resend"),
	unguarded: []string{"GET /version"},
}

// goldenExposure is each committed examples/<app>/api/openapi.json.
var goldenExposure = map[string]exposure{
	"api-basic": {
		public: []string{
			"GET /v1/ping",
			"POST /v1/auth/login",
			"POST /v1/auth/password/forgot",
			"POST /v1/auth/password/reset",
			"POST /v1/auth/register",
			"POST /v1/auth/verify-email",
			"POST /v1/auth/verify-email/resend",
			"POST /v1/echo",
			"POST /v1/webhooks/resend",
		},
		unguarded: []string{"GET /version"},
	},
	"full-single": {
		public:    append(slices.Clone(signInPublic), "GET /v1/ping", "POST /v1/echo", "POST /v1/webhooks/resend"),
		unguarded: []string{"GET /version"},
	},
	"full-multi": {
		public:    append(slices.Clone(signInPublic), "GET /v1/ping", "POST /v1/echo", "POST /v1/webhooks/resend"),
		unguarded: []string{"GET /version"},
	},
	// The minimal app has no sign-in, so nothing is guarded.
	"minimal": {
		unguarded: []string{"GET /v1/ping", "GET /version", "POST /v1/echo"},
	},
	// Shelfie's own: sign-in by phone, and a partner's webhook, which
	// checks its signature.
	"shelfie": {
		public:    append(slices.Clone(signInPublic), "POST /v1/phone-sign-in", "POST /v1/phone-sign-in/code", "POST /v1/webhooks/partners/purchases"),
		unguarded: []string{"GET /version"},
	},
}

// TestPublicOperationsArePinned checks the exact set of operations the app
// with every built-in module lets anybody call, single- and multi-tenant.
func TestPublicOperationsArePinned(t *testing.T) {
	for name, doc := range map[string][]byte{"single-tenant": exportOpenAPI(t), "multi-tenant": exportMultiOpenAPI(t)} {
		t.Run(name, func(t *testing.T) {
			checkExposure(t, doc, integrationExposure)
		})
	}
}

// TestGoldenAppsPublicOperationsArePinned checks the same of every golden
// app's committed OpenAPI document, which CI regenerates from the app's
// code, so a route of a golden app or of a template it comes from that
// becomes public fails here. A new golden app needs its own entry.
func TestGoldenAppsPublicOperationsArePinned(t *testing.T) {
	docs, err := filepath.Glob(filepath.Join(repo, "examples", "*", "api", "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) == 0 {
		t.Fatal("no examples/*/api/openapi.json")
	}
	seen := map[string]bool{}
	for _, path := range docs {
		app := filepath.Base(filepath.Dir(filepath.Dir(path)))
		seen[app] = true
		t.Run(app, func(t *testing.T) {
			want, ok := goldenExposure[app]
			if !ok {
				t.Fatalf("%s has no entry in goldenExposure: list the operations it lets anybody call", path)
			}
			checkExposure(t, []byte(read(t, path)), want)
		})
	}
	for app := range goldenExposure {
		if !seen[app] {
			t.Errorf("goldenExposure lists %s, which has no api/openapi.json", app)
		}
	}
}

// checkExposure compares what doc lets anybody call with want.
func checkExposure(t *testing.T, doc []byte, want exposure) {
	t.Helper()
	var root struct {
		Paths map[string]map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(doc, &root); err != nil {
		t.Fatal(err)
	}
	var got exposure
	operations := 0
	for path, methods := range root.Paths {
		for method, op := range methods {
			operations++
			name := strings.ToUpper(method) + " " + path
			raw, ok := op["x-gorbital-guards"]
			if !ok {
				got.unguarded = append(got.unguarded, name)
				continue
			}
			var guards []string
			if err := json.Unmarshal(raw, &guards); err != nil {
				t.Errorf("%s: x-gorbital-guards = %s: %v", name, raw, err)
				continue
			}
			if slices.Contains(guards, "public") {
				got.public = append(got.public, name)
			}
		}
	}
	if operations == 0 {
		t.Fatal("the document has no operations")
	}
	compareOperations(t, "public (x-gorbital-guards: [\"public\"])", got.public, want.public)
	compareOperations(t, "served outside gorbital's router (no x-gorbital-guards)", got.unguarded, want.unguarded)
}

func compareOperations(t *testing.T, what string, got, want []string) {
	t.Helper()
	got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
	for _, op := range got {
		if !slices.Contains(want, op) {
			t.Errorf("%s is %s and isn't listed: if it should be, add it to the list in public_routes_test.go", op, what)
		}
	}
	for _, op := range want {
		if !slices.Contains(got, op) {
			t.Errorf("%s is listed as %s but isn't any more: remove it from the list in public_routes_test.go", op, what)
		}
	}
}
