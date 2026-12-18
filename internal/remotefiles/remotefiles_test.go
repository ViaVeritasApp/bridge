package remotefiles

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"bridge/internal/protocol"
)

// tempDir is a test's folder with no link on the way to it: macOS keeps them
// under /var, itself a link to /private/var.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func call[R any](t *testing.T, op protocol.FileOp, args any) (*R, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Do(context.Background(), op, raw)
	if err != nil {
		return nil, err
	}
	r, ok := res.(*R)
	if !ok {
		t.Fatalf("%s answered %T", op, res)
	}
	return r, nil
}

func must[R any](t *testing.T, op protocol.FileOp, args any) *R {
	t.Helper()
	r, err := call[R](t, op, args)
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return r
}

func refused[R any](t *testing.T, op protocol.FileOp, args any, code string) {
	t.Helper()
	_, err := call[R](t, op, args)
	if err == nil {
		t.Fatalf("%s %v: no refusal, want %s", op, args, code)
	}
	if got := CodeOf(err); got != code {
		t.Fatalf("%s %v: %v, want %s", op, args, err, code)
	}
}

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func put(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func content(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// noTemps fails when a temporary file was left in dir.
func noTemps(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".vv-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestPathsAreAbsoluteAndPlain(t *testing.T) {
	dir := tempDir(t)
	for _, p := range []string{"", "relative/file", dir + "/../x", dir + "/./x", dir + "/a\x00b", "/" + strings.Repeat("a", 4100)} {
		refused[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: p}, protocol.CodeFileDenied)
	}
	put(t, filepath.Join(dir, "f"), "x", 0o644)
	if r := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: dir + "//f"}); r.Path != filepath.Join(dir, "f") {
		t.Fatalf("path %q", r.Path)
	}
	refused[protocol.StatResult](t, protocol.FilePut, protocol.StatArgs{Path: dir}, protocol.CodeFileDenied)
}

func TestStat(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "file.txt")
	put(t, file, "hello\n", 0o640)
	r := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: file})
	if r.Type != protocol.TypeFile || r.Size != 6 || r.Mode != "0640" || r.SHA256 != sum("hello\n") {
		t.Fatalf("file: %+v", r)
	}
	if time.Since(r.MTime) > time.Minute {
		t.Fatalf("mtime %v", r.MTime)
	}
	if u, err := user.Current(); err == nil && r.Owner != u.Username {
		t.Fatalf("owner %q, want %q", r.Owner, u.Username)
	}
	if r.Group == "" {
		t.Fatal("no group")
	}

	d := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: dir})
	if d.Type != protocol.TypeDir || d.SHA256 != "" {
		t.Fatalf("dir: %+v", d)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	l := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: link})
	if l.Type != protocol.TypeSymlink || l.LinkTarget != file || l.SHA256 != "" {
		t.Fatalf("link: %+v", l)
	}

	refused[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: filepath.Join(dir, "missing")}, protocol.CodeFileNotFound)

	if err := os.Chmod(file, os.ModeSetuid|0o750); err != nil {
		t.Fatal(err)
	}
	if r := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: file}); r.Mode != "4750" {
		t.Fatalf("setuid mode %q", r.Mode)
	}
}

func TestList(t *testing.T) {
	dir := tempDir(t)
	put(t, filepath.Join(dir, "b.txt"), "b", 0o644)
	put(t, filepath.Join(dir, "a.txt"), "aa", 0o600)
	put(t, filepath.Join(dir, "z", "inside"), "", 0o644)
	put(t, filepath.Join(dir, "y", "inside"), "", 0o644)
	if err := os.Symlink(filepath.Join(dir, "z"), filepath.Join(dir, "c")); err != nil {
		t.Fatal(err)
	}
	r := must[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: dir})
	var names []string
	for _, e := range r.Entries {
		names = append(names, e.Name+":"+string(e.Type))
	}
	if got := strings.Join(names, " "); got != "y:dir z:dir a.txt:file b.txt:file c:symlink" || r.Truncated {
		t.Fatalf("list %q truncated %v", got, r.Truncated)
	}
	if r.Entries[2].Size != 2 || r.Entries[2].Mode != "0600" {
		t.Fatalf("entry %+v", r.Entries[2])
	}

	r = must[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: dir, Max: 2})
	if len(r.Entries) != 2 || !r.Truncated {
		t.Fatalf("max 2: %+v", r)
	}
	refused[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: filepath.Join(dir, "c")}, protocol.CodeFileSymlink)
	refused[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: filepath.Join(dir, "a.txt")}, protocol.CodeFileDenied)
	refused[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: filepath.Join(dir, "nope")}, protocol.CodeFileNotFound)
}

