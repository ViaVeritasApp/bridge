package watch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/httpx"
)

// A 429 is no failed sync: ScanOnce says how long ViaVeritas asked to wait, and
// keeps index.txt as it was, so the same changes go again once it may.
func TestScanOnceWaitsWhenRateLimited(t *testing.T) {
	setupConfigDir(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.pdf"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root}}}

	var limited atomic.Bool
	limited.Store(true)
	var mu sync.Mutex
	var modes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body syncBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		modes = append(modes, body.Mode)
		mu.Unlock()
		if limited.Load() {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"status_code":429,"message":"Too many requests","message_code":"general.too-many-requests"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	err := ScanOnce(context.Background(), cfg, srv.Client(), srv.URL)
	var rl *httpx.RateLimited
	if !errors.As(err, &rl) {
		t.Fatalf("ScanOnce = %v, want *httpx.RateLimited", err)
	}
	if rl.Wait != 7*time.Second {
		t.Errorf("Wait = %s, want 7s", rl.Wait)
	}

	limited.Store(false)
	if err := ScanOnce(context.Background(), cfg, srv.Client(), srv.URL); err != nil {
		t.Fatalf("second ScanOnce: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(modes) != 2 || modes[0] != "full" || modes[1] != "full" {
		t.Errorf("modes = %v, want the full sync sent again after the 429", modes)
	}
}

func TestPostSyncRejectionIsNotRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"bad"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	_, err := postSync(context.Background(), srv.Client(), srv.URL, httpx.Auth{}, syncBody{Mode: "incremental"})
	var rl *httpx.RateLimited
	if err == nil || errors.As(err, &rl) {
		t.Fatalf("postSync = %v, want a plain rejection", err)
	}
}
