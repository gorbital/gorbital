package opshttp_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gorbital.dev/gorbital"
)

// syncBuffer is a bytes.Buffer that the app's goroutines can log to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestOpsStorageErrorReachesTheAppLog checks OPS-3 through the module's
// wiring rather than the service alone: when the store fails its check,
// GET /ops/storage answers the fixed description, and the driver's error,
// here a path on the server, is in the log of the app's own logger. A
// wiring that dropped the logger would pass the service test and fail
// this one.
func TestOpsStorageErrorReachesTheAppLog(t *testing.T) {
	dir := t.TempDir()
	var log syncBuffer
	logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))
	a := newTestApp(t, testAppOptions{
		Env:      map[string]string{"DEV_CONSOLE_TOKEN": devToken, "STORAGE_LOCAL_DIR": dir},
		Gorbital: []gorbital.Option{gorbital.WithLogger(logger)},
	})
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	if err := os.RemoveAll(filepath.Join(dir, "objects")); err != nil {
		t.Fatal(err)
	}

	code, body := devDo(t, srv.URL, http.MethodGet, "/ops/storage", "")
	var st struct{ Status, Error string }
	if err := json.Unmarshal([]byte(body), &st); code != http.StatusOK || err != nil {
		t.Fatalf("GET /ops/storage = %d %s", code, body)
	}
	// endpoint names the directory by design; error must not repeat the
	// driver's words.
	if st.Status != "error" || !strings.HasPrefix(st.Error, "the store didn't answer its check") || strings.Contains(st.Error, dir) {
		t.Errorf("GET /ops/storage status, error = %q, %q; want error and the fixed description", st.Status, st.Error)
	}
	if got := log.String(); !strings.Contains(got, "storage check failed") || !strings.Contains(got, dir) {
		t.Errorf("app log = %q; want the driver's error naming %s", got, dir)
	}
}