func TestRead(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "lines.txt")
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		b.WriteString("line " + string(rune('0'+i%10)) + "\n")
	}
	b.WriteString("last, no newline")
	text := b.String()
	put(t, file, text, 0o644)

	r := must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: file})
	if r.Content != text || r.TotalLines != 11 || r.FromLine != 1 || r.ToLine != 11 || r.Truncated || r.SHA256 != sum(text) || r.Size != int64(len(text)) {
		t.Fatalf("whole: %+v", r)
	}
	r = must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: file, FromLine: 3, MaxLines: 2})
	if r.Content != "line 3\nline 4\n" || r.ToLine != 4 || !r.Truncated || r.TotalLines != 11 {
		t.Fatalf("part: %+v", r)
	}
	r = must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: file, FromLine: 50})
	if r.Content != "" || r.ToLine != 11 || r.Truncated {
		t.Fatalf("past the end: %+v", r)
	}

	empty := filepath.Join(dir, "empty")
	put(t, empty, "", 0o644)
	if r := must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: empty}); r.TotalLines != 0 || r.Content != "" || r.Truncated {
		t.Fatalf("empty: %+v", r)
	}

	// 300 lines of 1 KiB: the 192 KiB cap stops at whole lines.
	big := filepath.Join(dir, "big.txt")
	put(t, big, strings.Repeat(strings.Repeat("x", 1023)+"\n", 300), 0o644)
	r = must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: big})
	if len(r.Content) != 192*1024 || r.ToLine != 192 || !r.Truncated || r.TotalLines != 300 {
		t.Fatalf("cap: len %d to %d truncated %v total %d", len(r.Content), r.ToLine, r.Truncated, r.TotalLines)
	}
	// One line longer than the cap comes back cut.
	long := filepath.Join(dir, "long.txt")
	put(t, long, strings.Repeat("é", 200*1024)+"\nnext\n", 0o644)
	r = must[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: long})
	if r.ToLine != 1 || !r.Truncated || len(r.Content) > protocol.ReadMaxBytes || !strings.HasPrefix(r.Content, "éé") || strings.ContainsRune(r.Content, '�') {
		t.Fatalf("long line: to %d truncated %v len %d", r.ToLine, r.Truncated, len(r.Content))
	}

	bin := filepath.Join(dir, "bin")
	put(t, bin, "abc\x00def", 0o644)
	refused[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: bin}, protocol.CodeFileBinary)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	refused[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: link}, protocol.CodeFileSymlink)
	refused[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: dir}, protocol.CodeFileDenied)
	refused[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: filepath.Join(dir, "missing")}, protocol.CodeFileNotFound)
}

func TestLooksBinary(t *testing.T) {
	for _, c := range []struct {
		in     string
		binary bool
	}{
		{"plain text\n", false},
		{"ελληνικά και 日本語\n", false},
		{"tab\tand\x1b[0m colour\r\n", false},
		{"nul\x00here", true},
		{string([]byte{0xff, 0xfe, 0xfd, 0xfc, 'a', 'b'}), true},
		{"café latin-1: caf\xe9 " + strings.Repeat("text ", 20), false},
		{"cut inside a character: \xce", false},
	} {
		if got := looksBinary([]byte(c.in)); got != c.binary {
			t.Errorf("%q: binary %v", c.in, got)
		}
	}
}

