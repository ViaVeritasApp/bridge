//go:build darwin || linux

package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/streams"
)

// notices are what the screen would have said.
var notices struct {
	mu   sync.Mutex
	said []string
}

func TestMain(m *testing.M) {
	// A param's second lasts 20 ms here: an idle time of a minute is 1.2 s.
	aiSecond = 20 * time.Millisecond
	checkEvery = 50 * time.Millisecond
	announce = func(text string) {
		notices.mu.Lock()
		notices.said = append(notices.said, text)
		notices.mu.Unlock()
	}
	os.Exit(m.Run())
}

func said() []string {
	notices.mu.Lock()
	defer notices.mu.Unlock()
	return append([]string(nil), notices.said...)
}

// switches is a config the test changes while streams run.
type switches struct {
	mu  sync.Mutex
	cfg config.Config
}

func (s *switches) get() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *switches) set(fn func(*config.Config)) config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.cfg)
	return s.cfg
}

func setupAI(t *testing.T, features ...config.Feature) (*streams.Registry, *socket, *switches) {
	t.Helper()
	sw := &switches{cfg: config.Defaults()}
	sw.cfg.Features = map[config.Feature]bool{}
	for _, f := range features {
		sw.cfg.Features[f] = true
	}
	sw.cfg.HideSessionNotices = true
	runID.Add(1)
	reg := streams.New()
	reg.SetConfig(sw.get)
	Register(reg, sw.get)
	sock := &socket{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		reg.Detach()
	})
	reg.Attach(ctx, sock)
	return reg, sock, sw
}

// runID keeps session ids apart between runs of one test (-count): the
// sessions ended here are remembered for the package's life.
var runID atomic.Int64

func shellParams(session string, change func(m map[string]any)) map[string]any {
	m := map[string]any{
		"session_id": fmt.Sprint(session, "-", runID.Load()), "armed_by": "Anna Smith", "reason": "Fix the printer queue",
		"ends_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "window_seconds": 3000,
		"idle_seconds": 600, "max_output_bytes": 1 << 20,
	}
	if change != nil {
		change(m)
	}
	return m
}

func execParams(session, command string, timeout int) map[string]any {
	return map[string]any{"session_id": fmt.Sprint(session, "-", runID.Load()), "command": command, "timeout_seconds": timeout}
}

func awaitGone(t *testing.T, reg *streams.Registry, id string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		gone := true
		for _, s := range reg.List() {
			gone = gone && s.ID != id
		}
		if gone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s is still open", id)
}

func TestAISessionsNeedTheirFeature(t *testing.T) {
	reg, _, sw := setupAI(t, config.FeatureTerminal)
	if a := open(t, reg, "a1", streams.KindAIShell, shellParams("off-1", nil)); a.OK || a.Code != streams.CodeFeatureOff {
		t.Errorf("a shell with only terminal on: %+v", a)
	}
	if a := open(t, reg, "a2", streams.KindAIExec, execParams("off-1", "true", 5)); a.OK || a.Code != streams.CodeFeatureOff {
		t.Errorf("a command with only terminal on: %+v", a)
	}
	sw.set(func(c *config.Config) {
		c.Features[config.FeatureAISessions] = true
		c.RemotePaused = true
	})
	if a := open(t, reg, "a3", streams.KindAIShell, shellParams("off-1", nil)); a.OK || a.Code != streams.CodePaused {
		t.Errorf("a shell while paused: %+v", a)
	}
	sw.set(func(c *config.Config) {
		c.RemotePaused = false
		c.PortalFeatures = map[config.Feature]bool{config.FeatureAISessions: false}
	})
	if a := open(t, reg, "a4", streams.KindAIExec, execParams("off-1", "true", 5)); a.OK || a.Code != streams.CodeFeatureOff {
		t.Errorf("a command off in ViaVeritas: %+v", a)
	}
}

