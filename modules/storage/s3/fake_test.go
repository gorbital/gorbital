package s3_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"gorbital.dev/config"
	"gorbital.dev/modules/storage"
	"gorbital.dev/modules/storage/s3"
)

const (
	fakeBucket    = "media"
	fakeAccessKey = "FAKEACCESSKEY"
	fakeSecret    = "fake-secret-key-0123456789abcdefghijkl"
	listed        = storage.MaxListLimit + 500 // more than a page may hold

	// The fake refuses every request signed with these access keys, as S3
	// refuses a key it doesn't know and a request signed with the wrong
	// secret.
	unknownAccessKey = "UNKNOWNACCESSKEY"
	wrongSecretKey   = "WRONGSECRETKEY"
)

// fakeS3 answers the few S3 requests these tests make, in memory, and
// records every request it receives. It only answers 2xx and 4xx: the
// client retries 5xx, which would slow the tests down.
type fakeS3 struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	f.mu.Unlock()

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s from the service</Message><BucketName>%s</BucketName><Key>%s</Key><RequestId>REQ1</RequestId></Error>`, code, code, bucket, key)
		}
	}
	switch credential(r) {
	case unknownAccessKey:
		fail(http.StatusForbidden, "InvalidAccessKeyId")
		return
	case wrongSecretKey:
		fail(http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	switch {
	case bucket != fakeBucket:
		fail(http.StatusNotFound, "NoSuchBucket")
	case key == "" && r.URL.Query().Get("list-type") == "2":
		w.Header().Set("Content-Type", "application/xml")
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>%s</Name><KeyCount>%d</KeyCount><MaxKeys>%d</MaxKeys><IsTruncated>false</IsTruncated>`, fakeBucket, listed, listed)
		for i := range listed {
			fmt.Fprintf(&b, `<Contents><Key>k/%05d.txt</Key><Size>1</Size><ETag>"e"</ETag><LastModified>2026-11-28T00:00:00.000Z</LastModified></Contents>`, i)
		}
		b.WriteString(`</ListBucketResult>`)
		_, _ = w.Write([]byte(b.String()))
	case key == "":
		w.WriteHeader(http.StatusOK) // the bucket exists
	case strings.HasPrefix(key, "gone"):
		fail(http.StatusNotFound, "NoSuchVersion") // a 404 under a code the driver doesn't list
	case strings.HasPrefix(key, "denied"):
		fail(http.StatusForbidden, "AccessDenied")
	default:
		fail(http.StatusNotFound, "NoSuchKey")
	}
}

// credential returns the access key a request is signed with.
func credential(r *http.Request) string {
	_, cred, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	key, _, _ := strings.Cut(cred, "/")
	return key
}

func (f *fakeS3) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func (f *fakeS3) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

func newFakeStore(t *testing.T, bucket string) (*s3.Store, *fakeS3) {
	t.Helper()
	return newFakeStoreWithKey(t, bucket, fakeAccessKey)
}