func tree(t *testing.T) string {
	t.Helper()
	dir := tempDir(t)
	put(t, filepath.Join(dir, "a.log"), "first\nneedle one\nthird\n", 0o644)
	put(t, filepath.Join(dir, "b.txt"), "NEEDLE upper\n", 0o644)
	put(t, filepath.Join(dir, "sub", "c.log"), "x\ny\nneedle deep\nz\n", 0o644)
	put(t, filepath.Join(dir, "sub", "deeper", "d.log"), "needle deepest\n", 0o644)
	put(t, filepath.Join(dir, "sub", "bin.log"), "needle\x00binary", 0o644)
	outside := tempDir(t)
	put(t, filepath.Join(outside, "e.log"), "needle outside\n", 0o644)
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "e.log"), filepath.Join(dir, "f.log")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func findPaths(r *protocol.FindResult, root string) string {
	var out []string
	for _, m := range r.Matches {
		rel, _ := filepath.Rel(root, m.Path)
		out = append(out, filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestFind(t *testing.T) {
	dir := tree(t)
	r := must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "*.log"})
	if got := findPaths(r, dir); got != "a.log f.log sub/bin.log sub/c.log sub/deeper/d.log" || r.Truncated {
		t.Fatalf("*.log: %q", got)
	}
	r = must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "*.log", Type: protocol.TypeFile})
	if got := findPaths(r, dir); got != "a.log sub/bin.log sub/c.log sub/deeper/d.log" {
		t.Fatalf("files: %q", got)
	}
	r = must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Type: protocol.TypeDir})
	if got := findPaths(r, dir); got != "sub sub/deeper" {
		t.Fatalf("dirs: %q", got)
	}
	r = must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "*.log", MaxDepth: 1})
	if got := findPaths(r, dir); got != "a.log f.log" {
		t.Fatalf("depth 1: %q", got)
	}
	r = must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "*.log", MaxResults: 2})
	if len(r.Matches) != 2 || !r.Truncated || r.Scanned == 0 {
		t.Fatalf("max 2: %+v", r)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "a.log"), old, old); err != nil {
		t.Fatal(err)
	}
	minutes := 60
	r = must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "?.log", ModifiedWithinMinutes: &minutes, Type: protocol.TypeFile})
	if got := findPaths(r, dir); got != "sub/c.log sub/deeper/d.log" {
		t.Fatalf("modified: %q", got)
	}
	refused[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: filepath.Join(dir, "linked")}, protocol.CodeFileSymlink)
	refused[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "[x"}, protocol.CodeFileDenied)
	refused[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: filepath.Join(dir, "a.log")}, protocol.CodeFileDenied)
}

func TestFindStopsAtTheEntryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("makes 50,000 files")
	}
	dir := tempDir(t)
	for i := range protocol.FindMaxEntries/1000 + 1 {
		sub := filepath.Join(dir, "d"+string(rune('a'+i%26))+string(rune('a'+i/26)))
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := range 1000 {
			f, err := os.Create(filepath.Join(sub, "f"+hex.EncodeToString([]byte{byte(j >> 8), byte(j)})))
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
	}
	r := must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, Name: "nothing-matches"})
	if !r.Truncated || r.Scanned != protocol.FindMaxEntries {
		t.Fatalf("scanned %d truncated %v", r.Scanned, r.Truncated)
	}
}