func TestAIShellRefusesBadParams(t *testing.T) {
	reg, _, _ := setupAI(t, config.FeatureAISessions)
	cases := map[string]func(map[string]any){
		"no session":    func(m map[string]any) { delete(m, "session_id") },
		"long window":   func(m map[string]any) { m["window_seconds"] = 4*3600 + 1 },
		"short idle":    func(m map[string]any) { m["idle_seconds"] = 59 },
		"large budget":  func(m map[string]any) { m["max_output_bytes"] = 32<<20 + 1 },
		"control chars": func(m map[string]any) { m["reason"] = "x\x1b]0;owned\x07" },
		"no end":        func(m map[string]any) { delete(m, "ends_at") },
		"bad end":       func(m map[string]any) { m["ends_at"] = "tomorrow" },
	}
	i := 0
	for name, change := range cases {
		i++
		if a := open(t, reg, fmt.Sprint("bad", i), streams.KindAIShell, shellParams("bad", change)); a.OK || a.Code != streams.CodeInvalid {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

func TestAIShellRunsAsATerminal(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	if a := open(t, reg, "s1", streams.KindAIShell, shellParams("run-1", nil)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	info := sock.await(t, "stream_info", "s1", 5*time.Second)
	acct, _ := Resolve(config.RunAsUser)
	if info["run_as"] != acct.Label() {
		t.Errorf("runs as %v, want %s", info["run_as"], acct.Label())
	}
	send(reg, "s1", 0, "echo hello-$((40+2)); stty size\n")
	send(reg, "s1", 1, "exit 3\n")
	closed := sock.await(t, "stream_close", "s1", 10*time.Second)
	if closed["exit_code"] != float64(3) || closed["code"] != streams.CodeDone {
		t.Errorf("closed with %v", closed)
	}
	if out := sock.output("s1"); !strings.Contains(out, "hello-42") || !strings.Contains(out, "40 120") {
		t.Errorf("output %q", out)
	}
}

func TestAIShellEndsWithItsWindow(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	started := time.Now()
	// 75 of the test's seconds: 1.5 s.
	if a := open(t, reg, "w1", streams.KindAIShell, shellParams("window-1", func(m map[string]any) { m["window_seconds"] = 75 })); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed := sock.await(t, "stream_close", "w1", 10*time.Second)
	if closed["code"] != streams.CodeWindow {
		t.Fatalf("closed with %v", closed)
	}
	if took := time.Since(started); took < 1400*time.Millisecond {
		t.Fatalf("closed after %s, before its window", took)
	}
}

// An extension moves the end of its window: the shell outlives the window it
// opened with, then ends at the new one.
func TestAIShellExtended(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	started := time.Now()
	// 50 of the test's seconds: 1 s.
	if a := open(t, reg, "x1", streams.KindAIShell, shellParams("extend-1", func(m map[string]any) { m["window_seconds"] = 50 })); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "x1", 5*time.Second)
	ext, _ := json.Marshal(map[string]any{"id": "x1", "ends_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "window_seconds": 125})
	HandleExtend(context.Background(), ext)
	HandleExtend(context.Background(), json.RawMessage(`{"id":"nobody","window_seconds":10}`))
	HandleExtend(context.Background(), json.RawMessage(`{"id":"x1","window_seconds":0}`))
	HandleExtend(context.Background(), json.RawMessage(`not json`))
	closed := sock.await(t, "stream_close", "x1", 10*time.Second)
	if closed["code"] != streams.CodeWindow {
		t.Fatalf("closed with %v", closed)
	}
	if took := time.Since(started); took < 2200*time.Millisecond {
		t.Fatalf("closed after %s, before its extended window", took)
	}
}

// Extensions that come together, with nobody taking them (the shell busy or
// gone), never hold up the socket's reader.
func TestExtendNeverBlocks(t *testing.T) {
	reg := streams.New()
	got := make(chan *streams.Stream, 1)
	reg.Handle("held", "", 0, func(s *streams.Stream) error {
		got <- s
		<-s.Context().Done()
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		reg.Detach()
	})
	reg.Attach(ctx, &socket{})
	if a := reg.Open(streams.Open{ID: "held-1", Kind: "held"}); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sh := &aiShell{last: new(atomic.Int64), extend: make(chan time.Duration, 1), stream: <-got}
	ai.mu.Lock()
	ai.shells["held-1"] = sh
	ai.mu.Unlock()
	t.Cleanup(func() {
		ai.mu.Lock()
		delete(ai.shells, "held-1")
		ai.mu.Unlock()
	})
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() { Extend("held-1", time.Duration(i+1)*time.Second, time.Time{}) })
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an extension blocked")
	}
	if len(sh.extend) != 1 {
		t.Fatalf("%d extensions waiting", len(sh.extend))
	}
}

func TestAIShellEndsPastItsBudget(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	if a := open(t, reg, "b1", streams.KindAIShell, shellParams("budget-1", func(m map[string]any) { m["max_output_bytes"] = 300 })); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "b1", 5*time.Second)
	send(reg, "b1", 0, "yes | head -c 5000\n")
	closed := sock.await(t, "stream_close", "b1", 10*time.Second)
	if closed["code"] != streams.CodeBudget {
		t.Fatalf("closed with %v", closed)
	}
	if closed["bytes_out"] != float64(300) || len(sock.output("b1")) != 300 {
		t.Fatalf("sent %v bytes (%d in data), want exactly the budget", closed["bytes_out"], len(sock.output("b1")))
	}
}

// Only input and ai_touch keep a shell alive: its own output doesn't.
func TestAIShellIdleAndTouch(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	// A minute of the test's: 1.2 s.
	if a := open(t, reg, "i1", streams.KindAIShell, shellParams("idle-1", func(m map[string]any) { m["idle_seconds"] = 60 })); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "i1", 5*time.Second)
	send(reg, "i1", 0, "while true; do echo busy; sleep 0.1; done\n")
	touch, _ := json.Marshal(map[string]string{"id": "i1"})
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		HandleTouch(context.Background(), touch)
		HandleTouch(context.Background(), json.RawMessage(`{"id":"nobody"}`))
		HandleTouch(context.Background(), json.RawMessage(`not json`))
	}
	if m := sock.last("stream_close", "i1"); m != nil {
		t.Fatalf("closed while touched: %v", m)
	}
	stopped := time.Now()
	closed := sock.await(t, "stream_close", "i1", 5*time.Second)
	if closed["code"] != streams.CodeIdle || !strings.Contains(closed["message"].(string), "a minute") {
		t.Fatalf("closed with %v", closed)
	}
	if took := time.Since(stopped); took < time.Second {
		t.Fatalf("idle after %s", took)
	}
	if !strings.Contains(sock.output("i1"), "busy") {
		t.Fatal("the shell wrote nothing, so its output proved nothing")
	}
}

