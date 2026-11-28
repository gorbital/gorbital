package social_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"gorbital.dev/modules/auth/social"
)

// The provider's keys are fetched again at most this often; the tests step
// a fake clock across it.
const refetch = 30 * time.Second

const (
	keysIssuer = "https://accounts.google.com"
	keysClient = "web.apps.googleusercontent.com"
)

// fakeClock is read by sign-in and by go-oidc's fetch goroutine.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// signingKey is an RSA key with its kid.
type signingKey struct {
	id  string
	key *rsa.PrivateKey
}

func newSigningKey(t *testing.T, id string) signingKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return signingKey{id: id, key: key}
}

// sign returns a compact RS256 JWT of claims, naming kid in its header.
func (k signingKey) sign(t *testing.T, kid string, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: k.key, KeyID: kid}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// keysServer is a provider's JWKS endpoint that counts its requests.
type keysServer struct {
	*httptest.Server
	hits atomic.Int64
	mu   sync.Mutex
	keys []signingKey
	body []byte // served instead of the keys when set
	// failure, when set, is how every fetch fails: "500", "garbage" (not
	// JSON) or "drop" (the connection closed with no response).
	failure string
}

func newKeysServer(t *testing.T, keys ...signingKey) *keysServer {
	t.Helper()
	s := &keysServer{keys: keys}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		body, failure := s.body, s.failure
		set := jose.JSONWebKeySet{}
		for _, k := range s.keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.key.PublicKey, KeyID: k.id, Algorithm: string(jose.RS256), Use: "sig"})
		}
		s.mu.Unlock()
		switch failure {
		case "500":
			http.Error(w, "backend error", http.StatusInternalServerError)
			return
		case "garbage":
			body = []byte(`{"keys": [`)
		case "drop":
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if body != nil {
			_, _ = w.Write(body)
			return
		}
		_ = json.NewEncoder(w).Encode(set)
	})
	mux.HandleFunc("GET /moved", func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		http.Redirect(w, r, "/keys", http.StatusFound)
	})
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
		http.Redirect(w, r, "/keys", http.StatusFound)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *keysServer) setFailure(failure string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = failure
}

func (s *keysServer) setKeys(keys ...signingKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = keys
}

func (s *keysServer) endpoints(path string) social.Endpoints {
	return social.Endpoints{
		AuthURL: s.URL + "/authorize", TokenURL: s.URL + "/token", KeysURL: s.URL + path, Issuers: []string{keysIssuer},
	}
}

