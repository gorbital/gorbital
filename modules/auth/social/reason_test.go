package social

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestInvalidKeepsTheReasonShort: a verifier error that quotes the token,
// as go-jose's did with a token's embedded key, adds at most maxReasonBytes
// to the refusal that sign-in logs, cut on a rune boundary.
func TestInvalidKeepsTheReasonShort(t *testing.T) {
	quoted := errors.New("failed to unmarshal JWK: " + strings.Repeat("é", 5000))
	err := invalid(quoted)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("invalid() = %v, want ErrInvalidToken", err)
	}
	reason := strings.TrimPrefix(err.Error(), ErrInvalidToken.Error()+": ")
	if len(reason) > maxReasonBytes+len("…") || !utf8.ValidString(reason) || !strings.HasSuffix(reason, "…") ||
		!strings.HasPrefix(quoted.Error(), strings.TrimSuffix(reason, "…")) || len(reason) < maxReasonBytes-utf8.UTFMax {
		t.Errorf("reason is %d bytes (valid UTF-8: %v): %q; want at most %d bytes, cut and marked", len(reason), utf8.ValidString(reason), reason, maxReasonBytes)
	}
	if short := invalid(errors.New("oidc: token is expired")); !strings.HasSuffix(short.Error(), ": oidc: token is expired") {
		t.Errorf("invalid() = %q; want a short reason kept whole", short)
	}
}

// TestCompactTokenRefusesWhatProvidersDontSend: an ID token or Apple
// notification over maxTokenBytes, or in the JWS JSON form, is refused
// before the verifier parses it. The JSON form carries unprotected headers
// and up to 32 signatures, each more input to parse without a signature
// check, and Apple's endpoint limited its payload in characters, so a
// multi-byte payload reached the verifier at four times the limit.
func TestCompactTokenRefusesWhatProvidersDontSend(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		ok        bool
	}{
		{"compact", "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln", true},
		{"at the limit", strings.Repeat("a", maxTokenBytes-2) + "..", true},
		{"one byte over", strings.Repeat("a", maxTokenBytes-1) + "..", false},
		{"under the limit in characters, over it in bytes", strings.Repeat("é", maxTokenBytes/2) + "..", false},
		{"JSON serialization", `{"payload":"e30","signatures":[{"protected":"e30","signature":"c2ln"}]}`, false},
		{"JSON with leading space", ` {"payload":"a.b.c"}`, false},
		{"two parts", "a.b", false},
		{"JWE shape", "a.b.c.d.e", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := compactToken(tt.raw)
			if tt.ok != (err == nil) || err != nil && !errors.Is(err, ErrInvalidToken) {
				t.Errorf("compactToken() = %v; want accepted: %v", err, tt.ok)
			}
		})
	}
}
