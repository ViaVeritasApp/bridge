package fileops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/protocol"
	"bridge/internal/terminal"
)

func filesOn() config.Config {
	return config.Config{}.WithFeature(config.FeatureFilesRemote, true)
}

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

// aiSession is the AI session aiOpen says is open.
const aiSession = "ai-1"

func aiOpen(id string) (string, string) {
	if id == aiSession {
		return "", ""
	}
	return codeUnavailable, "not open"
}

// testService answers every request with ok after run is let go.
func testService(cfg *atomic.Pointer[config.Config], run func(ctx context.Context) json.RawMessage) *Service {
	s := New(func() config.Config { return *cfg.Load() })
	s.aiWork = aiOpen
	s.run = func(ctx context.Context, _ helperRequest, _ time.Duration) json.RawMessage { return run(ctx) }
	return s
}

func code(t *testing.T, answer any) string {
	t.Helper()
	raw, ok := answer.(json.RawMessage)
	if !ok {
		t.Fatalf("answer %T", answer)
	}
	var a struct {
		OK   bool   `json:"ok"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("unreadable answer %s", raw)
	}
	if a.OK {
		return "ok"
	}
	return a.Code
}

var okAnswer = json.RawMessage(`{"ok":true,"result":{}}`)

func statRequest() json.RawMessage {
	return json.RawMessage(`{"op":"stat","args":{"path":"/etc/hosts"},"as_ai":true,"session_id":"` + aiSession + `"}`)
}

func transferRequest() json.RawMessage {
	b, _ := json.Marshal(protocol.Transfer{ID: "t1", Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceStorage, Path: "/etc/hosts", URL: "https://storage.example/x", SessionID: aiSession})
	return b
}

func TestGates(t *testing.T) {
	var cfg atomic.Pointer[config.Config]
	s := testService(&cfg, func(context.Context) json.RawMessage { return okAnswer })
	ctx := context.Background()

	off := config.Config{}
	paused := filesOn()
	paused.RemotePaused = true
	portalOff, _ := filesOn().WithPortalFeatures(map[config.Feature]bool{config.FeatureFilesRemote: false})
	for _, c := range []struct {
		name string
		cfg  config.Config
		want string
	}{{"off here", off, codeFeatureOff}, {"paused", paused, codePaused}, {"off in ViaVeritas", portalOff, codeFeatureOff}, {"on", filesOn(), "ok"}} {
		cfg.Store(&c.cfg)
		if got := code(t, s.Files(ctx, statRequest())); got != c.want {
			t.Errorf("%s: files %q, want %q", c.name, got, c.want)
		}
		if got := code(t, s.Transfer(ctx, transferRequest())); got != c.want {
			t.Errorf("%s: transfer %q, want %q", c.name, got, c.want)
		}
	}

	if got := code(t, s.Files(ctx, json.RawMessage(`{"op":"put","args":{}}`))); got != codeInvalid {
		t.Errorf("put: %q", got)
	}
	big, _ := json.Marshal(protocol.FilesRequest{Op: protocol.FileWrite, Args: json.RawMessage(`{"content":"` + strings.Repeat("a", MaxArgs) + `"}`), AsAI: true})
	if got := code(t, s.Files(ctx, big)); got != codeInvalid {
		t.Errorf("args over MaxArgs: %q", got)
	}
	if got := code(t, s.Files(ctx, json.RawMessage(`{"op":"list","args":{"path":"/"},"as_ai":true}`))); got != codeInvalid {
		t.Errorf("list for an AI: %q", got)
	}
	if got := code(t, s.Files(ctx, json.RawMessage(`{"op":"list","args":{"path":"/"}}`))); got != codeUnavailable {
		t.Errorf("list for a member without a file browser: %q", got)
	}
	if got := code(t, s.Files(ctx, json.RawMessage(`[1]`))); got != codeInvalid {
		t.Errorf("unreadable: %q", got)
	}
	if got := code(t, s.Transfer(ctx, json.RawMessage(`{"id":"t","direction":"up"}`))); got != codeInvalid {
		t.Errorf("unknown direction: %q", got)
	}
}

func TestLimits(t *testing.T) {
	var cfg atomic.Pointer[config.Config]
	on := filesOn()
	cfg.Store(&on)
	release := make(chan struct{})
	var started atomic.Int32
	s := testService(&cfg, func(context.Context) json.RawMessage {
		started.Add(1)
		<-release
		return okAnswer
	})
	ctx := context.Background()

	var wg sync.WaitGroup
	answers := make(chan string, MaxOps+MaxTransfers)
	for range MaxOps {
		wg.Go(func() { answers <- code(t, s.Files(ctx, statRequest())) })
	}
	for range MaxTransfers {
		wg.Go(func() { answers <- code(t, s.Transfer(ctx, transferRequest())) })
	}
	deadline := time.Now().Add(5 * time.Second)
	for started.Load() < MaxOps+MaxTransfers && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := code(t, s.Files(ctx, statRequest())); got != codeLimit {
		t.Errorf("one operation too many: %q", got)
	}
	if got := code(t, s.Transfer(ctx, transferRequest())); got != codeLimit {
		t.Errorf("one transfer too many: %q", got)
	}
	close(release)
	wg.Wait()
	close(answers)
	for got := range answers {
		if got != "ok" {
			t.Errorf("a running one answered %q", got)
		}
	}
	if got := code(t, s.Files(ctx, statRequest())); got != "ok" {
		t.Errorf("after they ended: %q", got)
	}
}

func TestEnforceStopsWhatRuns(t *testing.T) {
	var cfg atomic.Pointer[config.Config]
	on := filesOn()
	cfg.Store(&on)
	running := make(chan struct{})
	s := testService(&cfg, func(ctx context.Context) json.RawMessage {
		close(running)
		<-ctx.Done()
		return refuse(codeError, "it was stopped")
	})
	answer := make(chan string, 1)
	go func() { answer <- code(t, s.Transfer(context.Background(), transferRequest())) }()
	<-running
	paused := on
	paused.RemotePaused = true
	s.Enforce(on, on)
	s.Enforce(on, paused)
	select {
	case got := <-answer:
		if got != codePaused {
			t.Fatalf("answer %q, want %q", got, codePaused)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pausing didn't stop the transfer")
	}
}

func TestNoAccount(t *testing.T) {
	var cfg atomic.Pointer[config.Config]
	on := filesOn()
	cfg.Store(&on)
	s := New(func() config.Config { return *cfg.Load() })
	s.aiWork = aiOpen
	noAccount := errors.New("the account couldn't be read")
	s.resolve = func() (*terminal.Account, error) { return nil, noAccount }
	s.program = func() (string, []string, error) {
		t.Fatal("the helper started with no account to run it as")
		return "", nil, nil
	}
	raw, _ := s.Files(context.Background(), statRequest()).(json.RawMessage)
	var a protocol.FilesAnswer
	if err := json.Unmarshal(raw, &a); err != nil || a.OK || a.Code != protocol.CodeFileDenied || a.Message != noAccount.Error() {
		t.Fatalf("answer %s", raw)
	}
}

// helperArgs runs this test binary as the helper (TestHelperProcess).
func helperArgs() (string, []string, error) {
	return os.Args[0], []string{"-test.run=^TestHelperProcess$", "--", HelperCommand}, nil
}

func TestHelperProcess(t *testing.T) {
	args := os.Args
	for i, a := range args {
		if a == "--" && i+1 < len(args) && args[i+1] == HelperCommand {
			if err := RunHelper(); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
}

// spawnable: the helper starts as this test's own account, so as nobody else.
func spawnable(t *testing.T) *Service {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("starts the helper only where the account it runs as is the test's own")
	}
	on := filesOn()
	s := New(func() config.Config { return on })
	s.aiWork = aiOpen
	s.program = helperArgs
	return s
}

func TestSpawnRunsTheHelper(t *testing.T) {
	s := spawnable(t)
	dir := tempDir(t)
	path := filepath.Join(dir, "x")
	if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(protocol.StatArgs{Path: path})
	req, _ := json.Marshal(protocol.FilesRequest{Op: protocol.FileStat, Args: args, AsAI: true, SessionID: aiSession})
	raw, _ := s.Files(context.Background(), req).(json.RawMessage)
	var a struct {
		OK     bool                `json:"ok"`
		Result protocol.StatResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || !a.OK || a.Result.Size != 3 {
		t.Fatalf("answer %s", raw)
	}

	b, _ := json.Marshal(protocol.Transfer{ID: "t", Direction: protocol.TransferToBridge, Source: protocol.TransferSourceLink, Path: path, URL: "http://example.com", SessionID: aiSession})
	if got := code(t, s.Transfer(context.Background(), b)); got != codeInvalid {
		t.Fatalf("an http transfer through the helper: %q", got)
	}
}

func TestSpawnTimesOut(t *testing.T) {
	s := spawnable(t)
	s.program = func() (string, []string, error) { return "/bin/sleep", []string{"30"}, nil }
	start := time.Now()
	answer := s.spawn(context.Background(), helperRequest{Op: protocol.FileStat}, 200*time.Millisecond)
	if got := code(t, answer); got != codeTimeout {
		t.Fatalf("answer %q", got)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the helper wasn't killed at its timeout")
	}
}

func TestSpawnFailureIsAnError(t *testing.T) {
	s := spawnable(t)
	s.program = func() (string, []string, error) { return "/bin/sh", []string{"-c", "echo oops >&2; exit 3"}, nil }
	if got := code(t, s.spawn(context.Background(), helperRequest{Op: protocol.FileStat}, 5*time.Second)); got != codeError {
		t.Fatalf("answer %q", got)
	}
	s.program = func() (string, []string, error) { return "", nil, errors.New("no program") }
	if got := code(t, s.spawn(context.Background(), helperRequest{Op: protocol.FileStat}, time.Second)); got != codeError {
		t.Fatalf("answer %q", got)
	}
}

func TestLastLineAndCapped(t *testing.T) {
	if got := string(lastLine([]byte("noise\n{\"ok\":true}\n\n"))); got != `{"ok":true}` {
		t.Fatalf("lastLine %q", got)
	}
	c := &capped{max: 4}
	if n, _ := c.Write([]byte("abcdef")); n != 6 || c.buf.String() != "abcd" || !c.over {
		t.Fatalf("capped %q over=%v", c.buf.String(), c.over)
	}
}

func TestTransferTimeout(t *testing.T) {
	if got := transferTimeout(protocol.Transfer{Direction: protocol.TransferToBridge, Size: 10, SHA256: "x"}); got != time.Minute {
		t.Errorf("small: %s", got)
	}
	if got := transferTimeout(protocol.Transfer{Direction: protocol.TransferToBridge, Size: protocol.PutMaxBytes, SHA256: "x"}); got <= time.Minute || got > maxTransferTime {
		t.Errorf("large: %s", got)
	}
	if got := transferTimeout(protocol.Transfer{Direction: protocol.TransferFromBridge}); got != maxTransferTime {
		t.Errorf("unknown size: %s", got)
	}
}