// newFakeStoreWithKey is newFakeStore signing with accessKey.
func newFakeStoreWithKey(t *testing.T, bucket, accessKey string) (*s3.Store, *fakeS3) {
	t.Helper()
	fake := &fakeS3{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s, err := s3.New(s3.Config{Driver: "minio", Endpoint: strings.TrimPrefix(srv.URL, "http://"), Region: "us-east-1", Bucket: bucket,
		AccessKey: accessKey, SecretKey: config.NewSecret(fakeSecret), PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

// TestInvalidKeysNeverReachTheService sends keys that could name another
// object or escape a prefix (traversal segments, a leading slash, control
// characters) through every operation, and checks each is refused with
// storage.ErrInvalidKey before any request is made.
func TestInvalidKeysNeverReachTheService(t *testing.T) {
	s, fake := newFakeStore(t, fakeBucket)
	ctx := context.Background()
	for _, key := range []string{"", "../etc/passwd", "a/../../b", "/abs", "a//b", "./a", "a/.", "a\x00b", "a\nb", "a\x7fb", strings.Repeat("k", storage.MaxKeyLength+1), "\xff"} {
		ops := map[string]func() error{
			"Put": func() error {
				_, err := s.Put(ctx, key, strings.NewReader("x"), 1, storage.PutOptions{})
				return err
			},
			"Stat": func() error { _, err := s.Stat(ctx, key); return err },
			"Get": func() error {
				r, _, err := s.Get(ctx, key)
				if r != nil {
					_ = r.Close()
				}
				return err
			},
			"Delete":      func() error { return s.Delete(ctx, key) },
			"Copy from":   func() error { _, err := s.Copy(ctx, key, "ok.txt"); return err },
			"Copy to":     func() error { _, err := s.Copy(ctx, "ok.txt", key); return err },
			"SignedURL":   func() error { _, err := s.SignedURL(ctx, key, http.MethodGet, time.Minute); return err },
			"List (key/)": func() error { _, err := s.List(ctx, storage.ListOptions{Prefix: key + "/"}); return err },
			"List (key)":  func() error { _, err := s.List(ctx, storage.ListOptions{Prefix: key}); return err },
		}
		for name, op := range ops {
			if key == "" && strings.HasPrefix(name, "List (key)") {
				continue // an empty prefix lists everything
			}
			fake.reset()
			if err := op(); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("%s(%q) = %v, want ErrInvalidKey", name, key, err)
			}
			if got := fake.seen(); len(got) != 0 {
				t.Errorf("%s(%q) sent %d requests, first %s %s", name, key, len(got), got[0].Method, got[0].URL)
			}
		}
	}
}

// TestListIsBoundedWhenTheServiceSendsMore asks for more than MaxListLimit
// from a service that returns more than it was asked for: the request asks
// for at most a page and one more, and the page holds MaxListLimit objects
// with a cursor to the next.
func TestListIsBoundedWhenTheServiceSendsMore(t *testing.T) {
	s, fake := newFakeStore(t, fakeBucket)
	page, err := s.List(context.Background(), storage.ListOptions{Prefix: "k/", Recursive: true, Limit: 10 * storage.MaxListLimit})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Objects) != storage.MaxListLimit {
		t.Errorf("page holds %d objects, want %d", len(page.Objects), storage.MaxListLimit)
	}
	if want := fmt.Sprintf("k/%05d.txt", storage.MaxListLimit-1); page.NextCursor != want {
		t.Errorf("NextCursor = %q, want %q", page.NextCursor, want)
	}
	for _, r := range fake.seen() {
		if mk := r.URL.Query().Get("max-keys"); mk != fmt.Sprint(storage.MaxListLimit+1) {
			t.Errorf("%s %s asked for max-keys %q, want %d", r.Method, r.URL, mk, storage.MaxListLimit+1)
		}
	}
}

// TestServiceErrorsMapToTheStorageErrors checks the service's refusals
// become the package's errors, so callers and the ops status can classify
// them without the driver's types, and that the secret key appears in none.
func TestServiceErrorsMapToTheStorageErrors(t *testing.T) {
	ctx := context.Background()
	s, _ := newFakeStore(t, fakeBucket)
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"stat a missing object", func() error { _, err := s.Stat(ctx, "missing.txt"); return err }(), storage.ErrNotFound},
		{"get a missing object", func() error {
			r, _, err := s.Get(ctx, "missing.txt")
			if r != nil {
				_ = r.Close()
			}
			return err
		}(), storage.ErrNotFound},
		{"stat a forbidden object", func() error { _, err := s.Stat(ctx, "denied.txt"); return err }(), storage.ErrUnavailable},
		{"copy a missing object", func() error { _, err := s.Copy(ctx, "missing.txt", "copy.txt"); return err }(), storage.ErrNotFound},
		{"a 404 under another code", func() error { _, err := s.Copy(ctx, "missing.txt", "gone.txt"); return err }(), storage.ErrNotFound},
		{"ping a missing bucket", func() error { m, _ := newFakeStore(t, "missing-bucket"); return m.Ping(ctx) }(), storage.ErrUnavailable},
		{"put into a missing bucket", func() error {
			m, _ := newFakeStore(t, "missing-bucket")
			_, err := m.Put(ctx, "a.txt", strings.NewReader("x"), 1, storage.PutOptions{})
			return err
		}(), storage.ErrUnavailable},
		{"delete a forbidden object", s.Delete(ctx, "denied.txt"), storage.ErrUnavailable},
	}
	for _, tt := range tests {
		if !errors.Is(tt.err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, tt.err, tt.want)
		}
		if tt.err != nil && strings.Contains(tt.err.Error(), fakeSecret) {
			t.Errorf("%s: the error carries the secret key: %v", tt.name, tt.err)
		}
	}
	if err := s.Ping(ctx); err != nil {
		t.Errorf("ping an existing bucket: %v", err)
	}
	if err := s.Delete(ctx, "missing.txt"); err != nil {
		t.Errorf("delete a missing object: %v, want nil", err)
	}
}

