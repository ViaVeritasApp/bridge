package watch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"bridge/internal/config"
)

func TestDiffKeepsWhatCouldNotBeRead(t *testing.T) {
	old := map[string]entry{
		"/S/a.pdf":     {Size: 1, ModUnix: 10, FileID: "f:1"},
		"/S/sub/b.pdf": {Size: 2, ModUnix: 20, FileID: "f:2"},
	}
	snap := map[string]entry{"/S/sub/b.pdf": old["/S/sub/b.pdf"]}
	c := diff(old, snap, map[string]bool{"/S/sub/b.pdf": true})
	if !reflect.DeepEqual(c.deleted, []string{"f:1"}) || len(c.added)+len(c.modified) != 0 {
		t.Fatalf("diff = %+v", c)
	}
}

// One identity goes once per sync: of two names of one file, one is sent.
func TestDiffSendsAnIdentityOnce(t *testing.T) {
	snap := map[string]entry{
		"/S/a.pdf": {Size: 1, ModUnix: 10, FileID: "f:1"},
		"/S/b.pdf": {Size: 1, ModUnix: 10, FileID: "f:1"},
	}
	c := diff(map[string]entry{}, snap, nil)
	if !reflect.DeepEqual(c.added, []string{"/S/a.pdf"}) || len(c.refused) != 1 || c.refused[0].path != "/S/b.pdf" {
		t.Fatalf("diff = %+v", c)
	}
	if _, ok := snap["/S/b.pdf"]; ok {
		t.Error("the second name stays in the index")
	}
}

// A file moved out of a folder that can't be read is a move; one that only
// has a deleted file's identity waits.
func TestDiffAgainstUnreadEntries(t *testing.T) {
	old := map[string]entry{"/S/sub/a.pdf": {Size: 1, ModUnix: 10, FileID: "f:1"}}
	snap := map[string]entry{"/S/sub/a.pdf": old["/S/sub/a.pdf"], "/S/a.pdf": old["/S/sub/a.pdf"]}
	c := diff(old, snap, map[string]bool{"/S/sub/a.pdf": true})
	if !reflect.DeepEqual(c.added, []string{"/S/a.pdf"}) || len(c.deleted) != 0 {
		t.Fatalf("move out: %+v", c)
	}

	snap = map[string]entry{"/S/sub/a.pdf": old["/S/sub/a.pdf"], "/S/new.pdf": {Size: 5, ModUnix: 50, FileID: "f:1"}}
	c = diff(old, snap, map[string]bool{"/S/sub/a.pdf": true})
	if len(c.added)+len(c.deleted) != 0 || len(snap) != 1 {
		t.Fatalf("reused identity beside an unread entry: %+v, snapshot %v", c, snap)
	}
}

func TestDiffReplacementsAndReusedIdentities(t *testing.T) {
	old := map[string]entry{
		"/S/a.pdf": {Size: 1, ModUnix: 10, FileID: "f:1"},
		"/S/b.pdf": {Size: 2, ModUnix: 20, FileID: "f:2"},
		"/S/c.pdf": {Size: 3, ModUnix: 30, FileID: "f:3"},
	}
	snap := map[string]entry{
		// another file at the same path: new, the old one gone
		"/S/a.pdf": {Size: 1, ModUnix: 10, FileID: "f:9"},
		// b.pdf went and a new file got its inode: b goes now, the new one next time
		"/S/new.pdf": {Size: 7, ModUnix: 70, FileID: "f:2"},
		// c.pdf moved, unchanged: a move, nothing deleted
		"/S/moved/c.pdf": {Size: 3, ModUnix: 30, FileID: "f:3"},
	}
	c := diff(old, snap, nil)
	if !reflect.DeepEqual(c.added, []string{"/S/a.pdf", "/S/moved/c.pdf"}) {
		t.Errorf("added = %v", c.added)
	}
	if !reflect.DeepEqual(c.deleted, []string{"f:1", "f:2"}) {
		t.Errorf("deleted = %v", c.deleted)
	}
	if _, ok := snap["/S/new.pdf"]; ok {
		t.Error("the file holding a deleted one's identity wasn't held back")
	}

	next := diff(snapOf(t, snap), map[string]entry{
		"/S/a.pdf":       snap["/S/a.pdf"],
		"/S/new.pdf":     {Size: 7, ModUnix: 70, FileID: "f:2"},
		"/S/moved/c.pdf": snap["/S/moved/c.pdf"],
	}, nil)
	if !reflect.DeepEqual(next.added, []string{"/S/new.pdf"}) || len(next.deleted) != 0 {
		t.Errorf("next scan: %+v", next)
	}
}

