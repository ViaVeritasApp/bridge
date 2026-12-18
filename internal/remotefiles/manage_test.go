package remotefiles

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"bridge/internal/protocol"
)

// symlink makes a link, skipping the test where this account can't.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
}

func TestRoots(t *testing.T) {
	r := must[protocol.RootsResult](t, protocol.FileRoots, protocol.RootsArgs{})
	if len(r.Roots) == 0 {
		t.Fatal("no roots")
	}
	if runtime.GOOS != "windows" && (len(r.Roots) != 1 || r.Roots[0] != "/") {
		t.Fatalf("roots %v", r.Roots)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if r.Home == nil || *r.Home != filepath.Clean(home) {
			t.Fatalf("home %v, want %s", r.Home, home)
		}
	}
	t.Setenv("HOME", filepath.Join(tempDir(t), "gone"))
	t.Setenv("USERPROFILE", filepath.Join(tempDir(t), "gone"))
	if r := must[protocol.RootsResult](t, protocol.FileRoots, protocol.RootsArgs{}); r.Home != nil {
		t.Fatalf("a home that isn't there: %q", *r.Home)
	}
}

func TestMkdir(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "new")
	if r := must[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: path + string(filepath.Separator)}); r.Path != path {
		t.Fatalf("made %q", r.Path)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Fatalf("no folder: %v", err)
	}
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: path}, protocol.CodeFileExists)
	put(t, filepath.Join(dir, "file"), "x", 0o644)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: filepath.Join(dir, "file")}, protocol.CodeFileExists)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: filepath.Join(dir, "missing", "new")}, protocol.CodeFileNotFound)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: "relative"}, protocol.CodeFileDenied)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: dir + string(filepath.Separator) + ".." + string(filepath.Separator) + "x"}, protocol.CodeFileDenied)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: filepath.VolumeName(dir) + string(filepath.Separator)}, protocol.CodeFileDenied)

	symlink(t, path, filepath.Join(dir, "link"))
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: filepath.Join(dir, "link", "inside")}, protocol.CodeFileSymlink)
	if _, err := os.Lstat(filepath.Join(path, "inside")); !os.IsNotExist(err) {
		t.Fatal("a folder was made through a link")
	}
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: filepath.Join(dir, "link")}, protocol.CodeFileExists)
}

func TestMove(t *testing.T) {
	dir := tempDir(t)
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	put(t, a, "alpha", 0o640)
	if r := must[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: a, To: b}); r.From != a || r.To != b {
		t.Fatalf("moved %+v", r)
	}
	if _, err := os.Lstat(a); !os.IsNotExist(err) || content(t, b) != "alpha" {
		t.Fatal("the file didn't move")
	}

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	must[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: b, To: filepath.Join(sub, "b.txt")})
	if content(t, filepath.Join(sub, "b.txt")) != "alpha" {
		t.Fatal("the file didn't move to the other folder")
	}
	must[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: sub, To: filepath.Join(dir, "renamed")})
	if content(t, filepath.Join(dir, "renamed", "b.txt")) != "alpha" {
		t.Fatal("the folder didn't move with what it holds")
	}

	put(t, filepath.Join(dir, "one"), "1", 0o644)
	put(t, filepath.Join(dir, "two"), "2", 0o644)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "one"), To: filepath.Join(dir, "two")}, protocol.CodeFileExists)
	if content(t, filepath.Join(dir, "two")) != "2" || content(t, filepath.Join(dir, "one")) != "1" {
		t.Fatal("a refused move changed a file")
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "other"), To: filepath.Join(dir, "empty")}, protocol.CodeFileExists)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "one"), To: filepath.Join(dir, "one")}, protocol.CodeFileExists)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "renamed"), To: filepath.Join(dir, "renamed", "in", "itself")}, protocol.CodeFileDenied)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "missing"), To: filepath.Join(dir, "x")}, protocol.CodeFileNotFound)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "one"), To: filepath.Join(dir, "missing", "x")}, protocol.CodeFileNotFound)
	if runtime.GOOS == "windows" {
		refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "one"), To: filepath.Join(dir, "TWO")}, protocol.CodeFileExists)
	}

	target := filepath.Join(dir, "renamed")
	link := filepath.Join(dir, "link")
	symlink(t, target, link)
	must[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: link, To: filepath.Join(dir, "moved-link")})
	info, err := os.Lstat(filepath.Join(dir, "moved-link"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link didn't move as itself: %v", err)
	}
	if content(t, filepath.Join(target, "b.txt")) != "alpha" {
		t.Fatal("moving the link moved what it points to")
	}
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "moved-link", "b.txt"), To: filepath.Join(dir, "x")}, protocol.CodeFileSymlink)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "one"), To: filepath.Join(dir, "moved-link", "one")}, protocol.CodeFileSymlink)
}

