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
	if len(reason) > maxReasonBytes+len("…") || !utf8.ValidString(reason) || !strings.HasSuffix(reason, "…") {
		t.Errorf("reason is %d bytes (valid UTF-8: %v): %q; want at most %d bytes, cut and marked", len(reason), utf8.ValidString(reason), reason, maxReasonBytes)
	}
	if short := invalid(errors.New("oidc: token is expired")); !strings.HasSuffix(short.Error(), ": oidc: token is expired") {
		t.Errorf("invalid() = %q; want a short reason kept whole", short)
	}
}
