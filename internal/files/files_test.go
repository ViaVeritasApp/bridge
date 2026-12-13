package files

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/platform"
	"bridge/internal/watch"
)

const (
	key    = "signing-key"
	userID = "0b3f4c2e-9a1d-4e5f-8c6b-1d2e3f4a5b6c"
)

// setup gives a synced folder "Data" holding files, and a state folder of its
// own whose index.txt lists the given ones as the scan would.
func setup(t *testing.T, files ...string) (config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	config.SetPath(filepath.Join(dir, "config.json"))
	t.Cleanup(func() { config.SetPath("") })
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("content of "+f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{SigningKey: key, Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root}}}
	return cfg, root
}

// index writes index.txt with each file's identity as it is on disk now.
func index(t *testing.T, cfg config.Config, root string, files ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("bridge index v3\n")
	for _, f := range files {
		h, err := os.Open(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		id, err := platform.IDOf(h)
		h.Close()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "1,1,%s,text/plain,api-%s,/Data/%s\n", watch.Identity(cfg.Folders[0], id), f, f)
	}
	if err := os.WriteFile(filepath.Join(config.Dir(), "index.txt"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, cfg config.Config, p string, extra ...string) *httptest.ResponseRecorder {
	t.Helper()
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(p + "|" + expires + "|" + userID))
	q := url.Values{"path": {p}, "expires": {expires}, "user_id": {userID}, "sig": {hex.EncodeToString(m.Sum(nil))}}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	w := httptest.NewRecorder()
	HandleGet(w, httptest.NewRequest(http.MethodGet, "/files?"+q.Encode(), nil), cfg)
	return w
}

func TestServesASyncedFileSandboxed(t *testing.T) {
	cfg, root := setup(t, "a.pdf", "page.html")
	index(t, cfg, root, "a.pdf", "page.html")

	w := get(t, cfg, "/Data/a.pdf")
	if w.Code != http.StatusOK || w.Body.String() != "content of a.pdf" {
		t.Fatalf("GET = %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Content-Security-Policy") != "sandbox" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", w.Header())
	}
	if w.Header().Get("Content-Disposition") != "" {
		t.Errorf("a PDF was made an attachment: %q", w.Header().Get("Content-Disposition"))
	}
	if d := get(t, cfg, "/Data/page.html").Header().Get("Content-Disposition"); !strings.HasPrefix(d, "attachment") {
		t.Errorf("an HTML page is shown inline: %q", d)
	}
}

func TestServesOnlyWhatTheScanSyncedAsItSyncedIt(t *testing.T) {
	cfg, root := setup(t, "a.pdf", "b.pdf", "sub/c.pdf")
	index(t, cfg, root, "a.pdf", "sub/c.pdf")

	for p, want := range map[string]int{
		"/Data/b.pdf":             http.StatusNotFound,   // there, not synced
		"/Data/A.pdf":             http.StatusNotFound,   // another case
		"/Data/./a.pdf":           http.StatusBadRequest, // not clean
		"/Data//a.pdf":            http.StatusBadRequest,
		"/Data/sub/../a.pdf":      http.StatusBadRequest,
		"/Data/sub\\c.pdf":        http.StatusBadRequest,
		"/Data/a.pdf\n":           http.StatusBadRequest,
		"/Other/a.pdf":            http.StatusNotFound,
		"/Data/sub/c.pdf":         http.StatusOK,
		"/Data/a.pdf|1|" + userID: http.StatusNotFound,
	} {
		if got := get(t, cfg, p).Code; got != want {
			t.Errorf("GET %q = %d, want %d", p, got, want)
		}
	}
}

// What is at a synced path now must still be the file synced there.
func TestRefusesAFileReplacedSinceTheSync(t *testing.T) {
	cfg, root := setup(t, "a.pdf", "secret.pdf")
	index(t, cfg, root, "a.pdf", "secret.pdf")

	// Written while a.pdf is there: Linux gives a deleted file's inode to the next new one.
	if err := os.WriteFile(filepath.Join(root, "other"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "other"), filepath.Join(root, "a.pdf")); err != nil {
		t.Fatal(err)
	}
	for len(watch.Nudged()) > 0 {
		<-watch.Nudged()
	}
	if got := get(t, cfg, "/Data/a.pdf").Code; got != http.StatusConflict {
		t.Errorf("replaced file: %d, want 409", got)
	}
	if len(watch.Nudged()) == 0 {
		t.Error("no scan asked for to sync the file that replaced it")
	}

	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Remove(filepath.Join(root, "a.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("secret.pdf", filepath.Join(root, "a.pdf")); err != nil {
		t.Fatal(err)
	}
	if w := get(t, cfg, "/Data/a.pdf"); w.Code == http.StatusOK {
		t.Errorf("a link to another file was served: %q", w.Body.String())
	}
}

func TestNeverLeavesTheSyncedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need privileges on Windows")
	}
	cfg, root := setup(t, "a.pdf")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.pdf"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	index(t, cfg, root, "a.pdf", "link/x.pdf")
	if w := get(t, cfg, "/Data/link/x.pdf"); w.Code == http.StatusOK {
		t.Fatalf("served a file outside the synced folder: %q", w.Body.String())
	}

	place, err := Open(cfg, "/Data/link/x.pdf")
	if err != nil {
		t.Fatal(err)
	}
	defer place.Close()
	if _, err := place.Root.Open(place.Inner); err == nil {
		t.Error("the root opened a file outside it")
	}
	if _, err := Open(cfg, "/Data/../etc/passwd"); !errors.Is(err, ErrUnclean) {
		t.Errorf("Open(..) = %v, want ErrUnclean", err)
	}
}

func TestActive(t *testing.T) {
	for typ, want := range map[string]bool{
		"text/html":                true,
		"text/html; charset=utf-8": true,
		"application/xhtml+xml":    true,
		"image/svg+xml":            true,
		"text/xml":                 true,
		"application/xml":          true,
		"application/rss+xml":      true,
		"text/javascript":          true,
		"application/javascript":   true,
		"application/pdf":          false,
		"image/png":                false,
		"text/plain":               false,
		"application/octet-stream": false,
	} {
		if Active(typ) != want {
			t.Errorf("Active(%q) = %v", typ, !want)
		}
	}
}
