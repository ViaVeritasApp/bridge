//go:build darwin || linux

package terminal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/streams"
)

// socket stands in for the bridge's socket: it keeps what the streams emit.
type socket struct {
	mu     sync.Mutex
	events []map[string]any
	names  []string
}

func (s *socket) Emit(_ context.Context, event string, data any, _ bool) error {
	b, _ := json.Marshal(data)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	s.mu.Lock()
	s.events = append(s.events, m)
	s.names = append(s.names, event)
	s.mu.Unlock()
	return nil
}

// Text and Data take the frames a stream sends, recorded as Emit records
// events: the stream's id in the data, and bytes as base64 in "d".
func (s *socket) Text(ctx context.Context, typ, id string, data any, control bool) error {
	b, _ := json.Marshal(data)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	m["id"] = id
	return s.Emit(ctx, typ, m, control)
}

func (s *socket) Data(ctx context.Context, id string, seq uint64, p []byte) error {
	return s.Emit(ctx, "stream_data", map[string]any{"id": id, "seq": seq, "d": base64.StdEncoding.EncodeToString(p)}, false)
}

// output is what stream id wrote, in order.
func (s *socket) output(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	type chunk struct {
		seq int
		d   []byte
	}
	var chunks []chunk
	for i, m := range s.events {
		if s.names[i] == "stream_data" && m["id"] == id {
			d, _ := base64.StdEncoding.DecodeString(m["d"].(string))
			chunks = append(chunks, chunk{int(m["seq"].(float64)), d})
		}
	}
	sort.Slice(chunks, func(a, b int) bool { return chunks[a].seq < chunks[b].seq })
	var out strings.Builder
	for _, c := range chunks {
		out.Write(c.d)
	}
	return out.String()
}

// last is the last event of a name for stream id, or nil.
func (s *socket) last(name, id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.events) - 1; i >= 0; i-- {
		if s.names[i] == name && s.events[i]["id"] == id {
			return s.events[i]
		}
	}
	return nil
}

func (s *socket) await(t *testing.T, name, id string, within time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if m := s.last(name, id); m != nil {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s for %s in %s; output so far: %q", name, id, within, s.output(id))
	return nil
}

func setup(t *testing.T) (*streams.Registry, *socket) {
	t.Helper()
	return setupNotices(t, false)
}

// setupNotices is setup, with the screen told of sessions when notices is true.
func setupNotices(t *testing.T, notices bool) (*streams.Registry, *socket) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Features = map[config.Feature]bool{config.FeatureTerminal: true}
	cfg.HideSessionNotices = !notices
	reg := streams.New()
	reg.SetConfig(func() config.Config { return cfg })
	Register(reg, func() config.Config { return cfg })
	sock := &socket{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		reg.Detach()
	})
	reg.Attach(ctx, sock)
	return reg, sock
}

func open(t *testing.T, reg *streams.Registry, id, kind string, params any) streams.OpenAnswer {
	t.Helper()
	raw, _ := json.Marshal(params)
	return reg.Open(streams.Open{ID: id, Kind: kind, User: streams.User{Name: "Anna"}, Params: raw, Window: streams.Window})
}

func send(reg *streams.Registry, id string, seq int, text string) {
	reg.Data(id, uint64(seq), []byte(text))
}

func TestTerminalRunsAShell(t *testing.T) {
	reg, sock := setup(t)
	if a := open(t, reg, "t1", "terminal", map[string]int{"cols": 100, "rows": 30}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	info := sock.await(t, "stream_info", "t1", 5*time.Second)
	acct, _ := Resolve(config.RunAsUser)
	if info["run_as"] != acct.Label() {
		t.Errorf("runs as %v, want %s", info["run_as"], acct.Label())
	}
	send(reg, "t1", 0, "echo hello-$((40+2)); stty size\n")
	send(reg, "t1", 1, "exit 3\n")
	closed := sock.await(t, "stream_close", "t1", 10*time.Second)
	if closed["exit_code"] != float64(3) || closed["code"] != "done" {
		t.Errorf("closed with %v", closed)
	}
	out := sock.output("t1")
	if !strings.Contains(out, "hello-42") || !strings.Contains(out, "30 100") {
		t.Errorf("output %q", out)
	}
	if closed["bytes_out"].(float64) < float64(len("hello-42")) {
		t.Errorf("bytes out %v", closed["bytes_out"])
	}
}

func TestTerminalEndsWhenClosed(t *testing.T) {
	reg, sock := setup(t)
	if a := open(t, reg, "t2", "terminal", nil); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "t2", 5*time.Second)
	send(reg, "t2", 0, "echo $$\n")
	time.Sleep(500 * time.Millisecond)
	reg.Close("t2", json.RawMessage(`{"code":"done"}`))
	for deadline := time.Now().Add(5 * time.Second); len(reg.List()) > 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(reg.List()); n != 0 {
		t.Fatalf("%d streams still open after ViaVeritas closed it", n)
	}
}