func TestGrep(t *testing.T) {
	dir := tree(t)
	r := must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: "needle"})
	var got []string
	for _, m := range r.Matches {
		rel, _ := filepath.Rel(dir, m.Path)
		got = append(got, filepath.ToSlash(rel)+":"+m.Text)
	}
	sort.Strings(got)
	if strings.Join(got, "|") != "a.log:needle one|sub/c.log:needle deep|sub/deeper/d.log:needle deepest" || r.Truncated || r.FilesScanned != 5 {
		t.Fatalf("grep: %q truncated %v scanned %d", got, r.Truncated, r.FilesScanned)
	}
	for _, m := range r.Matches {
		if m.Before == nil || m.After == nil || len(m.Before) != 0 {
			t.Fatalf("no context wanted: %+v", m)
		}
	}

	r = must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: "needle", IgnoreCase: true, Glob: "*.txt"})
	if len(r.Matches) != 1 || r.Matches[0].Text != "NEEDLE upper" || r.Matches[0].Line != 1 {
		t.Fatalf("ignore case: %+v", r)
	}

	r = must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: filepath.Join(dir, "sub", "c.log"), Pattern: "deep", Context: 2})
	if len(r.Matches) != 1 {
		t.Fatalf("one file: %+v", r)
	}
	if m := r.Matches[0]; m.Line != 3 || strings.Join(m.Before, ",") != "x,y" || strings.Join(m.After, ",") != "z" {
		t.Fatalf("context: %+v", m)
	}

	r = must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: "needle", MaxMatches: 2})
	if len(r.Matches) != 2 || !r.Truncated {
		t.Fatalf("max 2: %+v", r)
	}

	long := filepath.Join(tempDir(t), "long.txt")
	put(t, long, strings.Repeat("a", 5000)+"needle\n", 0o644)
	r = must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: long, Pattern: "needle"})
	if len(r.Matches) != 1 || len(r.Matches[0].Text) != grepLineMax {
		t.Fatalf("long line: %d", len(r.Matches[0].Text))
	}

	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: "(unclosed"}, protocol.CodeFileDenied)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: `(?<=x)y`}, protocol.CodeFileDenied)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: filepath.Join(dir, "f.log"), Pattern: "needle"}, protocol.CodeFileSymlink)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: filepath.Join(dir, "linked"), Pattern: "needle"}, protocol.CodeFileSymlink)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: filepath.Join(dir, "sub", "bin.log"), Pattern: "needle"}, protocol.CodeFileBinary)
}

func TestAnalyse(t *testing.T) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		t.Fatal(err)
	}
	r := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: exe})
	want := map[string]protocol.AnalyseKind{"linux": protocol.KindELF, "darwin": protocol.KindMachO, "windows": protocol.KindPE}[runtime.GOOS]
	if r.Kind != want || r.Arch != runtime.GOARCH {
		t.Fatalf("test binary: kind %s arch %s", r.Kind, r.Arch)
	}
	b, _ := os.ReadFile(exe)
	if r.SHA256 != sum(string(b)) || r.Size != int64(len(b)) || r.Entropy <= 4 || r.Entropy > 8 {
		t.Fatalf("test binary: %+v", r)
	}
	if runtime.GOOS == "darwin" {
		if r.Signed == nil || !*r.Signed || len(r.Imports) == 0 {
			t.Fatalf("darwin: signed %v imports %d", r.Signed, len(r.Imports))
		}
	}
	if len(r.Imports) > protocol.AnalyseMaxImports {
		t.Fatalf("%d imports", len(r.Imports))
	}

	dir := tempDir(t)
	script := filepath.Join(dir, "run.sh")
	put(t, script, "#!/usr/bin/env bash\necho hi\n", 0o755)
	s := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: script})
	if s.Kind != protocol.KindScript || s.Interpreter != "/usr/bin/env bash" || s.Signed != nil || s.Arch != "" {
		t.Fatalf("script: %+v", s)
	}

	text := filepath.Join(dir, "notes.txt")
	put(t, text, "aaaa", 0o644)
	if r := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: text}); r.Kind != protocol.KindText || r.Entropy != 0 {
		t.Fatalf("text: %+v", r)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte("zipped"))
	w.Close()
	archive := filepath.Join(dir, "a.gz")
	put(t, archive, gz.String(), 0o644)
	if r := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: archive}); r.Kind != protocol.KindArchive {
		t.Fatalf("archive: %+v", r)
	}
	blob := filepath.Join(dir, "blob")
	put(t, blob, "\x00\x01\x02\x03", 0o644)
	if r := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: blob}); r.Kind != protocol.KindBinary || r.Entropy != 2 {
		t.Fatalf("binary: %+v", r)
	}
	fakeELF := filepath.Join(dir, "fake")
	put(t, fakeELF, "\x7fELF garbage", 0o644)
	if r := must[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: fakeELF}); r.Kind != protocol.KindBinary {
		t.Fatalf("broken ELF: %+v", r)
	}
	link := filepath.Join(dir, "link")
	os.Symlink(exe, link)
	refused[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: link}, protocol.CodeFileSymlink)
}

