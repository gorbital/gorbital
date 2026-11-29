package authhttp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorbital.dev/actor"
	"gorbital.dev/config"
	"gorbital.dev/gorbital"
	authlib "gorbital.dev/modules/auth"
	"gorbital.dev/modules/settings"
)

// TestSignInLimitSharedAcrossInstances signs in with a wrong password,
// alternating between two app instances on one database: together they allow
// auth.login_attempts, not twice as many (ADR-0052).
func TestSignInLimitSharedAcrossInstances(t *testing.T) {
	first, url := newAppWithURL(t, nil)
	// Migrations are idempotent, so the second instance's are a no-op.
	second := buildApp(t, testConfig(t, map[string]string{"DATABASE_URL": url}))

	instances := []http.Handler{first.Handler(), second.Handler()}
	body := `{"email":"ada@example.com","password":"wrong password here"}`
	for i := range authlib.DefaultLoginAttempts {
		if r := do(t, instances[i%2], "POST", "/v1/auth/login", body); r.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d on instance %d = %d %s, want 401", i+1, i%2+1, r.code, r.body)
		}
	}
	for n, h := range instances {
		if r := do(t, h, "POST", "/v1/auth/login", body); r.code != http.StatusTooManyRequests || r.json["code"] != "too_many_attempts" {
			t.Errorf("attempt past the shared limit on instance %d = %d %s, want 429 too_many_attempts", n+1, r.code, r.body)
		}
	}
}

// ipLimit is the per-address limit the per-IP tests set: the minimum of
// auth.ip_requests_per_minute. The limiter is GCRA (ratelimitpg): n
// requests a minute is a burst of n that refills one request every
// minute/n, so request n+1 is refused only while less than minute/n has
// passed since the first. At the default of 60 that is one second, which a
// machine under load can take to send 61 requests, and request 61 was then
// allowed; at 10 it is six seconds for 11 requests.
const (
	ipLimit  = 10
	ipRefill = time.Minute / ipLimit
)

// limitIPs sets a's per-address limit to ipLimit.
func limitIPs(t *testing.T, a *testApp) {
	t.Helper()
	ctx := actor.With(context.Background(), actor.System("test"))
	store := a.Deps().Settings
	current, err := store.Get("auth.ip_requests_per_minute")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set(ctx, "auth.ip_requests_per_minute", json.RawMessage(strconv.Itoa(ipLimit)),
		settings.Change{Version: current.Version, Reason: "a limit that refills slower than the test sends"}); err != nil {
		t.Fatal(err)
	}
}

// burst is one client's budget being spent from start, the time its first
// request was sent, to tell a request the limiter must refuse from one it
// may allow because a request's worth refilled meanwhile.
type burst struct{ start time.Time }

func startBurst() burst { return burst{start: time.Now()} }

// refused fails unless r, the request of the burst named what, is 429
// rate_limited.
func (b burst) refused(t *testing.T, r response, what string) {
	t.Helper()
	if r.code == http.StatusTooManyRequests && r.json["code"] == "rate_limited" {
		return
	}
	if elapsed := time.Since(b.start); elapsed >= ipRefill {
		t.Fatalf("%s = %d %s; inconclusive: the burst took %v, and the limiter refills a request every %v, so the machine is too slow for this test", what, r.code, r.body, elapsed, ipRefill)
	}
	t.Errorf("%s = %d %s, want 429 rate_limited", what, r.code, r.body)
}

// TestPerIPLimitBehindTrustedProxy checks that clients behind one trusted
// load balancer have their own budgets, and that a client which isn't a
// trusted proxy can't choose its address to escape its limit.
func TestPerIPLimitBehindTrustedProxy(t *testing.T) {
	a := newApp(t, map[string]string{"APP_TRUSTED_PROXIES": "10.0.0.0/8"})
	limitIPs(t, a)
	h := a.Handler()
	// Checking a code for an address without an account is quick. Each
	// request uses another address: codes have their own limit per address.
	const path, proxy = "/v1/auth/verify-email", "10.0.0.5:443"
	n := 0
	body := func() string {
		n++
		return fmt.Sprintf(`{"email":"nobody%d@example.com","code":"000000"}`, n)
	}

	b := startBurst()
	for i := range ipLimit {
		if r := fromClient(t, h, "POST", path, body(), proxy, "X-Forwarded-For", "198.51.100.1"); r.code != http.StatusUnprocessableEntity {
			t.Fatalf("request %d through the proxy = %d %s, want 422", i+1, r.code, r.body)
		}
	}
	b.refused(t, fromClient(t, h, "POST", path, body(), proxy, "X-Forwarded-For", "198.51.100.1"), fmt.Sprintf("request %d from one client", ipLimit+1))
	if r := fromClient(t, h, "POST", path, body(), proxy, "X-Forwarded-For", "198.51.100.2"); r.code != http.StatusUnprocessableEntity {
		t.Errorf("another client behind the same proxy = %d %s, want 422", r.code, r.body)
	}

	const direct = "203.0.113.9:5555"
	b = startBurst()
	for i := range ipLimit {
		if r := fromClient(t, h, "POST", path, body(), direct, "X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i)); r.code != http.StatusUnprocessableEntity {
			t.Fatalf("request %d from an untrusted peer = %d %s, want 422", i+1, r.code, r.body)
		}
	}
	b.refused(t, fromClient(t, h, "POST", path, body(), direct, "X-Forwarded-For", "192.0.2.200"), fmt.Sprintf("request %d from an untrusted peer claiming new addresses", ipLimit+1))
}

// TestPerIPLimitGroupsIPv6 checks that every address of one IPv6 /64, which
// a single host or customer usually holds, shares one per-IP budget
// (security review AUTH-S-7, OPS-1).
func TestPerIPLimitGroupsIPv6(t *testing.T) {
	a := newApp(t, nil)
	limitIPs(t, a)
	h := a.Handler()
	verify := func(i int, remote string) response {
		return fromClient(t, h, "POST", "/v1/auth/verify-email", fmt.Sprintf(`{"email":"nobody%d@example.com","code":"000000"}`, i), remote)
	}
	b := startBurst()
	for i := range ipLimit {
		if r := verify(i, fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1)); r.code != http.StatusUnprocessableEntity {
			t.Fatalf("request %d from a new address of the /64 = %d %s, want 422", i+1, r.code, r.body)
		}
	}
	b.refused(t, verify(ipLimit, "[2001:db8:1:2:ffff:ffff:ffff:1]:443"), fmt.Sprintf("request %d from the same /64", ipLimit+1))
	if r := verify(ipLimit+1, "[2001:db8:1:3::1]:443"); r.code != http.StatusUnprocessableEntity {
		t.Errorf("request from another /64 = %d %s, want 422", r.code, r.body)
	}
}

func TestTrustedProxiesConfiguration(t *testing.T) {
	for value, wantErr := range map[string]bool{"": false, "10.0.0.0/8, 192.0.2.10": false, "0.0.0.0/0": true, "load-balancer": true} {
		_, err := gorbital.LoadConfig(config.Source{Getenv: func(k string) string {
			switch k {
			case "APP_TRUSTED_PROXIES":
				return value
			case "APP_ENV":
				return "development"
			case "AUTH_ENCRYPTION_KEYS":
				return testEncryptionKeys
			}
			return ""
		}, ReadFile: os.ReadFile})
		if gotErr := err != nil && strings.Contains(err.Error(), "APP_TRUSTED_PROXIES"); gotErr != wantErr {
			t.Errorf("LoadConfig(APP_TRUSTED_PROXIES=%q) error = %v, want error: %v", value, err, wantErr)
		}
	}
}