// TestSignedURLRefusesOtherMethodsAndBoundsExpiry: only GET and PUT can be
// signed, an expiry beyond MaxSignedURLExpiry is cut to it, and the URL
// carries the access key, never the secret.
func TestSignedURLRefusesOtherMethodsAndBoundsExpiry(t *testing.T) {
	s, fake := newFakeStore(t, fakeBucket)
	ctx := context.Background()
	for _, method := range []string{http.MethodDelete, http.MethodPost, "get", ""} {
		if u, err := s.SignedURL(ctx, "a.txt", method, time.Minute); err == nil {
			t.Errorf("SignedURL(%q) = %s, want an error", method, u)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		raw, err := s.SignedURL(ctx, "a.txt", method, 30*24*time.Hour)
		if err != nil {
			t.Fatalf("SignedURL(%s) error = %v", method, err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := u.Query().Get("X-Amz-Expires"), fmt.Sprint(int(storage.MaxSignedURLExpiry.Seconds())); got != want {
			t.Errorf("SignedURL(%s) X-Amz-Expires = %s, want %s", method, got, want)
		}
		if strings.Contains(raw, fakeSecret) || strings.Contains(raw, url.QueryEscape(fakeSecret)) {
			t.Errorf("SignedURL(%s) carries the secret key", method)
		}
	}
	if got := fake.seen(); len(got) != 0 {
		t.Errorf("signing sent %d requests, want none", len(got))
	}
}

// TestRefusedCredentialsAreUnavailable checks that a store whose access key
// the service doesn't know (InvalidAccessKeyId), or whose secret key is
// wrong (SignatureDoesNotMatch), reports storage.ErrUnavailable, as a
// missing bucket does, not an unclassified driver error, and that the
// secret key appears in none of the errors. These are the operations whose
// error carries the service's code: Stat and Ping send HEAD, whose answer
// has no body, and Get's error comes back as minio reads the status, so
// for them the code is never seen.
func TestRefusedCredentialsAreUnavailable(t *testing.T) {
	ctx := context.Background()
	for code, accessKey := range map[string]string{"InvalidAccessKeyId": unknownAccessKey, "SignatureDoesNotMatch": wrongSecretKey} {
		s, fake := newFakeStoreWithKey(t, fakeBucket, accessKey)
		for name, op := range map[string]func() error{
			"Put": func() error {
				_, err := s.Put(ctx, "a.txt", strings.NewReader("x"), 1, storage.PutOptions{})
				return err
			},
			"Delete": func() error { return s.Delete(ctx, "a.txt") },
			"Copy":   func() error { _, err := s.Copy(ctx, "a.txt", "b.txt"); return err },
			"List":   func() error { _, err := s.List(ctx, storage.ListOptions{Prefix: "k/"}); return err },
		} {
			fake.reset()
			err := op()
			if !errors.Is(err, storage.ErrUnavailable) {
				t.Errorf("%s: %s = %v, want ErrUnavailable", code, name, err)
			}
			if err != nil && strings.Contains(err.Error(), fakeSecret) {
				t.Errorf("%s: %s: the error carries the secret key: %v", code, name, err)
			}
			if len(fake.seen()) == 0 {
				t.Errorf("%s: %s made no request, so the service's refusal wasn't tested", code, name)
			}
		}
	}
}