func TestDelete(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "f")
	put(t, file, "x", 0o644)
	if r := must[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: file}); r.Path != file {
		t.Fatalf("deleted %q", r.Path)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatal("the file is still there")
	}
	refused[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: file}, protocol.CodeFileNotFound)

	full := filepath.Join(dir, "full")
	put(t, filepath.Join(full, "inside"), "x", 0o644)
	refused[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: full}, protocol.CodeFileNotEmpty)
	if content(t, filepath.Join(full, "inside")) != "x" {
		t.Fatal("a refused delete took something")
	}
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	must[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: empty})
	if _, err := os.Lstat(empty); !os.IsNotExist(err) {
		t.Fatal("the empty folder is still there")
	}
	refused[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: filepath.VolumeName(dir) + string(filepath.Separator)}, protocol.CodeFileDenied)

	link := filepath.Join(dir, "link")
	symlink(t, full, link)
	refused[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: filepath.Join(link, "inside")}, protocol.CodeFileSymlink)
	must[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: link})
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("the link is still there")
	}
	if content(t, filepath.Join(full, "inside")) != "x" {
		t.Fatal("deleting the link touched what it points to")
	}
}

func TestSend(t *testing.T) {
	ctx := context.Background()
	dir := tempDir(t)
	file := filepath.Join(dir, "f.bin")
	data := strings.Repeat("0123456789abcdef", 10000)
	put(t, file, data, 0o644)
	var buf bytes.Buffer
	n, err := Send(ctx, file, &buf)
	if err != nil || n != int64(len(data)) || buf.String() != data {
		t.Fatalf("sent %d: %v", n, err)
	}

	if _, err := Send(ctx, dir, &buf); CodeOf(err) != protocol.CodeFileDenied {
		t.Fatalf("folder: %v", err)
	}
	if _, err := Send(ctx, filepath.Join(dir, "missing"), &buf); CodeOf(err) != protocol.CodeFileNotFound {
		t.Fatalf("missing: %v", err)
	}
	broken := errors.New("the stream is closed")
	if _, err := Send(ctx, file, errWriter{broken}); !errors.Is(err, broken) {
		t.Fatalf("a writer that fails: %v", err)
	}
	if _, err := Send(ctx, file, &growing{path: file}); CodeOf(err) != protocol.CodeFileChanged {
		t.Fatalf("grew while sent: %v", err)
	}
	symlink(t, file, filepath.Join(dir, "link"))
	if _, err := Send(ctx, filepath.Join(dir, "link"), &buf); CodeOf(err) != protocol.CodeFileSymlink {
		t.Fatalf("link: %v", err)
	}
}

type errWriter struct{ err error }

func (e errWriter) Write([]byte) (int, error) { return 0, e.err }

// growing adds to the file being sent the first time it is written to.
type growing struct {
	path string
	done bool
}

func (g *growing) Write(p []byte) (int, error) {
	if !g.done {
		g.done = true
		f, err := os.OpenFile(g.path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return 0, err
		}
		_, _ = f.WriteString("more")
		f.Close()
	}
	return len(p), nil
}