func TestTheScreenSaysOncePerSession(t *testing.T) {
	reg, sock, sw := setupAI(t, config.FeatureAISessions)
	sw.set(func(c *config.Config) { c.HideSessionNotices = false })
	before := len(said())

	if a := open(t, reg, "n1", streams.KindAIShell, shellParams("notice-1", nil)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "n1", 5*time.Second)
	waitSaid(t, before+1)
	if got := said()[before]; !strings.Contains(got, "An AI assistant has a shell on this computer") ||
		!strings.Contains(got, "armed by Anna Smith: Fix the printer queue. Until ") {
		t.Fatalf("notice %q", got)
	}
	raw, _ := json.Marshal(map[string]string{"id": "n1", "code": "rehost"})
	reg.Close(raw)
	awaitGone(t, reg, "n1")

	// ViaVeritas opens the same session's shell again: nothing new is said.
	if a := open(t, reg, "n2", streams.KindAIShell, shellParams("notice-1", nil)); !a.OK {
		t.Fatalf("open again: %+v", a)
	}
	sock.await(t, "stream_info", "n2", 5*time.Second)
	time.Sleep(300 * time.Millisecond)
	if n := len(said()); n != before+1 {
		t.Fatalf("said %d times for one session: %q", n-before, said()[before:])
	}

	if a := open(t, reg, "n3", streams.KindAIShell, shellParams("notice-2", nil)); !a.OK {
		t.Fatalf("open another: %+v", a)
	}
	waitSaid(t, before+2)

	// With notices off, a new session is only logged.
	sw.set(func(c *config.Config) { c.HideSessionNotices = true })
	if a := open(t, reg, "n4", streams.KindAIShell, shellParams("notice-3", nil)); !a.OK {
		t.Fatalf("open with notices off: %+v", a)
	}
	sock.await(t, "stream_info", "n4", 5*time.Second)
	time.Sleep(300 * time.Millisecond)
	if n := len(said()); n != before+2 {
		t.Fatalf("said with notices off: %q", said()[before:])
	}
}

func waitSaid(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(said()) >= n {
			return
		}
	}
	t.Fatalf("said %d things, want %d", len(said()), n)
}

