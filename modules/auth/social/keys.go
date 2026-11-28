package social

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	// minKeysRefetch is the least time between two fetches of a provider's
	// signing keys. go-oidc's key set fetches them again whenever no cached
	// key verifies a token, so without it every forged token sent to sign-in
	// or to Apple's notification endpoint would make one request to Google
	// or Apple. It is the same interval as modules/jwt's.
	minKeysRefetch = 30 * time.Second
	// maxKeysBytes bounds a provider's key set document, as modules/jwt does.
	maxKeysBytes = 1 << 20
)

// errKeysThrottled refuses a fetch of the keys within minKeysRefetch of the
// last one. The key set keeps its cached keys and refuses only the token
// none of them verifies.
var errKeysThrottled = fmt.Errorf("social: keys were fetched less than %s ago", minKeysRefetch)

// keySet is a provider's key set: go-oidc's, which caches the keys and
// verifies with them, fetching through a transport that allows one fetch
// every minKeysRefetch and reads at most maxKeysBytes.
type keySet struct {
	// remote is go-oidc's *oidc.RemoteKeySet; tests replace it.
	remote oidc.KeySet
}

// newKeySet returns the key set at keysURL, fetched with a copy of client.
// The interval is measured with now.
func newKeySet(keysURL string, client *http.Client, now func() time.Time) *keySet {
	keysClient := *client // the app's timeout and redirect policy still apply
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	keysClient.Transport = &keysTransport{base: base, now: now}
	return &keySet{remote: oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), &keysClient), keysURL)}
}

// VerifySignature implements oidc.KeySet. go-oidc reads its cache, then
// fetches when no cached key verifies the token; a token that read the cache
// just before a fetch stored new keys, and asked for a fetch just after,
// would be refused by the throttle with keys that verify it now cached. A
// refused fetch means none is running, so the cache holds the last fetch's
// keys: verify once more against them. The second attempt usually makes no
// request, since the throttle refuses it too; if the interval ends between
// the two attempts, it makes the one fetch the next interval allows.
//
// That a refused fetch finds the cache filled relies on go-oidc storing the
// fetched keys and clearing its in-flight fetch under one lock
// (RemoteKeySet.keysFromRemote, oidc/jwks.go lines 217-225 in v3.21.0), and
// the retry on go-oidc wrapping the transport's error with %w. Check both
// when upgrading go-oidc; TestThrottledErrorReachesTheKeySet covers the
// second.
func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := k.remote.VerifySignature(ctx, jwt)
	if errors.Is(err, errKeysThrottled) {
		return k.remote.VerifySignature(ctx, jwt)
	}
	return payload, err
}

// keysTransport rate limits the requests for one provider's keys.
type keysTransport struct {
	base http.RoundTripper
	now  func() time.Time

	mu sync.Mutex
	// last is when the last fetch started, whether it succeeded or not: an
	// unreachable provider must not make every token a new request.
	last time.Time
}

func (t *keysTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A redirect is part of the fetch it answers, which was already allowed.
	if req.Response == nil && !t.allow() {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errKeysThrottled
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxKeysBytes)
	return resp, nil
}

// allow reports whether a fetch may start now, and records it if so. A
// clock that went back allows one, rather than none until it catches up.
func (t *keysTransport) allow() bool {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if since := now.Sub(t.last); !t.last.IsZero() && since >= 0 && since < minKeysRefetch {
		return false
	}
	t.last = now
	return true
}
