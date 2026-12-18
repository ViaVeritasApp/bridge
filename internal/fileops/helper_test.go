package fileops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"bridge/internal/protocol"
)

// serve runs the helper in-process on req, answering what it wrote.
func serve(t *testing.T, req any) map[string]any {
	t.Helper()
	in, _ := json.Marshal(req)
	var out bytes.Buffer
	_ = ServeHelper(context.Background(), bytes.NewReader(in), &out)
	if !bytes.HasSuffix(out.Bytes(), []byte("\n")) || bytes.Count(out.Bytes(), []byte("\n")) != 1 {
		t.Fatalf("the answer isn't one line: %q", out.String())
	}
	var answer map[string]any
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("unreadable answer %q: %v", out.String(), err)
	}
	return answer
}

func wantCode(t *testing.T, answer map[string]any, code string) {
	t.Helper()
	if answer["ok"] != false || answer["code"] != code {
		t.Fatalf("answer %v, want a refusal %q", answer, code)
	}
}

func TestHelperAnswersOneLine(t *testing.T) {
	var out bytes.Buffer
	if err := ServeHelper(context.Background(), strings.NewReader("{not json"), &out); err == nil {
		t.Fatal("an unreadable request is an error")
	}
	var answer map[string]any
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil || answer["code"] != codeInvalid {
		t.Fatalf("answer %q", out.String())
	}

	wantCode(t, serve(t, helperRequest{Op: protocol.FilePut, Args: json.RawMessage(`{}`)}), codeInvalid)
	wantCode(t, serve(t, helperRequest{Op: "rm", Args: json.RawMessage(`{}`)}), codeInvalid)
}

func TestHelperStat(t *testing.T) {
	path := filepath.Join(tempDir(t), "a.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(protocol.StatArgs{Path: path})
	answer := serve(t, helperRequest{Op: protocol.FileStat, Args: args})
	result, _ := answer["result"].(map[string]any)
	if answer["ok"] != true || result["type"] != string(protocol.TypeFile) || result["size"] != float64(6) {
		t.Fatalf("answer %v", answer)
	}
	missing, _ := json.Marshal(protocol.StatArgs{Path: path + ".gone"})
	wantCode(t, serve(t, helperRequest{Op: protocol.FileStat, Args: missing}), protocol.CodeFileNotFound)
}

// storage is an https server standing in for storage, trusted by the helper's client.
func storage(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	before := transport
	transport = func() *http.Transport {
		tr := srv.Client().Transport.(*http.Transport).Clone()
		tr.DisableCompression = true
		return tr
	}
	t.Cleanup(func() { transport = before })
	return srv
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestTransferRefusesHTTP(t *testing.T) {
	for _, dir := range []protocol.TransferDirection{protocol.TransferFromBridge, protocol.TransferToBridge} {
		answer := serve(t, helperRequest{Transfer: &protocol.Transfer{ID: "t", Direction: dir, Source: protocol.TransferSourceStorage, Path: "/tmp/x", URL: "http://example.com/x"}})
		wantCode(t, answer, codeInvalid)
	}
	wantCode(t, serve(t, helperRequest{Transfer: &protocol.Transfer{ID: "t", Direction: "sideways", Source: protocol.TransferSourceStorage, Path: "/tmp/x", URL: "https://example.com/x"}}), codeInvalid)
}

func TestUploadPutsTheFile(t *testing.T) {
	content := bytes.Repeat([]byte("bridge "), 5000)
	path := filepath.Join(tempDir(t), "up.bin")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	var got []byte
	var header http.Header
	srv := storage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		header = r.Header.Clone()
		got, _ = io.ReadAll(r.Body)
	})
	put := func(query string) map[string]any {
		return serve(t, helperRequest{Transfer: &protocol.Transfer{ID: "t", Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceStorage, Path: path, URL: srv.URL + "/up?" + query}})
	}

	answer := put("X-Amz-Signature=1")
	if answer["ok"] != true || answer["sha256"] != sum(content) || answer["size"] != float64(len(content)) {
		t.Fatalf("answer %v", answer)
	}
	if !bytes.Equal(got, content) || header.Get("Content-Length") != strconv.Itoa(len(content)) {
		t.Fatalf("storage got %d bytes, Content-Length %q", len(got), header.Get("Content-Length"))
	}
	if header.Get("Content-Type") != "application/octet-stream" || header.Get("Accept-Encoding") != "" || header.Get("X-Goog-Content-Length-Range") != "" {
		t.Fatalf("headers %v", header)
	}

	// GCS signs the length range when its link names it.
	if answer := put("X-Goog-SignedHeaders=content-type%3Bhost%3Bx-goog-content-length-range&X-Goog-Signature=1"); answer["ok"] != true {
		t.Fatalf("answer %v", answer)
	}
	if got := header.Get("X-Goog-Content-Length-Range"); got != "0,"+strconv.Itoa(len(content)) {
		t.Fatalf("x-goog-content-length-range %q", got)
	}
	if put("X-Goog-SignedHeaders=content-type%3Bhost&X-Goog-Signature=1"); header.Get("X-Goog-Content-Length-Range") != "" {
		t.Fatal("a length range the link didn't sign")
	}
}