func sameFile(t *testing.T, before os.FileInfo, path string) bool {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(before, info)
}

func lstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestEdit(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "conf")
	text := "a = 1\nb = 2\nc = 3\nb = 2\n"
	put(t, file, text, 0o640)
	before := lstat(t, file)

	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: file, OldText: "b = 2", NewText: "b = 9", ExpectSHA256: sum(text)}, protocol.CodeFileAmbiguous)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: file, OldText: "q = 0", NewText: "x", ExpectSHA256: sum(text)}, protocol.CodeFileNoMatch)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: file, OldText: "a = 1", NewText: "x", ExpectSHA256: sum("other")}, protocol.CodeFileChanged)
	if content(t, file) != text {
		t.Fatal("a refused edit changed the file")
	}

	r := must[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: file, OldText: "c = 3", NewText: "c = 4", ExpectSHA256: sum(text)})
	want := "a = 1\nb = 2\nc = 4\nb = 2\n"
	if content(t, file) != want || r.SHA256 != sum(want) || r.Size != int64(len(want)) {
		t.Fatalf("edit: %+v", r)
	}
	wantDiff := "--- " + file + "\n+++ " + file + "\n@@ -1,4 +1,4 @@\n a = 1\n b = 2\n-c = 3\n+c = 4\n b = 2\n"
	if r.Diff != wantDiff {
		t.Fatalf("diff:\n%s\nwant:\n%s", r.Diff, wantDiff)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", info.Mode())
	}
	if sameFile(t, before, file) {
		t.Fatal("the file was written in place, not replaced")
	}
	noTemps(t, dir)

	r = must[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: file, OldText: "b = 2", NewText: "b = 5", ExpectSHA256: sum(want), ReplaceAll: true})
	if content(t, file) != "a = 1\nb = 5\nc = 4\nb = 5\n" {
		t.Fatalf("replace all: %q", content(t, file))
	}

	bin := filepath.Join(dir, "bin")
	put(t, bin, "x\x00y", 0o644)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: bin, OldText: "x", NewText: "z", ExpectSHA256: sum("x\x00y")}, protocol.CodeFileBinary)
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: link, OldText: "a", NewText: "z", ExpectSHA256: sum(content(t, file))}, protocol.CodeFileSymlink)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: filepath.Join(dir, "none"), OldText: "a", NewText: "z", ExpectSHA256: sum("")}, protocol.CodeFileNotFound)
}

func TestHardLinkedFileIsWrittenInPlace(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "file")
	other := filepath.Join(dir, "other-name")
	put(t, file, "old\n", 0o600)
	if err := os.Link(file, other); err != nil {
		t.Fatal(err)
	}
	before := lstat(t, file)
	r := must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "new\n", ExpectSHA256: sum("old\n")})
	if r.Created || content(t, other) != "new\n" || !sameFile(t, before, file) {
		t.Fatalf("hard link: %+v, other %q", r, content(t, other))
	}
	if r.Diff != "--- "+file+"\n+++ "+file+"\n@@ -1 +1 @@\n-old\n+new\n" {
		t.Fatalf("diff %q", r.Diff)
	}
	noTemps(t, dir)
}

