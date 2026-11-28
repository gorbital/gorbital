package social

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// scriptedKeySet answers VerifySignature from a list, one answer per call.
type scriptedKeySet struct {
	answers []error
	calls   int
}

func (s *scriptedKeySet) VerifySignature(context.Context, string) ([]byte, error) {
	err := s.answers[min(s.calls, len(s.answers)-1)]
	s.calls++
	if err != nil {
		return nil, err
	}
	return []byte("payload"), nil
}

// errThrottledLikeGoOIDC is errKeysThrottled as go-oidc returns it: from the
// transport, through net/http's *url.Error and go-oidc's two %w wraps.
var errThrottledLikeGoOIDC = fmt.Errorf("fetching keys %w",
	fmt.Errorf("oidc: get keys failed %w", &url.Error{Op: "Get", URL: "https://example.com/keys", Err: errKeysThrottled}))

// The race the retry is for, made deterministic: the token read the cache
// before a fetch stored the key that verifies it, and its own fetch was
// refused. The second attempt finds the key.
func TestThrottledVerificationIsRetriedOnce(t *testing.T) {
	other := errors.New("failed to verify id token signature")
	tests := []struct {
		name      string
		answers   []error
		wantErr   error
		wantCalls int
	}{
		{"verified first", []error{nil}, nil, 1},
		{"throttled, then cached", []error{errThrottledLikeGoOIDC, nil}, nil, 2},
		{"throttled twice", []error{errThrottledLikeGoOIDC, errThrottledLikeGoOIDC, nil}, errKeysThrottled, 2},
		{"another refusal", []error{other, nil}, other, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := &scriptedKeySet{answers: tt.answers}
			payload, err := (&keySet{remote: remote}).VerifySignature(context.Background(), "token")
			switch {
			case tt.wantErr == nil && (err != nil || string(payload) != "payload"):
				t.Errorf("VerifySignature() = %q, %v; want the payload", payload, err)
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Errorf("VerifySignature() error = %v, want %v", err, tt.wantErr)
			}
			if remote.calls != tt.wantCalls {
				t.Errorf("go-oidc's key set was asked %d times, want %d", remote.calls, tt.wantCalls)
			}
		})
	}
}

// The retry only works while go-oidc keeps the transport's error in its
// chain; this fails if an upgrade starts flattening it.
func TestThrottledErrorReachesTheKeySet(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}}})
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	keys := newKeySet(srv.URL, &http.Client{Timeout: 10 * time.Second}, func() time.Time { return now })

	sign := func(k *rsa.PrivateKey, kid string) string {
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: k, KeyID: kid}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		jws, err := signer.Sign([]byte(`{"sub":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		tok, err := jws.CompactSerialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	if _, err := keys.remote.VerifySignature(context.Background(), sign(key, "k1")); err != nil {
		t.Fatalf("VerifySignature(valid) = %v", err)
	}
	_, err = keys.remote.VerifySignature(context.Background(), sign(key, "unknown"))
	if !errors.Is(err, errKeysThrottled) {
		t.Fatalf("go-oidc's error for a refused fetch = %v, want one wrapping errKeysThrottled", err)
	}
}