func TestUploadExpired(t *testing.T) {
	path := filepath.Join(tempDir(t), "up.bin")
	_ = os.WriteFile(path, []byte("x"), 0o600)
	srv := storage(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	answer := serve(t, helperRequest{Transfer: &protocol.Transfer{ID: "t", Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceStorage, Path: path, URL: srv.URL}})
	wantCode(t, answer, protocol.CodeTransferExpired)
}

func TestDownload(t *testing.T) {
	content := []byte("what storage holds\n")
	srv := storage(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/expired":
			w.WriteHeader(http.StatusForbidden)
		case "/expired-400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<Error><Code>ExpiredToken</Code><Message>The provided token has expired.</Message></Error>"))
		case "/redirect":
			http.Redirect(w, r, "/file", http.StatusFound)
		case "/to-http":
			http.Redirect(w, r, "http://example.com/file", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/huge":
			w.Header().Set("Content-Length", strconv.Itoa(protocol.PutMaxBytes+1))
		default:
			_, _ = w.Write(content)
		}
	})
	before := public
	public = func(netip.Addr) bool { return true }
	t.Cleanup(func() { public = before })
	dir := tempDir(t)
	get := func(name, urlPath string, size int64, sha string) map[string]any {
		source := protocol.TransferSourceStorage
		if sha == "" {
			source = protocol.TransferSourceLink
		}
		return serve(t, helperRequest{Transfer: &protocol.Transfer{
			ID: name, Direction: protocol.TransferToBridge, Source: source, Path: filepath.Join(dir, name), URL: srv.URL + urlPath, Size: size, SHA256: sha,
		}})
	}

	answer := get("ok", "/file", int64(len(content)), sum(content))
	if answer["ok"] != true || answer["sha256"] != sum(content) || answer["created"] != true {
		t.Fatalf("answer %v", answer)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ok")); !bytes.Equal(b, content) {
		t.Fatalf("the file holds %q", b)
	}
	replaced := serve(t, helperRequest{Transfer: &protocol.Transfer{
		ID: "again", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceStorage, Path: filepath.Join(dir, "ok"), URL: srv.URL + "/file",
		Size: int64(len(content)), SHA256: sum(content), ExpectSHA256: sum(content),
	}})
	if replaced["ok"] != true || replaced["created"] != nil {
		t.Fatalf("replacing: %v", replaced)
	}

	wantCode(t, get("size", "/file", int64(len(content))+1, sum(content)), protocol.CodeTransferChecksum)
	wantCode(t, get("sha", "/file", int64(len(content)), sum([]byte("something else"))), protocol.CodeTransferChecksum)
	for _, name := range []string{"size", "sha"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s: a file that failed its check was put in place", name)
		}
	}
	wantCode(t, get("expired", "/expired", 3, sum([]byte("abc"))), protocol.CodeTransferExpired)
	wantCode(t, get("expired-400", "/expired-400", 3, sum([]byte("abc"))), protocol.CodeTransferExpired)
	// Storage's links are never redirected; a URL someone gave may be, to https.
	wantCode(t, get("stored-redirect", "/redirect", int64(len(content)), sum(content)), codeError)
	if answer := get("given-redirect", "/redirect", 0, ""); answer["ok"] != true {
		t.Fatalf("a given URL's redirect: %v", answer)
	}
	wantCode(t, get("to-http", "/to-http", 0, ""), codeInvalid)
	wantCode(t, get("loop", "/loop", 0, ""), codeError)
	wantCode(t, get("huge", "/huge", 0, ""), protocol.CodeFileTooLarge)
	wantCode(t, get("missing", "/expired", 0, ""), codeError)
}

func TestGivenURLReachesNoPrivateAddress(t *testing.T) {
	content := []byte("private")
	srv := storage(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) })
	dir := tempDir(t)
	// The test server listens on 127.0.0.1: a link someone gave may not reach it.
	answer := serve(t, helperRequest{Transfer: &protocol.Transfer{ID: "g", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceLink, Path: filepath.Join(dir, "g"), URL: srv.URL + "/file"}})
	wantCode(t, answer, protocol.CodeFileDenied)
	// Storage's own links may: a developer's storage runs on their computer.
	answer = serve(t, helperRequest{Transfer: &protocol.Transfer{
		ID: "s", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceStorage, Path: filepath.Join(dir, "s"), URL: srv.URL + "/file", Size: int64(len(content)), SHA256: sum(content),
	}})
	if answer["ok"] != true {
		t.Fatalf("from storage: %v", answer)
	}
}

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true, "100.128.0.1": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "fd00:ec2::254": false, "fe80::1": false, "100.64.0.1": false, "100.127.255.255": false,
		"0.0.0.0": false, "::": false, "0.1.2.3": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "224.0.0.1": false,
	} {
		if got := public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: public %v, want %v", addr, got, want)
		}
	}
}