func TestWrite(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "new.txt")
	r := must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "hi\n"})
	if !r.Created || r.SHA256 != sum("hi\n") || r.Size != 3 || r.Diff != "" || content(t, file) != "hi\n" {
		t.Fatalf("create: %+v", r)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o644 {
		t.Fatalf("default mode %v", info.Mode())
	}

	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "x"}, protocol.CodeFileExists)
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "x", ExpectSHA256: sum("nope")}, protocol.CodeFileChanged)
	r = must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "hi\nthere\n", ExpectSHA256: sum("hi\n")})
	if r.Created || r.Diff == "" || !strings.Contains(r.Diff, "+there\n") {
		t.Fatalf("replace: %+v", r)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o644 {
		t.Fatalf("kept mode %v", info.Mode())
	}
	must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "x", ExpectSHA256: sum("hi\nthere\n"), Mode: "0600"})
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o600 {
		t.Fatalf("changed mode %v", info.Mode())
	}

	script := filepath.Join(dir, "run")
	must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: script, Content: "#!/bin/sh\n", Mode: "0750"})
	if info, _ := os.Stat(script); info.Mode().Perm() != 0o750 {
		t.Fatalf("new mode %v", info.Mode())
	}

	deep := filepath.Join(dir, "a", "b", "c.txt")
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: deep, Content: "x"}, protocol.CodeFileNotFound)
	if r := must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: deep, Content: "x", CreateDirs: true}); !r.Created || content(t, deep) != "x" {
		t.Fatalf("create dirs: %+v", r)
	}

	real := filepath.Join(dir, "real")
	os.Mkdir(real, 0o755)
	os.Symlink(real, filepath.Join(dir, "via"))
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: filepath.Join(dir, "via", "f"), Content: "x"}, protocol.CodeFileSymlink)
	os.Symlink(file, filepath.Join(dir, "flink"))
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: filepath.Join(dir, "flink"), Content: "x", ExpectSHA256: sum("x")}, protocol.CodeFileSymlink)
	if content(t, file) != "x" {
		t.Fatal("a write through a link reached the file")
	}
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: real, Content: "x"}, protocol.CodeFileDenied)
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: filepath.Join(dir, "big"), Content: strings.Repeat("x", protocol.WriteMaxInlineBytes+1)}, protocol.CodeFileTooLarge)
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: filepath.Join(dir, "m"), Content: "x", Mode: "0999"}, protocol.CodeFileDenied)
	noTemps(t, dir)
}

func TestUnifiedDiff(t *testing.T) {
	var a, b []string
	for i := 1; i <= 20; i++ {
		a = append(a, "line "+string(rune('a'+i))+"\n")
	}
	b = append(b, a...)
	b[1] = "changed\n"
	b[17] = "also changed\n"
	b = append(b[:10], b[11:]...)
	got := unifiedDiff("/f", strings.Join(a, ""), strings.Join(b, "")+"tail")
	want := "--- /f\n+++ /f\n" +
		"@@ -1,5 +1,5 @@\n line b\n-line c\n+changed\n line d\n line e\n line f\n" +
		"@@ -8,13 +8,13 @@\n line i\n line j\n line k\n-line l\n line m\n line n\n line o\n line p\n line q\n line r\n-line s\n+also changed\n line t\n line u\n+tail\n\\ No newline at end of file\n"
	if got != want {
		t.Fatalf("diff:\n%s\nwant:\n%s", got, want)
	}
	if unifiedDiff("/f", "same\n", "same\n") != "" {
		t.Fatal("a diff of the same text")
	}
	if d := unifiedDiff("/f", "", "new\n"); d != "--- /f\n+++ /f\n@@ -0,0 +1 @@\n+new\n" {
		t.Fatalf("from empty: %q", d)
	}
	huge := unifiedDiff("/f", strings.Repeat("old line\n", 20000), strings.Repeat("new line\n", 20000))
	if len(huge) > diffMaxBytes || !strings.HasSuffix(huge, diffCut) {
		t.Fatalf("huge diff: %d bytes", len(huge))
	}
}