func (s *keysServer) googleProvider(t *testing.T, clock *fakeClock, path string) *social.Provider {
	t.Helper()
	p, err := social.NewGoogle(social.GoogleConfig{
		ClientID: keysClient, ClientSecret: "GOCSPX-secret", Endpoints: s.endpoints(path), Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func idClaims(clock *fakeClock) map[string]any {
	now := clock.Now()
	return map[string]any{
		"iss": keysIssuer, "aud": keysClient, "sub": "g-1", "nonce": "n",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
}

// forged returns n tokens of each kind an attacker can send without the
// provider's key: an unknown kid, a known kid with another key's signature,
// and no kid. Each reaches the key set: compact RS256, under 16 KiB, with a
// nonce.
func forged(t *testing.T, clock *fakeClock, knownKID string, n int) []string {
	t.Helper()
	attacker := newSigningKey(t, "attacker")
	var toks []string
	for i := range n {
		toks = append(toks,
			attacker.sign(t, "random-"+strings.Repeat("x", i%7)+string(rune('a'+i%26)), idClaims(clock)),
			attacker.sign(t, knownKID, idClaims(clock)),
			attacker.sign(t, "", idClaims(clock)),
		)
	}
	return toks
}

func verify(p *social.Provider, tok string) error {
	_, err := p.VerifyIDToken(context.Background(), tok, "n")
	return err
}

func refuseAll(t *testing.T, p *social.Provider, toks []string) {
	t.Helper()
	for _, tok := range toks {
		if err := verify(p, tok); !errors.Is(err, social.ErrInvalidToken) {
			t.Fatalf("VerifyIDToken(forged) error = %v, want ErrInvalidToken", err)
		}
	}
}

func wantHits(t *testing.T, srv *keysServer, want int64, when string) {
	t.Helper()
	if got := srv.hits.Load(); got != want {
		t.Fatalf("%s: the provider's keys were fetched %d times, want %d", when, got, want)
	}
}

func TestForgedTokensDontFetchTheKeysEachTime(t *testing.T) {
	const n = 20
	google := newSigningKey(t, "google-1")

	t.Run("cold start", func(t *testing.T) {
		srv, clock := newKeysServer(t, google), newClock()
		p := srv.googleProvider(t, clock, "/keys")
		refuseAll(t, p, forged(t, clock, google.id, n))
		wantHits(t, srv, 1, "60 forged tokens before any sign-in")
		// The one fetch cached the keys: a real token still verifies.
		if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
			t.Fatalf("VerifyIDToken(valid) after forged tokens = %v", err)
		}
		wantHits(t, srv, 1, "a valid token after them")
	})

	t.Run("warm", func(t *testing.T) {
		srv, clock := newKeysServer(t, google), newClock()
		p := srv.googleProvider(t, clock, "/keys")
		if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
			t.Fatalf("VerifyIDToken(valid) = %v", err)
		}
		wantHits(t, srv, 1, "the first sign-in")
		toks := forged(t, clock, google.id, n)
		refuseAll(t, p, toks)
		wantHits(t, srv, 1, "60 forged tokens within the interval")

		clock.Advance(refetch - time.Second)
		refuseAll(t, p, toks[:3])
		wantHits(t, srv, 1, "forged tokens a second before the interval ends")

		// Each interval allows one fetch, however many tokens arrive.
		for i := range int64(3) {
			clock.Advance(refetch)
			refuseAll(t, p, forged(t, clock, google.id, n))
			wantHits(t, srv, 2+i, "forged tokens after another interval")
		}
		if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
			t.Fatalf("VerifyIDToken(valid) after the attack = %v", err)
		}
	})

	// A failed fetch counts like any other: an unreachable or broken
	// provider must not make every token a new request.
	for _, failure := range []string{"500", "garbage", "drop"} {
		t.Run("provider failing with "+failure, func(t *testing.T) {
			srv, clock := newKeysServer(t, google), newClock()
			srv.setFailure(failure)
			p := srv.googleProvider(t, clock, "/keys")
			for i := range int64(2) {
				refuseAll(t, p, forged(t, clock, google.id, n))
				refuseAll(t, p, []string{google.sign(t, google.id, idClaims(clock))})
				wantHits(t, srv, 1+i, "failed fetches within an interval")
				clock.Advance(refetch)
			}
			// The provider recovers: the next interval's fetch caches the keys.
			srv.setFailure("")
			if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
				t.Fatalf("VerifyIDToken(valid) after the provider recovered = %v", err)
			}
			wantHits(t, srv, 3, "the fetch after the provider recovered")
		})
	}
}

// A clock that went back allows one fetch, rather than none until it has
// caught up with the last one, then counts the interval from there.
func TestKeysFetchAfterTheClockWentBack(t *testing.T) {
	google := newSigningKey(t, "google-1")
	srv, clock := newKeysServer(t, google), newClock()
	p := srv.googleProvider(t, clock, "/keys")
	if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(valid) = %v", err)
	}
	wantHits(t, srv, 1, "the first sign-in")

	clock.Advance(-time.Hour)
	refuseAll(t, p, forged(t, clock, google.id, 5))
	wantHits(t, srv, 2, "forged tokens after the clock went back an hour")
	refuseAll(t, p, forged(t, clock, google.id, 5))
	clock.Advance(refetch - time.Second)
	refuseAll(t, p, forged(t, clock, google.id, 5))
	wantHits(t, srv, 2, "forged tokens within the interval of the earlier time")
}

