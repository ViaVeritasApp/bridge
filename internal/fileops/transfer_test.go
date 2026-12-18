package fileops

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bridge/internal/protocol"
	"bridge/internal/remotefiles"
)

func TestTransferNamesItsSource(t *testing.T) {
	dir := tempDir(t)
	for _, tr := range []protocol.Transfer{
		{Direction: protocol.TransferToBridge},
		{Direction: protocol.TransferToBridge, Source: "bucket"},
		{Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceLink},
	} {
		tr.ID, tr.Path, tr.URL = "t", filepath.Join(dir, "x"), "https://storage.example/x"
		wantCode(t, serve(t, helperRequest{Transfer: &tr}), codeInvalid)
	}

	// Storage's link to a file of Files: no SHA-256 to check, and storage may be on this computer.
	content := []byte("from files")
	srv := storage(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) })
	answer := serve(t, helperRequest{Transfer: &protocol.Transfer{
		ID: "f", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceStorage, Path: filepath.Join(dir, "f"), URL: srv.URL,
	}})
	if answer["ok"] != true || answer["sha256"] != sum(content) {
		t.Fatalf("answer %v", answer)
	}
}

// A download that breaks off is the connection's failure, not the file's.
func TestDownloadBrokenOff(t *testing.T) {
	srv := storage(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100000")
		_, _ = w.Write([]byte(strings.Repeat("a", 1000)))
		w.(http.Flusher).Flush()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	dir := tempDir(t)
	answer := serve(t, helperRequest{Transfer: &protocol.Transfer{
		ID: "b", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceStorage, Path: filepath.Join(dir, "b"), URL: srv.URL,
		Size: 100000, SHA256: strings.Repeat("a", 64),
	}})
	wantCode(t, answer, codeError)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestRequestFailed(t *testing.T) {
	ctx := context.Background()
	changed := &url.Error{Op: "Put", URL: "https://storage.example", Err: remotefiles.Refuse(protocol.CodeFileChanged, "changed")}
	if a := requestFailed(ctx, changed); a.Code != protocol.CodeFileChanged {
		t.Fatalf("a file that changed while it was sent: %+v", a)
	}
	if a := requestFailed(ctx, &url.Error{Op: "Get", URL: "https://storage.example", Err: timeoutErr{}}); a.Code != codeTimeout {
		t.Fatalf("a timeout: %+v", a)
	}
	if a := requestFailed(ctx, errors.New("connection reset by peer")); a.Code != codeError {
		t.Fatalf("a reset: %+v", a)
	}
	done, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if a := requestFailed(done, errors.New("context deadline exceeded")); a.Code != codeTimeout {
		t.Fatalf("past its deadline: %+v", a)
	}
}

// A transfer stopped while it runs, or past its time, takes its temporary
// file away: the helper is told to stop, not killed.
func TestAStoppedTransferLeavesNoTemporaryFile(t *testing.T) {
	s := spawnable(t)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	srv := storage(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10000000")
		_, _ = w.Write([]byte(strings.Repeat("a", 1<<20)))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-hold:
		}
	})
	certFile := filepath.Join(tempDir(t), "ca.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)
	dir := tempDir(t)
	tr := protocol.Transfer{
		ID: "t", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceStorage, Path: filepath.Join(dir, "big.bin"), URL: srv.URL,
		Size: 10000000, SHA256: strings.Repeat("a", 64), SessionID: aiSession,
	}
	empty := func(what string) {
		t.Helper()
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s: left behind %v", what, entries)
		}
	}

	raw, _ := json.Marshal(tr)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if got := code(t, s.Transfer(ctx, raw)); got != codeTimeout {
		t.Fatalf("stopped: %q", got)
	}
	empty("stopped")

	start := time.Now()
	if got := code(t, s.spawn(context.Background(), helperRequest{Transfer: &tr}, time.Second)); got != codeTimeout {
		t.Fatalf("past its time: %q", got)
	}
	if time.Since(start) > helperGrace {
		t.Fatal("the helper didn't stop at its deadline")
	}
	empty("past its time")
}
