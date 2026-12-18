package remotefiles

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"bridge/internal/protocol"
)

// A folder on the way swapped for a link (to /etc, say) is never gone through,
// whatever the operation.
func TestLinksOnThePathAreRefused(t *testing.T) {
	dir := tempDir(t)
	victim := filepath.Join(dir, "victim")
	put(t, filepath.Join(victim, "sub", "secret"), "s3cret", 0o644)
	put(t, filepath.Join(victim, "sub", "other"), "x", 0o644)
	attacker := filepath.Join(dir, "attacker")
	put(t, filepath.Join(attacker, "x"), "x", 0o644)
	if err := os.Symlink(victim, filepath.Join(attacker, "link")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	via := func(parts ...string) string {
		return filepath.Join(append([]string{attacker, "link", "sub"}, parts...)...)
	}
	secret := via("secret")
	link := protocol.CodeFileSymlink

	refused[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: secret}, link)
	refused[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: via()}, link)
	refused[protocol.ReadResult](t, protocol.FileRead, protocol.ReadArgs{Path: secret}, link)
	refused[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: via()}, link)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: via(), Pattern: "s3"}, link)
	refused[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: secret, Pattern: "s3"}, link)
	refused[protocol.AnalyseResult](t, protocol.FileAnalyse, protocol.AnalyseArgs{Path: secret}, link)
	refused[protocol.EditResult](t, protocol.FileEdit, protocol.EditArgs{Path: secret, OldText: "s3", NewText: "x", ExpectSHA256: sum("s3cret")}, link)
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: via("planted"), Content: "x"}, link)
	refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: via("new", "planted"), Content: "x", CreateDirs: true}, link)
	refused[protocol.MkdirResult](t, protocol.FileMkdir, protocol.MkdirArgs{Path: via("made")}, link)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: secret, To: filepath.Join(dir, "taken")}, link)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(attacker, "x"), To: via("moved")}, link)
	refused[protocol.DeleteResult](t, protocol.FileDelete, protocol.DeleteArgs{Path: via("other")}, link)

	if _, err := Receive(context.Background(), Target{Path: via("received")}, strings.NewReader("x")); CodeOf(err) != link {
		t.Fatalf("receive: %v", err)
	}
	if _, err := OpenSource(secret); CodeOf(err) != link {
		t.Fatalf("open source: %v", err)
	}
	if _, err := Send(context.Background(), secret, io.Discard); CodeOf(err) != link {
		t.Fatalf("send: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(victim, "sub"))
	if len(entries) != 2 || content(t, filepath.Join(victim, "sub", "secret")) != "s3cret" {
		t.Fatalf("the folder behind the link changed: %v", entries)
	}
	if _, err := os.Lstat(filepath.Join(dir, "taken")); err == nil {
		t.Fatal("a file moved out through the link")
	}

	// A link inside a folder searched is never gone into either.
	put(t, filepath.Join(dir, "tree", "own.txt"), "s3cret here too", 0o644)
	if err := os.Symlink(victim, filepath.Join(dir, "tree", "out")); err != nil {
		t.Fatal(err)
	}
	g := must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: filepath.Join(dir, "tree"), Pattern: "s3cret"})
	if len(g.Matches) != 1 || filepath.Base(g.Matches[0].Path) != "own.txt" {
		t.Fatalf("grep went through a link: %+v", g.Matches)
	}
	f := must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: filepath.Join(dir, "tree"), Name: "secret"})
	if len(f.Matches) != 0 {
		t.Fatalf("find went through a link: %+v", f.Matches)
	}
}

func TestNetworkPathsAreRefused(t *testing.T) {
	paths := []string{"//server/share/x"}
	if runtime.GOOS == "windows" {
		paths = append(paths, `\\server\share\x`, `\\?\C:\x`, `\\.\PhysicalDrive0`, `/\server\share`)
	}
	for _, p := range paths {
		refused[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: p}, protocol.CodeFileDenied)
		refused[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: p, Content: "x"}, protocol.CodeFileDenied)
	}
}