func snapOf(t *testing.T, m map[string]entry) map[string]entry {
	t.Helper()
	out := make(map[string]entry, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestEntryRefusal(t *testing.T) {
	ok := entry{Size: 1, FileID: "f:1", MIME: "application/pdf"}
	for rel, refused := range map[string]bool{
		"/S/a.pdf":                                 false,
		"/S/a\x01.pdf":                             true,
		"/S/a\u0085.pdf":                           true,
		"/S/a\\b.pdf":                              true,
		"/S/" + strings.Repeat("é", 256):           true,
		"/S/" + strings.Repeat("😀", 128):           true,
		"/S/" + strings.Repeat("😀", 127):           false,
		"/S" + strings.Repeat("/abcd", 819) + "/a": true,
	} {
		if got := entryRefusal(rel, ok) != ""; got != refused {
			t.Errorf("entryRefusal(%.40q) refused = %v", rel, got)
		}
	}
	for _, e := range []entry{{Size: -1, FileID: "f:1", MIME: "x/y"}, {FileID: "", MIME: "x/y"}, {FileID: strings.Repeat("1", 129), MIME: "x/y"}, {FileID: "f:1"}} {
		if entryRefusal("/S/a.pdf", e) == "" {
			t.Errorf("entryRefusal(%+v) took it", e)
		}
	}
}

// What the scan reads stays inside the folder, and a file with other names
// isn't synced.
func TestScanStaysInsideAndSkipsHardLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix links")
	}
	setupConfigDir(t)
	root, outside := t.TempDir(), t.TempDir()
	writeFiles(t, root, "a.pdf", "b.pdf")
	writeFiles(t, outside, "secret.pdf")
	if err := os.Symlink(outside, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.pdf"), filepath.Join(root, "filelink.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "b.pdf"), filepath.Join(root, "c.pdf")); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root}}}
	r, err := scan(context.Background(), cfg, nil)
	if err != nil || r.skip != "" {
		t.Fatalf("scan: %v %q", err, r.skip)
	}
	if len(r.snapshot) != 1 || r.snapshot["/Data/a.pdf"].FileID == "" {
		t.Fatalf("snapshot = %v", r.snapshot)
	}
	if len(r.refused) != 2 || r.refused[0].path != "/Data/b.pdf" || r.refused[1].path != "/Data/c.pdf" {
		t.Errorf("refused = %v", r.refused)
	}
}

