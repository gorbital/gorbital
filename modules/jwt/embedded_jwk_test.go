package jwt

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
)

// TestVerifyEmbeddedJWK: a token that carries its own key in a "jwk" header
// is refused, and the header key is never what verifies it.
//
// go-jose up to v4.1.5 parsed such a header in ParseSigned, before any
// signature check, and validated private RSA parameters at a cost cubic in
// the modulus size: an 11 KB token with a 16384-bit junk key cost about half
// a second of CPU to refuse (GHSA-mgcc-cww5-fp2q). Later releases refuse
// private parameters and moduli over 4096 bits while parsing the header. The
// reasons below are v4.1.9's wording, so this test fails if modules/jwt's
// go.mod falls back to a vulnerable version, and needs its reasons checked
// when go-jose is upgraded.
func TestVerifyEmbeddedJWK(t *testing.T) {
	testKeys()
	c := newClock()
	now := c.Now()
	p := newIDP(t, publicJWK(rsaKey, "rsa-1", "RS256"))
	a := newAuthenticator(t, p, c, Config{Algorithms: []string{"RS256"}})

	payload := func() string {
		b, err := json.Marshal(claims(now))
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}()
	withHeaderJWK := func(jwk map[string]string) string {
		h, err := json.Marshal(map[string]any{"alg": "RS256", "kid": "rsa-1", "jwk": jwk})
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(h) + "." + payload + "." + base64.RawURLEncoding.EncodeToString([]byte("sig"))
	}
	junk := func(bits int) string {
		n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), uint(bits)))
		if err != nil {
			t.Fatal(err)
		}
		n.SetBit(n, bits-1, 1).SetBit(n, 0, 1) // full length and odd
		return base64.RawURLEncoding.EncodeToString(n.Bytes())
	}
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(65537).Bytes())

	// The attack in the advisory: private parameters the parser validates.
	privateKey := withHeaderJWK(map[string]string{
		"kty": "RSA", "n": junk(16384), "e": e, "d": junk(16384), "p": junk(8192), "q": junk(8192),
	})
	// A public key too large to have come from any provider.
	oversized := withHeaderJWK(map[string]string{"kty": "RSA", "n": junk(16384), "e": e})
	// A well-formed token signed by the attacker's own key, with that key's
	// public half embedded under the provider's kid: Verify must check it
	// against the provider's key, never the embedded one.
	selfSigned := func() string {
		opts := (&jose.SignerOptions{EmbedJWK: true}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), "rsa-1")
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: rsaKey2}, opts)
		if err != nil {
			t.Fatal(err)
		}
		token, err := josejwt.Signed(signer).Claims(claims(now)).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}()

	// The positive control: the provider's own token with the provider's
	// public key embedded verifies, so the refusal above is the signature
	// check against the provider's key, not the header being refused.
	embeddedByProvider := func() string {
		opts := (&jose.SignerOptions{EmbedJWK: true}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), "rsa-1")
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: rsaKey}, opts)
		if err != nil {
			t.Fatal(err)
		}
		token, err := josejwt.Signed(signer).Claims(claims(now)).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}()
	if _, err := a.Verify(context.Background(), embeddedByProvider); err != nil {
		t.Fatalf("Verify(the provider's token with its key embedded) = %v; want valid", err)
	}
	// An "alg" the sender made 11 KB long: go-jose quotes it in its error.
	longAlg := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + strings.Repeat("A", 11<<10) + `"}`))
		return h + "." + payload + ".c2ln"
	}()
	// An unknown kid the sender made 11 KB long: the refusal quotes it, and
	// the middleware logs the refusal.
	longKID := sign(t, rsaKey, strings.Repeat("k", 11<<10), jose.RS256, claims(now))

	for _, tt := range []struct {
		name, token, reason string
	}{
		{"private RSA parameters in the jwk header", privateKey, "private parameters"},
		{"16384-bit modulus in the jwk header", oversized, "unsupported key type"},
		{"signed by the key in its own jwk header", selfSigned, "error in cryptographic primitive"},
		{"an 11 KB kid", longKID, "no key"},
		{"an 11 KB alg", longAlg, "unexpected signature algorithm"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if len(tt.token) > MaxTokenBytes {
				t.Fatalf("token is %d bytes; the case must fit under MaxTokenBytes (%d) to reach the parser", len(tt.token), MaxTokenBytes)
			}
			_, err := a.Verify(context.Background(), tt.token)
			if tt.reason == "unexpected signature algorithm" {
				var unexpected *jose.ErrUnexpectedSignatureAlgorithm
				if !errors.As(err, &unexpected) {
					t.Errorf("Verify() error = %v; want it to still wrap go-jose's error", err)
				}
			}
			if !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("Verify() error = %v, want ErrInvalidToken with %q", err, tt.reason)
			}
			// The reason reaches the middleware's debug log: it must not
			// echo the attacker's key material.
			if len(err.Error()) > 200 {
				t.Errorf("Verify() error is %d bytes; want a short reason, not the header's contents", len(err.Error()))
			}
		})
	}
}