func TestReceive(t *testing.T) {
	ctx := context.Background()
	dir := tempDir(t)
	file := filepath.Join(dir, "upload.bin")
	data := strings.Repeat("payload ", 1000)
	r, err := Receive(ctx, Target{Path: file, Size: int64(len(data)), SHA256: sum(data), Mode: "0600"}, strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Created || r.Size != int64(len(data)) || r.SHA256 != sum(data) || content(t, file) != data {
		t.Fatalf("receive: %+v", r)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}

	check := func(tg Target, body, code string) {
		t.Helper()
		_, err := Receive(ctx, tg, strings.NewReader(body))
		if CodeOf(err) != code {
			t.Fatalf("%+v: %v, want %s", tg, err, code)
		}
		if content(t, file) != data {
			t.Fatal("a refused transfer changed the file")
		}
		noTemps(t, dir)
	}
	check(Target{Path: file, Size: 3, SHA256: sum("abc")}, "abc", protocol.CodeFileExists)
	check(Target{Path: file, Size: 3, SHA256: sum("abc"), ExpectSHA256: sum("nope")}, "abc", protocol.CodeFileChanged)
	check(Target{Path: file, Size: 4, SHA256: sum("abc"), ExpectSHA256: sum(data)}, "abc", protocol.CodeTransferChecksum)
	check(Target{Path: file, Size: 3, SHA256: sum("abc"), ExpectSHA256: sum(data)}, "abcd", protocol.CodeTransferChecksum)
	check(Target{Path: file, Size: 3, SHA256: sum("xyz"), ExpectSHA256: sum(data)}, "abc", protocol.CodeTransferChecksum)

	r, err = Receive(ctx, Target{Path: file, ExpectSHA256: sum(data)}, strings.NewReader("from a url"))
	if err != nil || r.Created || content(t, file) != "from a url" {
		t.Fatalf("no size or hash known: %+v %v", r, err)
	}

	broken := errors.New("connection reset")
	_, err = Receive(ctx, Target{Path: filepath.Join(dir, "half")}, io.MultiReader(strings.NewReader("half"), errReader{broken}))
	if !errors.Is(err, broken) {
		t.Fatalf("a failed download: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "half")); !os.IsNotExist(err) {
		t.Fatal("a failed download left a file")
	}
	noTemps(t, dir)

	os.Symlink(file, filepath.Join(dir, "link"))
	_, err = Receive(ctx, Target{Path: filepath.Join(dir, "link"), ExpectSHA256: sum("from a url")}, strings.NewReader("x"))
	if CodeOf(err) != protocol.CodeFileSymlink {
		t.Fatalf("through a link: %v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestOpenSource(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "send.txt")
	data := strings.Repeat("0123456789", 10000)
	put(t, file, data, 0o644)
	s, err := OpenSource(file)
	if err != nil {
		t.Fatal(err)
	}
	if s.Size != int64(len(data)) || s.SHA256 != sum(data) {
		t.Fatalf("source: %d %s", s.Size, s.SHA256)
	}
	got, err := io.ReadAll(s)
	s.Close()
	if err != nil || string(got) != data {
		t.Fatalf("read: %v", err)
	}

	s, err = OpenSource(file)
	if err != nil {
		t.Fatal(err)
	}
	put(t, file, strings.Replace(data, "0", "X", 1), 0o644)
	_, err = io.ReadAll(s)
	s.Close()
	if CodeOf(err) != protocol.CodeFileChanged {
		t.Fatalf("changed while sent: %v", err)
	}

	os.Symlink(file, filepath.Join(dir, "link"))
	if _, err := OpenSource(filepath.Join(dir, "link")); CodeOf(err) != protocol.CodeFileSymlink {
		t.Fatalf("link: %v", err)
	}
	if _, err := OpenSource(dir); CodeOf(err) != protocol.CodeFileDenied {
		t.Fatalf("folder: %v", err)
	}
	if _, err := OpenSource(filepath.Join(dir, "missing")); CodeOf(err) != protocol.CodeFileNotFound {
		t.Fatalf("missing: %v", err)
	}
}