// The keys are fetched with a copy of the app's client, so its redirect
// policy and timeout still apply.
func TestKeysFetchKeepsTheAppsClient(t *testing.T) {
	google := newSigningKey(t, "google-1")
	provider := func(t *testing.T, srv *keysServer, clock *fakeClock, path string, client *http.Client) *social.Provider {
		t.Helper()
		p, err := social.NewGoogle(social.GoogleConfig{
			ClientID: keysClient, ClientSecret: "GOCSPX-secret", Endpoints: srv.endpoints(path), Now: clock.Now, HTTPClient: client,
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("redirect policy", func(t *testing.T) {
		srv, clock := newKeysServer(t, google), newClock()
		var refused atomic.Bool
		p := provider(t, srv, clock, "/moved", &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			refused.Store(true)
			return errors.New("no redirects")
		}})
		err := verify(p, google.sign(t, google.id, idClaims(clock)))
		if !errors.Is(err, social.ErrInvalidToken) || !refused.Load() {
			t.Fatalf("VerifyIDToken() through a redirect the app refuses = %v (CheckRedirect called: %t), want ErrInvalidToken", err, refused.Load())
		}
		wantHits(t, srv, 1, "a redirect the app refuses")
	})

	t.Run("timeout", func(t *testing.T) {
		srv, clock := newKeysServer(t, google), newClock()
		p := provider(t, srv, clock, "/slow", &http.Client{Timeout: 100 * time.Millisecond})
		start := time.Now()
		err := verify(p, google.sign(t, google.id, idClaims(clock)))
		if !errors.Is(err, social.ErrInvalidToken) || time.Since(start) > time.Second {
			t.Fatalf("VerifyIDToken() with a 100 ms timeout against a 2 s server = %v after %s, want ErrInvalidToken within 1s", err, time.Since(start))
		}
	})
}

func TestAppleNotificationsDontFetchTheKeysEachTime(t *testing.T) {
	appleSigning := newSigningKey(t, "apple-1")
	srv, clock := newKeysServer(t, appleSigning), newClock()
	ep := srv.endpoints("/keys")
	ep.Issuers = []string{"https://appleid.apple.com"}
	p, err := social.NewApple(social.AppleConfig{
		TeamID: "TEAM123456", KeyID: "KEY1234567", PrivateKey: appleKey(t), BundleIDs: []string{"com.example.app"}, Endpoints: ep, Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	notification := func(k signingKey, kid string) string {
		now := clock.Now()
		return k.sign(t, kid, map[string]any{
			"iss": "https://appleid.apple.com", "aud": "com.example.app", "iat": now.Unix(), "jti": "j-" + kid,
			"events": `{"type":"consent-revoked","sub":"a-1","event_time":` + jsonInt(now.UnixMilli()) + `}`,
		})
	}
	if _, err := p.AppleNotification(context.Background(), notification(appleSigning, appleSigning.id)); err != nil {
		t.Fatalf("AppleNotification(valid) = %v", err)
	}
	attacker := newSigningKey(t, "attacker")
	for i := range 30 {
		for _, kid := range []string{"unknown-" + string(rune('a'+i%26)), appleSigning.id, ""} {
			if _, err := p.AppleNotification(context.Background(), notification(attacker, kid)); !errors.Is(err, social.ErrInvalidToken) {
				t.Fatalf("AppleNotification(forged, kid %q) error = %v, want ErrInvalidToken", kid, err)
			}
		}
	}
	wantHits(t, srv, 1, "90 forged notifications")
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestKeyRotation(t *testing.T) {
	oldKey, newKey := newSigningKey(t, "google-1"), newSigningKey(t, "google-2")
	srv, clock := newKeysServer(t, oldKey), newClock()
	p := srv.googleProvider(t, clock, "/keys")
	if err := verify(p, oldKey.sign(t, oldKey.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(old key) = %v", err)
	}

	// Google publishes a new key and starts signing with it, just after the
	// fetch: its tokens are refused until the interval ends, without a fetch.
	srv.setKeys(oldKey, newKey)
	clock.Advance(time.Second)
	if err := verify(p, newKey.sign(t, newKey.id, idClaims(clock))); !errors.Is(err, social.ErrInvalidToken) {
		t.Fatalf("VerifyIDToken(new key) within the interval = %v, want ErrInvalidToken", err)
	}
	wantHits(t, srv, 1, "a new key within the interval")
	if err := verify(p, oldKey.sign(t, oldKey.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(old key) within the interval = %v", err)
	}

	clock.Advance(refetch)
	if err := verify(p, newKey.sign(t, newKey.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(new key) after the interval = %v", err)
	}
	wantHits(t, srv, 2, "a new key after the interval")
	if err := verify(p, newKey.sign(t, newKey.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(new key) again = %v", err)
	}
	wantHits(t, srv, 2, "the new key, now cached")

	// The old key is withdrawn: the next fetch, after an interval, drops it.
	srv.setKeys(newKey)
	clock.Advance(refetch)
	if err := verify(p, newSigningKey(t, "google-3").sign(t, "google-3", idClaims(clock))); !errors.Is(err, social.ErrInvalidToken) {
		t.Fatalf("VerifyIDToken(unknown key) = %v, want ErrInvalidToken", err)
	}
	wantHits(t, srv, 3, "an unknown key after the interval")
	if err := verify(p, oldKey.sign(t, oldKey.id, idClaims(clock))); !errors.Is(err, social.ErrInvalidToken) {
		t.Fatalf("VerifyIDToken(withdrawn key) = %v, want ErrInvalidToken", err)
	}
}

func TestKeysFetchFollowsRedirects(t *testing.T) {
	google := newSigningKey(t, "google-1")
	srv, clock := newKeysServer(t, google), newClock()
	p := srv.googleProvider(t, clock, "/moved")
	if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(valid) through a redirect = %v", err)
	}
	wantHits(t, srv, 2, "one fetch through a redirect")
}

func TestKeySetOverOneMiBIsRefused(t *testing.T) {
	google := newSigningKey(t, "google-1")
	srv, clock := newKeysServer(t, google), newClock()
	set, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &google.key.PublicKey, KeyID: google.id, Algorithm: string(jose.RS256), Use: "sig"}}})
	if err != nil {
		t.Fatal(err)
	}
	padded := func(n int) []byte {
		return append(append([]byte(`{"pad":"`), strings.Repeat("x", n)...), append([]byte(`",`), set[1:]...)...)
	}
	// Valid JSON with the key in it, padded past 1 MiB.
	srv.mu.Lock()
	srv.body = padded(1 << 20)
	srv.mu.Unlock()
	p := srv.googleProvider(t, clock, "/keys")
	if err := verify(p, google.sign(t, google.id, idClaims(clock))); !errors.Is(err, social.ErrInvalidToken) {
		t.Fatalf("VerifyIDToken(valid) with a key set over 1 MiB = %v, want ErrInvalidToken", err)
	}

	// Under the limit, the same document is read.
	srv.mu.Lock()
	srv.body = padded(1 << 19)
	srv.mu.Unlock()
	clock.Advance(refetch)
	if err := verify(p, google.sign(t, google.id, idClaims(clock))); err != nil {
		t.Fatalf("VerifyIDToken(valid) with a key set of 512 KiB = %v", err)
	}
}

func TestConcurrentForgedTokens(t *testing.T) {
	google := newSigningKey(t, "google-1")
	clock := newClock()
	valid := google.sign(t, google.id, idClaims(clock))
	toks := forged(t, clock, google.id, 10)

	run := func(t *testing.T, p *social.Provider) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, 64*len(toks))
		for range 64 {
			wg.Go(func() {
				for _, tok := range toks {
					if err := verify(p, tok); !errors.Is(err, social.ErrInvalidToken) {
						errs <- errors.New("forged token: " + errString(err))
					}
				}
			})
			wg.Go(func() {
				// Including a valid token racing the first fetch: one that
				// read the empty cache just before the fetch stored the keys.
				if err := verify(p, valid); err != nil {
					errs <- errors.New("valid token: " + err.Error())
				}
			})
		}
		wg.Go(func() {
			// The clock moves while tokens are verified.
			for range 3 {
				clock.Advance(refetch)
			}
		})
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}

	t.Run("cold start", func(t *testing.T) {
		srv := newKeysServer(t, google)
		p := srv.googleProvider(t, clock, "/keys")
		run(t, p)
		// One fetch at the start, and at most one after each of the 3 steps.
		if got := srv.hits.Load(); got < 1 || got > 4 {
			t.Fatalf("the provider's keys were fetched %d times for %d tokens, want 1 to 4", got, 64*(len(toks)+1))
		}
	})
	t.Run("warm", func(t *testing.T) {
		srv := newKeysServer(t, google)
		p := srv.googleProvider(t, clock, "/keys")
		if err := verify(p, valid); err != nil {
			t.Fatal(err)
		}
		run(t, p)
		if got := srv.hits.Load(); got < 1 || got > 4 {
			t.Fatalf("the provider's keys were fetched %d times for %d tokens, want 1 to 4", got, 64*(len(toks)+1))
		}
	})
}

func errString(err error) string {
	if err == nil {
		return "accepted"
	}
	return err.Error()
}