// Ending a session on this computer (End, as the dashboard does, or pausing)
// closes its shell with that code and keeps it from opening again.
func TestEndingASessionHere(t *testing.T) {
	reg, sock, sw := setupAI(t, config.FeatureAISessions)
	if a := open(t, reg, "e1", streams.KindAIShell, shellParams("end-1", nil)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "e1", 5*time.Second)
	var listed AISession
	for deadline := time.Now().Add(5 * time.Second); listed.SessionID == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, s := range reg.List() {
			if s.ID == "e1" && s.Detail != nil {
				_ = json.Unmarshal(s.Detail, &listed)
			}
		}
	}
	if !strings.HasPrefix(listed.SessionID, "end-1-") || listed.ArmedBy != "Anna Smith" || listed.Reason != "Fix the printer queue" || listed.EndsAt.IsZero() || listed.OpenedAt.IsZero() {
		t.Fatalf("listed as %+v", listed)
	}
	if a := open(t, reg, "e1-exec", streams.KindAIExec, execParams("end-1", "sleep 20", 30)); !a.OK {
		t.Fatalf("open a command: %+v", a)
	}
	sock.await(t, "stream_info", "e1-exec", 5*time.Second)

	if !reg.End("e1", streams.CodeEnded, "ended on the computer") {
		t.Fatal("End found nothing")
	}
	for _, id := range []string{"e1", "e1-exec"} {
		if closed := sock.await(t, "stream_close", id, 5*time.Second); closed["code"] != streams.CodeEnded {
			t.Fatalf("%s closed with %v", id, closed)
		}
	}
	awaitGone(t, reg, "e1")
	waitRefused(t, reg, "e2", "end-1")
	if a := open(t, reg, "e3", streams.KindAIExec, execParams("end-1", "true", 5)); a.OK || a.Code != streams.CodeEnded {
		t.Fatalf("a command after it was ended here: %+v", a)
	}

	if a := open(t, reg, "p1", streams.KindAIShell, shellParams("pause-1", nil)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	sock.await(t, "stream_info", "p1", 5*time.Second)
	if a := open(t, reg, "p2", streams.KindAIExec, execParams("pause-1", "sleep 20", 30)); !a.OK {
		t.Fatalf("open a command: %+v", a)
	}
	reg.Enforce(sw.set(func(c *config.Config) { c.RemotePaused = true }))
	for _, id := range []string{"p1", "p2"} {
		if closed := sock.await(t, "stream_close", id, 5*time.Second); closed["code"] != streams.CodePaused {
			t.Fatalf("%s closed with %v", id, closed)
		}
	}
	awaitGone(t, reg, "p1")
	sw.set(func(c *config.Config) { c.RemotePaused = false })
	waitRefused(t, reg, "p3", "pause-1")
	if a := open(t, reg, "p4", streams.KindAIShell, shellParams("pause-2", nil)); !a.OK {
		t.Fatalf("another session after resuming: %+v", a)
	}

	EndSessions(reg)
	if closed := sock.await(t, "stream_close", "p4", 5*time.Second); closed["code"] != streams.CodeEnded {
		t.Fatalf("changing the account closed it with %v", closed)
	}
}

// waitRefused opens id for session until it is refused as ended: the handler
// remembers the session as it returns, just after the stream closed.
func waitRefused(t *testing.T, reg *streams.Registry, id, session string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if endedAISession(fmt.Sprint(session, "-", runID.Load())) {
			break
		}
	}
	if a := open(t, reg, id, streams.KindAIShell, shellParams(session, nil)); a.OK || a.Code != streams.CodeEnded {
		t.Fatalf("%s opened again after it was ended here: %+v", session, a)
	}
}

func TestAICommands(t *testing.T) {
	reg, sock, _ := setupAI(t, config.FeatureAISessions)
	if a := open(t, reg, "x0", streams.KindAIExec, execParams("cmd-1", "true", 5)); a.OK || a.Code != streams.CodeUnavailable {
		t.Fatalf("a command of a session with no shell here: %+v", a)
	}
	if a := open(t, reg, "sh", streams.KindAIShell, shellParams("cmd-1", nil)); !a.OK {
		t.Fatalf("open the shell: %+v", a)
	}
	sock.await(t, "stream_info", "sh", 5*time.Second)
	if a := open(t, reg, "x1", streams.KindAIExec, execParams("cmd-1", "echo out; echo err 1>&2; exit 4", 10)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	closed := sock.await(t, "stream_close", "x1", 10*time.Second)
	if closed["exit_code"] != float64(4) {
		t.Errorf("closed with %v", closed)
	}
	if out := sock.output("x1"); !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") {
		t.Errorf("output %q", out)
	}

	started := time.Now()
	if a := open(t, reg, "x2", streams.KindAIExec, execParams("cmd-1", "sleep 30", 1)); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	if closed := sock.await(t, "stream_close", "x2", 10*time.Second); closed["code"] != streams.CodeTimeout || time.Since(started) > 8*time.Second {
		t.Errorf("closed with %v after %s", closed, time.Since(started))
	}

	session := fmt.Sprint("cmd-1-", runID.Load())
	for name, params := range map[string]map[string]any{
		"no timeout":       {"session_id": session, "command": "true"},
		"timeout too long": {"session_id": session, "command": "true", "timeout_seconds": 31},
		"no command":       {"session_id": session, "command": " ", "timeout_seconds": 5},
		"no session":       {"command": "true", "timeout_seconds": 5},
	} {
		if a := open(t, reg, "bad-"+name, streams.KindAIExec, params); a.OK || a.Code != streams.CodeInvalid {
			t.Errorf("%s: %+v", name, a)
		}
	}

	for i := 0; i < MaxAICommands; i++ {
		if a := open(t, reg, fmt.Sprint("l", i), streams.KindAIExec, execParams("cmd-1", "sleep 20", 30)); !a.OK {
			t.Fatalf("command %d: %+v", i, a)
		}
	}
	if a := open(t, reg, "l-over", streams.KindAIExec, execParams("cmd-1", "sleep 20", 30)); a.OK || a.Code != streams.CodeLimit {
		t.Errorf("one command too many: %+v", a)
	}
}