func TestStatOfTheTop(t *testing.T) {
	top := "/"
	if runtime.GOOS == "windows" {
		top = `C:\`
	}
	r := must[protocol.StatResult](t, protocol.FileStat, protocol.StatArgs{Path: top})
	if r.Type != protocol.TypeDir {
		t.Fatalf("stat %s: %+v", top, r)
	}
	must[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: top, Max: 3})
}

func TestHardLinksOfAnotherOwnerAreNotWritten(t *testing.T) {
	tg := &target{dir: &dirHandle{uid: 1000}, old: &finfo{nlink: 2, uid: 0}}
	if err := tg.linkedElsewhere(); CodeOf(err) != protocol.CodeFileDenied {
		t.Fatalf("someone else's linked file: %v", err)
	}
	tg.old.uid = 1000
	if err := tg.linkedElsewhere(); (err != nil) != (os.Geteuid() == 0) {
		t.Fatalf("the folder owner's linked file as uid %d: %v", os.Geteuid(), err)
	}
	tg.old.nlink = 1
	tg.old.uid = 0
	if err := tg.linkedElsewhere(); err != nil {
		t.Fatalf("one name: %v", err)
	}
}

func TestGrepReadsLineByLine(t *testing.T) {
	dir := tempDir(t)
	p := filepath.Join(dir, "newlines.txt")
	put(t, p, strings.Repeat("\n", textMaxBytes-1), 0o644)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r := must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: p, Pattern: "x", Context: 5})
	runtime.ReadMemStats(&after)
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 8 {
		t.Fatalf("grep of %d MiB of newlines allocated %d MiB", textMaxBytes>>20, got)
	}
	if len(r.Matches) != 0 || r.FilesScanned != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestGrepContextAndLongLines(t *testing.T) {
	dir := tempDir(t)
	p := filepath.Join(dir, "f.txt")
	put(t, p, "a\nb\nneedle 1\nc\nneedle 2\nd\ne\n"+strings.Repeat("y", 3<<20)+"needle\nz", 0o644)
	r := must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: p, Pattern: "needle", Context: 2})
	if len(r.Matches) != 2 {
		t.Fatalf("%d matches: %+v", len(r.Matches), r.Matches)
	}
	m1, m2 := r.Matches[0], r.Matches[1]
	if m1.Line != 3 || strings.Join(m1.Before, ",") != "a,b" || strings.Join(m1.After, ",") != "c,needle 2" {
		t.Fatalf("first: %+v", m1)
	}
	if m2.Line != 5 || strings.Join(m2.Before, ",") != "needle 1,c" || strings.Join(m2.After, ",") != "d,e" {
		t.Fatalf("second: %+v", m2)
	}
}

// A grep whose matches would make too large an answer stops and says so.
func TestGrepAnswerStaysUnderItsBudget(t *testing.T) {
	dir := tempDir(t)
	line := "needle " + strings.Repeat("<", grepLineMax)
	var b bytes.Buffer
	for range protocol.GrepMaxMatches {
		fmt.Fprintln(&b, line)
	}
	put(t, filepath.Join(dir, "many.txt"), b.String(), 0o644)
	r := must[protocol.GrepResult](t, protocol.FileGrep, protocol.GrepArgs{Root: dir, Pattern: "needle", Context: 5, MaxMatches: protocol.GrepMaxMatches})
	raw, _ := json.Marshal(r)
	if !r.Truncated || len(r.Matches) == 0 || len(raw) > answerBudget {
		t.Fatalf("%d matches, truncated %v, %d bytes", len(r.Matches), r.Truncated, len(raw))
	}

	for i := range 300 {
		put(t, filepath.Join(dir, "deep", fmt.Sprintf("%s-%03d", strings.Repeat("&", 200), i)), "", 0o644)
	}
	f := must[protocol.FindResult](t, protocol.FileFind, protocol.FindArgs{Root: dir, MaxResults: protocol.FindMaxResults})
	if raw, _ := json.Marshal(f); len(raw) > answerBudget {
		t.Fatalf("find answered %d bytes", len(raw))
	}
}

func TestJSONLen(t *testing.T) {
	for _, s := range []string{"", "plain", `q"b\`, "<&>", "\x01\n\t", "é\u2028", "bad\xff"} {
		raw, _ := json.Marshal(s)
		if got := jsonLen(s); got != len(raw) {
			t.Errorf("jsonLen(%q) = %d, json %d", s, got, len(raw))
		}
	}
}

func TestListReadsAFolderInBatches(t *testing.T) {
	dir := tempDir(t)
	for i := range 2*readDirBatch + 7 {
		put(t, filepath.Join(dir, fmt.Sprintf("f%04d", i)), "", 0o644)
	}
	put(t, filepath.Join(dir, "zz", "x"), "", 0o644)
	r := must[protocol.ListResult](t, protocol.FileList, protocol.ListArgs{Path: dir, Max: 3})
	var names []string
	for _, e := range r.Entries {
		names = append(names, e.Name)
	}
	if got := strings.Join(names, " "); got != "zz f0000 f0001" || !r.Truncated {
		t.Fatalf("%q truncated %v", got, r.Truncated)
	}
}