// A file put in another's place, with its size and time, is another file.
func TestScanSeesAFileReplacedInPlace(t *testing.T) {
	setupConfigDir(t)
	root := t.TempDir()
	writeFiles(t, root, "a.pdf")
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root}}}
	first, err := scan(context.Background(), cfg, nil)
	if err != nil || first.skip != "" {
		t.Fatalf("scan: %v %q", err, first.skip)
	}
	persist(first.snapshot)
	was := first.snapshot["/Data/a.pdf"]

	p := filepath.Join(root, "a.pdf")
	keep := filepath.Join(root, "keep")
	if err := os.Rename(p, keep); err != nil { // keeps the inode taken
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("a.pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	mod := time.Unix(was.ModUnix, 0)
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(keep); err != nil {
		t.Fatal(err)
	}
	// On Windows a listing gives no identity: a download that found another
	// file there has it read again.
	Recheck("/Data/a.pdf", was.FileID)
	t.Cleanup(func() {
		rechecks.mu.Lock()
		rechecks.ids = nil
		rechecks.mu.Unlock()
		for len(nudges) > 0 {
			<-nudges
		}
	})
	next, err := scan(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(next.added, []string{"/Data/a.pdf"}) || !reflect.DeepEqual(next.deleted, []string{was.FileID}) {
		t.Errorf("added %v deleted %v; want the new file and the old identity", next.added, next.deleted)
	}
	persist(next.snapshot)
	if _, err := scan(context.Background(), cfg, nil); err != nil {
		t.Fatal(err)
	}
	rechecks.mu.Lock()
	_, waiting := rechecks.ids["/Data/a.pdf"]
	rechecks.mu.Unlock()
	if waiting {
		t.Error("read again still, once the index has the new file")
	}
}

// A folder inside a synced one that can't be read keeps its files, and the
// full sync names it so Files keeps what it has there.
func TestUnreadableSubfolderKeepsItsFiles(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions that bind this account")
	}
	setupConfigDir(t)
	root := t.TempDir()
	writeFiles(t, root, "a.pdf", "sub/b.pdf")
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root}}}
	first, err := scan(context.Background(), cfg, nil)
	if err != nil || len(first.snapshot) != 2 {
		t.Fatalf("scan: %v %v", err, first.snapshot)
	}
	persist(first.snapshot)

	sub := filepath.Join(root, "sub")
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
	next, err := scan(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.deleted) != 0 || next.snapshot["/Data/sub/b.pdf"] != first.snapshot["/Data/sub/b.pdf"] {
		t.Fatalf("files of an unreadable folder left: deleted %v", next.deleted)
	}
	if !reflect.DeepEqual(next.unreadable, []string{"/Data/sub"}) {
		t.Errorf("unreadable = %v", next.unreadable)
	}

	if err := ResetIndex(); err != nil {
		t.Fatal(err)
	}
	var body syncBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	if err := ScanOnce(context.Background(), cfg, srv.Client(), srv.URL); err != nil {
		t.Fatal(err)
	}
	if body.Mode != "full" || !reflect.DeepEqual(body.Unavailable, []string{"/Data/sub"}) || len(body.Files) != 1 {
		t.Errorf("full sync = %+v", body)
	}
}

// A synced folder whose path leads elsewhere than when it was added isn't
// read: it is unavailable, its files kept.
func TestScanRefusesAFolderThatMoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need privileges on Windows")
	}
	setupConfigDir(t)
	base := t.TempDir()
	root, elsewhere := filepath.Join(base, "data"), t.TempDir()
	writeFiles(t, root, "a.pdf")
	writeFiles(t, elsewhere, "other.pdf")
	real, err := config.RealPath(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "Data", Path: root, Real: real}}}
	first, err := scan(context.Background(), cfg, nil)
	if err != nil || len(first.snapshot) != 1 {
		t.Fatalf("scan: %v %v", err, first.snapshot)
	}
	persist(first.snapshot)

	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, root); err != nil {
		t.Fatal(err)
	}
	next, err := scan(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.skip == "" || len(next.unavailable) != 1 {
		t.Fatalf("a folder that moved was read: %+v", next)
	}
}

// The bridge's own folders are never synced, whatever leads to them.
func TestScanRefusesTheBridgesOwnFolders(t *testing.T) {
	dir := setupConfigDir(t)
	writeFiles(t, dir, "secret.txt")
	cfg := config.Config{Folders: []config.Folder{{ID: "f1", Name: "State", Path: dir}}}
	r, err := scan(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.skip == "" || len(r.snapshot) != 0 {
		t.Fatalf("the state folder was scanned: %+v", r)
	}
}