func TestCommandOutputAndExitCode(t *testing.T) {
	reg, sock := setup(t)
	if a := open(t, reg, "c1", "exec", map[string]any{"command": "echo out; echo err 1>&2; exit 4"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed := sock.await(t, "stream_close", "c1", 10*time.Second)
	if closed["exit_code"] != float64(4) {
		t.Errorf("closed with %v", closed)
	}
	if out := sock.output("c1"); !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") {
		t.Errorf("output %q", out)
	}
}

func TestCommandTimesOut(t *testing.T) {
	reg, sock := setup(t)
	started := time.Now()
	if a := open(t, reg, "c2", "exec", map[string]any{"command": "sleep 30", "timeout_seconds": 1}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed := sock.await(t, "stream_close", "c2", 10*time.Second)
	if closed["code"] != "timeout" || time.Since(started) > 8*time.Second {
		t.Errorf("closed with %v after %s", closed, time.Since(started))
	}
}

func TestRefusals(t *testing.T) {
	reg, _ := setup(t)
	if a := open(t, reg, "c3", "exec", map[string]any{"command": "  "}); a.OK || a.Code != streams.CodeUnavailable {
		t.Errorf("an empty command: %+v", a)
	}
	if a := open(t, reg, "c4", "exec", map[string]any{"command": strings.Repeat("x", MaxCommand+1)}); a.OK || a.Code != streams.CodeUnavailable {
		t.Errorf("a command too long: %+v", a)
	}
	for i := 0; i < MaxTerminals; i++ {
		if a := open(t, reg, fmt.Sprintf("t%d", 10+i), "terminal", nil); !a.OK {
			t.Fatalf("terminal %d: %+v", i, a)
		}
	}
	if a := open(t, reg, "t99", "terminal", nil); a.OK || a.Code != streams.CodeLimit {
		t.Errorf("one terminal too many: %+v", a)
	}
}

// The log, which everyone on the computer reads, says who ran what program as
// whom, never the command's text.
func TestTheLogNeverHoldsACommand(t *testing.T) {
	reg, sock := setup(t)
	var mu sync.Mutex
	var lines []string
	logx.SetSink(func(l string) {
		mu.Lock()
		lines = append(lines, l)
		mu.Unlock()
	})
	t.Cleanup(func() { logx.SetSink(nil) })
	if a := open(t, reg, "c5", "exec", map[string]any{"command": "TOKEN=hunter2 echo hunter2\necho more"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_close", "c5", 10*time.Second)
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(lines, "\n")
	if strings.Contains(all, "hunter2") || !strings.Contains(all, `ran "echo"`) || !strings.Contains(all, "c5") {
		t.Fatalf("log:\n%s", all)
	}
}

func TestEndSessionsEndsTerminalsAndCommands(t *testing.T) {
	reg, sock := setup(t)
	if a := open(t, reg, "t30", "terminal", nil); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	if a := open(t, reg, "c30", "exec", map[string]any{"command": "sleep 30"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "t30", 5*time.Second)
	EndSessions(reg)
	for _, id := range []string{"t30", "c30"} {
		if closed := sock.await(t, "stream_close", id, 5*time.Second); closed["code"] != streams.CodeEnded {
			t.Errorf("%s closed with %v", id, closed)
		}
	}
}

// A system session's PATH holds no folder another account may change.
func TestSystemPathLeavesOutOthersFolders(t *testing.T) {
	mine := t.TempDir()
	a := &Account{UID: 0, System: true}
	if a.trustsDir(mine) && os.Geteuid() != 0 {
		t.Fatal("root's PATH would take a folder of another account")
	}
	me := &Account{UID: uint32(os.Geteuid())}
	if !me.trustsDir(mine) {
		t.Fatal("the account's own folder was left out")
	}
	if err := os.Chmod(mine, 0o777); err != nil {
		t.Fatal(err)
	}
	if me.trustsDir(mine) {
		t.Fatal("a folder anyone may change was kept")
	}
}

// A person's PATH takes a folder their own group may write to (Homebrew's
// /opt/homebrew/bin, group admin), never one another group or everyone may,
// and a system session takes neither.
func TestPersonPathTakesTheirGroupsFolder(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	gid := info.Sys().(*syscall.Stat_t).Gid
	uid := uint32(os.Geteuid())
	inGroup := &Account{UID: uid, GID: gid + 1, Groups: []uint32{gid + 1, gid}}
	primary := &Account{UID: uid, GID: gid}
	outside := &Account{UID: uid, GID: gid + 1, Groups: []uint32{gid + 1}}
	system := &Account{UID: uid, GID: gid, Groups: []uint32{gid}, System: true}
	for _, c := range []struct {
		mode os.FileMode
		acct *Account
		want bool
		what string
	}{
		{0o755, outside, true, "a folder only its owner may change"},
		{0o775, inGroup, true, "a folder of a group the person is in"},
		{0o775, primary, true, "a folder of the person's own group"},
		{0o775, outside, false, "a folder of a group the person isn't in"},
		{0o775, system, false, "a group's folder in a system session"},
		{0o777, inGroup, false, "a folder anyone may change"},
		{0o757, inGroup, false, "a folder others may change"},
	} {
		if err := os.Chmod(dir, c.mode); err != nil {
			t.Fatal(err)
		}
		if got := c.acct.trustsDir(dir); got != c.want {
			t.Errorf("%s (%o): kept %v, want %v", c.what, c.mode, got, c.want)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("root owns the folder: another owner needs an account that isn't root")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	other := &Account{UID: uid + 1, GID: gid, Groups: []uint32{gid}}
	if other.trustsDir(dir) {
		t.Error("a folder another account owns was kept")
	}
}

// A shell or command that never started is never announced on the screen: it
// did nothing on this computer.
func TestWhatNeverStartedIsNeverAnnounced(t *testing.T) {
	reg, sock := setupNotices(t, true)
	resolve = func(runAs config.RunAs) (*Account, error) {
		a, err := Resolve(runAs)
		if err == nil {
			a.Shell = t.TempDir() + "/no-such-shell"
		}
		return a, err
	}
	t.Cleanup(func() { resolve = Resolve })
	before := len(said())

	if a := open(t, reg, "c40", "exec", map[string]any{"command": "echo hi"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed := sock.await(t, "stream_close", "c40", 10*time.Second)
	if closed["code"] != streams.CodeError || !strings.HasPrefix(fmt.Sprint(closed["message"]), "the command didn't start: ") {
		t.Errorf("command closed with %v", closed)
	}
	if a := open(t, reg, "t40", "terminal", nil); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed = sock.await(t, "stream_close", "t40", 10*time.Second)
	if closed["code"] != streams.CodeError || !strings.HasPrefix(fmt.Sprint(closed["message"]), "the shell didn't start: ") {
		t.Errorf("terminal closed with %v", closed)
	}
	if got := said(); len(got) != before {
		t.Errorf("the screen said %q of what never started", got[before:])
	}
}

// A command that runs is announced once it started, when the computer wants it said.
func TestACommandThatRunsIsAnnounced(t *testing.T) {
	reg, sock := setupNotices(t, true)
	before := len(said())
	if a := open(t, reg, "c41", "exec", map[string]any{"command": "exit 2"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	if closed := sock.await(t, "stream_close", "c41", 10*time.Second); closed["exit_code"] != float64(2) {
		t.Errorf("closed with %v", closed)
	}
	got := said()[before:]
	if len(got) != 1 || !strings.Contains(got[0], "ran a command on this computer") {
		t.Errorf("the screen said %q", got)
	}
}
