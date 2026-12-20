package fileops

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/protocol"
	"bridge/internal/streams"
	"bridge/internal/terminal"
)

type event struct {
	name string
	data json.RawMessage
}

type socket struct {
	ch chan event
	// kept are the events next took that another stream's wait wants.
	mu   sync.Mutex
	kept []event
}

func (f *socket) Emit(_ context.Context, name string, data any, _ bool) error {
	b, _ := json.Marshal(data)
	f.ch <- event{name, b}
	return nil
}

// Text and Data take the frames a stream sends, recorded as Emit records
// events: the stream's id in the data, and bytes as base64 in "d".
func (f *socket) Text(ctx context.Context, typ, id string, data any, control bool) error {
	b, _ := json.Marshal(data)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	m["id"] = id
	return f.Emit(ctx, typ, m, control)
}

func (f *socket) Data(ctx context.Context, id string, seq uint64, p []byte) error {
	return f.Emit(ctx, "stream_data", map[string]any{"id": id, "seq": seq, "d": base64.StdEncoding.EncodeToString(p)}, false)
}

// next is the next event of that name for stream id, failing the test after
// two seconds. Events for other streams stay for their own waits.
func (f *socket) next(t *testing.T, name, id string) map[string]any {
	t.Helper()
	match := func(e event) (map[string]any, bool) {
		var m map[string]any
		_ = json.Unmarshal(e.data, &m)
		return m, e.name == name && m["id"] == id
	}
	f.mu.Lock()
	for i, e := range f.kept {
		if m, ok := match(e); ok {
			f.kept = append(f.kept[:i], f.kept[i+1:]...)
			f.mu.Unlock()
			return m
		}
	}
	f.mu.Unlock()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case e := <-f.ch:
			if m, ok := match(e); ok {
				return m
			}
			if e.name == "stream_data" || e.name == "stream_ack" {
				t.Errorf("%s on the socket: %s", e.name, e.data)
				continue
			}
			f.mu.Lock()
			f.kept = append(f.kept, e)
			f.mu.Unlock()
		case <-deadline:
			t.Fatalf("no %s for %s within two seconds", name, id)
		}
	}
}

func (f *socket) closed(t *testing.T, id string) string {
	t.Helper()
	m := f.next(t, "stream_close", id)
	code, _ := m["code"].(string)
	return code
}

// channel stands in for a stream's data channel: it keeps the pieces it is
// sent and acks each at once.
type channel struct {
	mu    sync.Mutex
	st    *streams.Stream
	got   bytes.Buffer
	bytes int64
	acks  []int64
}

func (c *channel) Send(binary bool, b []byte) error {
	c.mu.Lock()
	if !binary {
		var a streams.ChannelAck
		_ = json.Unmarshal(b, &a)
		c.acks = append(c.acks, a.Bytes)
		c.mu.Unlock()
		return nil
	}
	_, piece, err := streams.DecodePiece(b)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	c.got.Write(piece)
	c.bytes += int64(len(piece))
	all := c.bytes
	c.mu.Unlock()
	ack, _ := json.Marshal(streams.ChannelAck{T: "ack", Bytes: all})
	go c.st.FromChannel(false, ack)
	return nil
}

func (c *channel) received() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.String()
}

type browser struct {
	s    *Service
	reg  *streams.Registry
	sock *socket
	cfg  *atomic.Pointer[config.Config]
	runs atomic.Int32
}

func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	before := *v
	*v = d
	t.Cleanup(func() { *v = before })
}

// newBrowser is a Service with its streams on a registry of their own: the
// helper runs in this process, as the test's account.
func newBrowser(t *testing.T) *browser {
	t.Helper()
	b := &browser{reg: streams.New(), sock: &socket{ch: make(chan event, 4096)}, cfg: new(atomic.Pointer[config.Config])}
	on := filesOn()
	on.HideSessionNotices = true
	b.cfg.Store(&on)
	get := func() config.Config { return *b.cfg.Load() }
	b.s = New(get)
	b.s.aiWork = aiOpen
	b.s.resolve = func(config.RunAs) (*terminal.Account, error) { return &terminal.Account{Name: "tester"}, nil }
	b.s.run = func(ctx context.Context, req helperRequest, _ time.Duration) json.RawMessage {
		b.runs.Add(1)
		if req.session == nil {
			return okAnswer
		}
		raw, _ := json.Marshal(protocol.FilesAnswer{OK: true, Result: map[string]string{"account": req.session.account}})
		return raw
	}
	b.s.pipe = func(ctx context.Context, req helperRequest, in io.Reader, out io.Writer) error {
		if req.session == nil {
			t.Error("a file moved over a channel without its session")
		}
		head, _ := json.Marshal(req)
		var r io.Reader = bytes.NewReader(append(head, '\n'))
		if in != nil {
			r = io.MultiReader(r, in)
		}
		return ServeHelper(ctx, r, out)
	}
	b.reg.SetConfig(get)
	ctx, cancel := context.WithCancel(context.Background())
	b.reg.Attach(ctx, b.sock)
	t.Cleanup(func() {
		b.reg.Detach()
		cancel()
	})
	b.s.RegisterStreams(b.reg)
	return b
}

// open opens a file browser for user and waits until it is held.
func (b *browser) open(t *testing.T, id, user string) *session {
	t.Helper()
	if a := b.reg.Open(streams.Open{ID: id, Kind: streams.KindFiles, User: streams.User{ID: user, Name: "Tess"}}); !a.OK {
		t.Fatalf("open %s: %+v", id, a)
	}
	info := b.sock.next(t, "stream_info", id)
	if info["run_as"] != "tester" {
		t.Fatalf("stream_info %v", info)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if x := b.s.session(id); x != nil {
			return x
		}
	}
	t.Fatal("the file browser wasn't held")
	return nil
}

func member(op protocol.FileOp, args any, session string) json.RawMessage {
	a, _ := json.Marshal(args)
	raw, _ := json.Marshal(protocol.FilesRequest{Op: op, Args: a, SessionID: session})
	return raw
}

func ai(op protocol.FileOp, args any) json.RawMessage {
	a, _ := json.Marshal(args)
	raw, _ := json.Marshal(protocol.FilesRequest{Op: op, Args: a, AsAI: true, SessionID: aiSession})
	return raw
}

func TestMemberOpsNeedTheirSession(t *testing.T) {
	b := newBrowser(t)
	ctx := context.Background()
	stat := protocol.StatArgs{Path: "/"}
	if got := code(t, b.s.Files(ctx, member(protocol.FileStat, stat, ""))); got != codeUnavailable {
		t.Fatalf("no session: %q", got)
	}
	if got := code(t, b.s.Files(ctx, member(protocol.FileStat, stat, "nope"))); got != codeUnavailable {
		t.Fatalf("a session that isn't open: %q", got)
	}
	if b.runs.Load() != 0 {
		t.Fatal("an operation ran without its session")
	}

	x := b.open(t, "f1", "u1")
	x.last.Store(time.Now().Add(-time.Hour).UnixNano())
	raw, _ := b.s.Files(ctx, member(protocol.FileStat, stat, "f1")).(json.RawMessage)
	if !strings.Contains(string(raw), `"account":"tester"`) {
		t.Fatalf("answer %s: not run as the session's account", raw)
	}
	if time.Since(time.Unix(0, x.last.Load())) > time.Minute {
		t.Fatal("the operation didn't touch its session")
	}
	for _, op := range []protocol.FileOp{protocol.FileList, protocol.FileRead, protocol.FileFind, protocol.FileRoots, protocol.FileMkdir, protocol.FileMove, protocol.FileDelete} {
		if got := code(t, b.s.Files(ctx, member(op, stat, "f1"))); got != "ok" {
			t.Errorf("member %s: %q", op, got)
		}
	}
	for _, op := range []protocol.FileOp{protocol.FileWrite, protocol.FileEdit, protocol.FileGrep, protocol.FileAnalyse} {
		if got := code(t, b.s.Files(ctx, member(op, stat, "f1"))); got != protocol.CodeFileDenied {
			t.Errorf("member %s: %q", op, got)
		}
	}
	for _, op := range []protocol.FileOp{protocol.FileRoots, protocol.FileMkdir, protocol.FileMove, protocol.FileDelete} {
		if got := code(t, b.s.Files(ctx, ai(op, stat))); got != protocol.CodeFileDenied {
			t.Errorf("AI %s: %q", op, got)
		}
	}
	if got := code(t, b.s.Files(ctx, ai(protocol.FileStat, stat))); got != "ok" {
		t.Errorf("AI stat: %q", got)
	}

	b.reg.End("f1", streams.CodeEnded, "ended here")
	if got := code(t, b.s.Files(ctx, member(protocol.FileStat, stat, "f1"))); got != codeUnavailable {
		t.Fatalf("after it ended: %q", got)
	}
}

func TestAnOperationStopsWithItsSession(t *testing.T) {
	b := newBrowser(t)
	running := make(chan struct{})
	b.s.run = func(ctx context.Context, _ helperRequest, _ time.Duration) json.RawMessage {
		close(running)
		<-ctx.Done()
		return refuse(codeError, "it was stopped")
	}
	b.open(t, "f1", "u1")
	answer := make(chan string, 1)
	go func() {
		answer <- code(t, b.s.Files(context.Background(), member(protocol.FileFind, protocol.FindArgs{Root: "/"}, "f1")))
	}()
	<-running
	b.reg.End("f1", streams.CodeEnded, "ended here")
	select {
	case got := <-answer:
		if got != codeUnavailable {
			t.Fatalf("answer %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ending the session didn't stop its operation")
	}
}

func TestTransferWithASession(t *testing.T) {
	b := newBrowser(t)
	ctx := context.Background()
	tr := func(session string) json.RawMessage {
		raw, _ := json.Marshal(protocol.Transfer{ID: "t", Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceStorage, Path: "/etc/hosts", URL: "https://storage.example/x", SessionID: session})
		return raw
	}
	if got := code(t, b.s.Transfer(ctx, tr("nope"))); got != codeUnavailable {
		t.Fatalf("a session that isn't open: %q", got)
	}
	x := b.open(t, "f1", "u1")
	var busy int32
	want := x
	b.s.run = func(_ context.Context, req helperRequest, _ time.Duration) json.RawMessage {
		busy = x.busy.Load()
		if req.session != want {
			t.Error("the transfer didn't run as its session")
		}
		return okAnswer
	}
	x.last.Store(time.Now().Add(-time.Hour).UnixNano())
	if got := code(t, b.s.Transfer(ctx, tr("f1"))); got != "ok" {
		t.Fatalf("with its session: %q", got)
	}
	if busy != 1 || x.busy.Load() != 0 {
		t.Fatalf("busy %d while it ran, %d after", busy, x.busy.Load())
	}
	if time.Since(time.Unix(0, x.last.Load())) > time.Minute {
		t.Fatal("the transfer didn't touch its session")
	}
	want = nil
	if got := code(t, b.s.Transfer(ctx, tr(aiSession))); got != "ok" {
		t.Fatalf("an AI's: %q", got)
	}
	if got := code(t, b.s.Transfer(ctx, tr(""))); got != codeInvalid {
		t.Fatalf("without a session: %q", got)
	}
}

// Work of an AI session ended on the computer stops, and none starts again.
func TestAISessionEndedHere(t *testing.T) {
	b := newBrowser(t)
	ctx := context.Background()
	var ended atomic.Bool
	b.s.aiWork = func(id string) (string, string) {
		if ended.Load() {
			return codeEnded, "ended here"
		}
		return aiOpen(id)
	}
	if got := code(t, b.s.Files(ctx, json.RawMessage(`{"op":"stat","args":{"path":"/"},"as_ai":true}`))); got != codeInvalid {
		t.Fatalf("an AI's without its session: %q", got)
	}
	if got := code(t, b.s.Files(ctx, ai(protocol.FileStat, protocol.StatArgs{Path: "/"}))); got != "ok" {
		t.Fatalf("an AI's: %q", got)
	}

	running := make(chan struct{})
	b.s.run = func(ctx context.Context, _ helperRequest, _ time.Duration) json.RawMessage {
		close(running)
		<-ctx.Done()
		return refuse(codeError, "it was stopped")
	}
	answer := make(chan string, 1)
	go func() { answer <- code(t, b.s.Files(ctx, ai(protocol.FileFind, protocol.FindArgs{Root: "/"}))) }()
	<-running
	b.s.EndAISession("someone else's")
	select {
	case got := <-answer:
		t.Fatalf("another session's end stopped it: %q", got)
	case <-time.After(50 * time.Millisecond):
	}
	ended.Store(true)
	b.s.EndAISession(aiSession)
	select {
	case got := <-answer:
		if got != codeUnavailable {
			t.Fatalf("answer %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ending the AI session didn't stop its operation")
	}
	if got := code(t, b.s.Files(ctx, ai(protocol.FileStat, protocol.StatArgs{Path: "/"}))); got != codeUnavailable {
		t.Fatalf("after it ended: %q", got)
	}
	raw, _ := json.Marshal(protocol.Transfer{ID: "t", Direction: protocol.TransferFromBridge, Source: protocol.TransferSourceStorage, Path: "/etc/hosts", URL: "https://storage.example/x", SessionID: aiSession})
	if got := code(t, b.s.Transfer(ctx, raw)); got != codeUnavailable {
		t.Fatalf("a transfer after it ended: %q", got)
	}
}

func TestASessionIdlesAndEnds(t *testing.T) {
	shorten(t, &checkEvery, 5*time.Millisecond)
	shorten(t, &sessionIdle, 100*time.Millisecond)
	b := newBrowser(t)
	x := b.open(t, "f1", "u1")
	x.busy.Add(1)
	time.Sleep(250 * time.Millisecond)
	if b.s.session("f1") == nil {
		t.Fatal("it idled while a transfer ran")
	}
	x.busy.Add(-1)
	if got := b.sock.closed(t, "f1"); got != streams.CodeIdle {
		t.Fatalf("closed %q, want %q", got, streams.CodeIdle)
	}

	shorten(t, &sessionIdle, time.Hour)
	shorten(t, &sessionLongest, 50*time.Millisecond)
	b.open(t, "f2", "u1")
	if got := b.sock.closed(t, "f2"); got != streams.CodeTooLong {
		t.Fatalf("closed %q, want %q", got, streams.CodeTooLong)
	}
}

func TestASessionEndsWhenItsAccountGoes(t *testing.T) {
	b := newBrowser(t)
	x := b.open(t, "f1", "u1")
	b.s.resolve = func(config.RunAs) (*terminal.Account, error) { return &terminal.Account{Name: "someone-else"}, nil }
	var req helperRequest
	req.session = x
	if _, _, why := b.s.command(context.Background(), &req); why == nil || why.Code != codeUnavailable {
		t.Fatalf("refusal %+v", why)
	}
	if got := b.sock.closed(t, "f1"); got != streams.CodeEnded {
		t.Fatalf("closed %q", got)
	}
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (b *browser) openChild(t *testing.T, kind, id, user string, params any) streams.OpenAnswer {
	t.Helper()
	raw, _ := json.Marshal(params)
	return b.reg.Open(streams.Open{ID: id, Kind: kind, User: streams.User{ID: user}, Params: raw, P2P: true, Window: streams.Window})
}

// direct gives the open stream id its channel.
func (b *browser) direct(t *testing.T, id string) *channel {
	t.Helper()
	st := b.reg.Direct(id)
	if st == nil {
		t.Fatalf("%s isn't direct", id)
	}
	ch := &channel{st: st}
	st.UseChannel(ch)
	return ch
}

func TestTransfersBelongToTheirSession(t *testing.T) {
	shorten(t, &channelWait, time.Hour)
	b := newBrowser(t)
	get := func(parent string) protocol.FileGetParams {
		return protocol.FileGetParams{Path: "/etc/hosts", Parent: parent}
	}
	if a := b.openChild(t, streams.KindFileGet, "g0", "u1", get("f1")); a.OK || a.Code != codeUnavailable {
		t.Fatalf("no session: %+v", a)
	}
	b.open(t, "f1", "u1")
	if a := b.openChild(t, streams.KindFileGet, "g0", "u2", get("f1")); a.OK || a.Code != codeUnavailable {
		t.Fatalf("someone else's session: %+v", a)
	}
	if a := b.reg.Open(streams.Open{ID: "g0", Kind: streams.KindFileGet, User: streams.User{ID: "u1"}, Params: json.RawMessage(`{"path":"/x","parent":"f1"}`)}); a.OK || a.Code != streams.CodeInvalid {
		t.Fatalf("without p2p: %+v", a)
	}
	for _, p := range []protocol.FilePutParams{
		{Path: "/x", Size: -1, SHA256: sha(nil), Parent: "f1"},
		{Path: "/x", Size: protocol.PutMaxBytes + 1, SHA256: sha(nil), Parent: "f1"},
		{Path: "/x", SHA256: "abc", Parent: "f1"},
		{Path: "/x", SHA256: sha(nil), ExpectSHA256: "abc", Parent: "f1"},
		{Path: "", SHA256: sha(nil), Parent: "f1"},
	} {
		if a := b.openChild(t, streams.KindFilePut, "p0", "u1", p); a.OK || a.Code != streams.CodeInvalid {
			t.Fatalf("put %+v: %+v", p, a)
		}
	}
	for _, id := range []string{"g1", "g2"} {
		if a := b.openChild(t, streams.KindFileGet, id, "u1", get("f1")); !a.OK {
			t.Fatalf("%s: %+v", id, a)
		}
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		x := b.s.session("f1")
		x.mu.Lock()
		n := len(x.children)
		x.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d children", n)
		}
	}
	if a := b.openChild(t, streams.KindFileGet, "g3", "u1", get("f1")); a.OK || a.Code != codeLimit {
		t.Fatalf("a third: %+v", a)
	}

	b.reg.End("f1", streams.CodeEnded, "ended here")
	for _, id := range []string{"g1", "g2"} {
		if got := b.sock.closed(t, id); got != streams.CodeEnded {
			t.Fatalf("%s closed %q with its session", id, got)
		}
	}
}

func TestATransferWithoutAChannel(t *testing.T) {
	shorten(t, &channelWait, 50*time.Millisecond)
	b := newBrowser(t)
	b.open(t, "f1", "u1")
	b.openChild(t, streams.KindFileGet, "g1", "u1", protocol.FileGetParams{Path: "/etc/hosts", Parent: "f1"})
	if got := b.sock.closed(t, "g1"); got != streams.CodeNoChannel {
		t.Fatalf("closed %q", got)
	}
}

func TestFileGet(t *testing.T) {
	b := newBrowser(t)
	x := b.open(t, "f1", "u1")
	dir := tempDir(t)
	path := filepath.Join(dir, "big.bin")
	data := bytes.Repeat([]byte("0123456789abcdef"), 40_000) // past the window: acks let it go on
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	x.last.Store(time.Now().Add(-time.Hour).UnixNano())
	b.openChild(t, streams.KindFileGet, "g1", "u1", protocol.FileGetParams{Path: path, Parent: "f1"})
	ch := b.direct(t, "g1")
	m := b.sock.next(t, "stream_close", "g1")
	if m["code"] != streams.CodeDone || m["bytes_out"] != float64(len(data)) {
		t.Fatalf("close %v", m)
	}
	if ch.received() != string(data) {
		t.Fatalf("received %d bytes, want %d", len(ch.received()), len(data))
	}
	if time.Since(time.Unix(0, x.last.Load())) > time.Minute {
		t.Fatal("the transfer didn't touch its session")
	}

	if err := os.Symlink(path, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, code string }{
		{dir, protocol.CodeFileDenied},
		{filepath.Join(dir, "link"), protocol.CodeFileSymlink},
		{filepath.Join(dir, "missing"), protocol.CodeFileNotFound},
	} {
		b.openChild(t, streams.KindFileGet, "g2", "u1", protocol.FileGetParams{Path: c.path, Parent: "f1"})
		b.direct(t, "g2")
		if got := b.sock.closed(t, "g2"); got != c.code {
			t.Fatalf("%s: closed %q, want %q", c.path, got, c.code)
		}
	}
}

// sendFile writes data to the stream as the browser would, waiting for the
// bridge's acks to make room.
func sendFile(t *testing.T, st *streams.Stream, ch *channel, data []byte) {
	t.Helper()
	var seq uint32
	var sent int64
	for len(data) > 0 {
		for {
			ch.mu.Lock()
			acked := int64(0)
			if n := len(ch.acks); n > 0 {
				acked = ch.acks[n-1]
			}
			ch.mu.Unlock()
			if sent-acked+streams.ChunkSize <= streams.Window {
				break
			}
			if st.Context().Err() != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
		n := min(len(data), streams.ChunkSize)
		st.FromChannel(true, streams.EncodePiece(seq, data[:n]))
		seq++
		sent += int64(n)
		data = data[n:]
	}
}

func TestFilePut(t *testing.T) {
	b := newBrowser(t)
	b.open(t, "f1", "u1")
	dir := tempDir(t)
	path := filepath.Join(dir, "up.bin")
	data := bytes.Repeat([]byte("upload!"), 100_000)
	put := func(id string, p protocol.FilePutParams, body []byte) string {
		t.Helper()
		p.Parent = "f1"
		if a := b.openChild(t, streams.KindFilePut, id, "u1", p); !a.OK {
			t.Fatalf("open %s: %+v", id, a)
		}
		ch := b.direct(t, id)
		go sendFile(t, b.reg.Direct(id), ch, body)
		return b.sock.closed(t, id)
	}

	if got := put("p1", protocol.FilePutParams{Path: path, Size: int64(len(data)), SHA256: sha(data)}, data); got != streams.CodeDone {
		t.Fatalf("closed %q", got)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
		t.Fatalf("wrote %d bytes, want %d", len(got), len(data))
	}

	if got := put("p2", protocol.FilePutParams{Path: path, Size: 3, SHA256: sha([]byte("new"))}, []byte("new")); got != protocol.CodeFileExists {
		t.Fatalf("over a file without its SHA-256: %q", got)
	}
	other := filepath.Join(dir, "other.bin")
	if got := put("p3", protocol.FilePutParams{Path: other, Size: 3, SHA256: sha([]byte("abc"))}, []byte("abd")); got != protocol.CodeTransferChecksum {
		t.Fatalf("bytes that aren't the file's: %q", got)
	}
	if _, err := os.Lstat(other); !os.IsNotExist(err) {
		t.Fatal("a file whose bytes didn't match was put in place")
	}
	if got := put("p4", protocol.FilePutParams{Path: path, Size: 3, SHA256: sha([]byte("new")), ExpectSHA256: sha(data)}, []byte("new")); got != streams.CodeDone {
		t.Fatalf("replacing: %q", got)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("replaced with %q", got)
	}
	empty := filepath.Join(dir, "empty")
	if got := put("p5", protocol.FilePutParams{Path: empty, SHA256: sha(nil)}, nil); got != streams.CodeDone {
		t.Fatalf("an empty file: %q", got)
	}
	if info, err := os.Stat(empty); err != nil || info.Size() != 0 {
		t.Fatalf("empty file: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".vv-") {
			t.Fatalf("a temporary file was left: %s", e.Name())
		}
	}
}

func TestFilePutLosesItsChannel(t *testing.T) {
	b := newBrowser(t)
	b.open(t, "f1", "u1")
	dir := tempDir(t)
	path := filepath.Join(dir, "half.bin")
	b.openChild(t, streams.KindFilePut, "p1", "u1", protocol.FilePutParams{Path: path, Size: 1 << 20, SHA256: sha(nil), Parent: "f1"})
	ch := b.direct(t, "p1")
	st := b.reg.Direct("p1")
	st.FromChannel(true, streams.EncodePiece(0, []byte("half")))
	time.Sleep(20 * time.Millisecond)
	st.LeaveChannel(ch)
	if got := b.sock.closed(t, "p1"); got != streams.CodeChannelLost {
		t.Fatalf("closed %q", got)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		entries, _ := os.ReadDir(dir)
		if len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("left behind: %v", entries[0].Name())
		}
	}
}

func TestGetFramesThroughTheHelper(t *testing.T) {
	path := filepath.Join(tempDir(t), "f")
	data := bytes.Repeat([]byte("x"), 3*streams.ChunkSize+7)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(helperRequest{Get: &protocol.FileGetParams{Path: path}})
	var out bytes.Buffer
	if err := ServeHelper(context.Background(), bytes.NewReader(append(req, '\n')), &out); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	frames := 0
	answer, err := readFrames(bufio.NewReader(&out), func(b []byte) error {
		frames++
		got.Write(b)
		return nil
	})
	if err != nil || !bytes.Equal(got.Bytes(), data) || frames != 4 {
		t.Fatalf("%d frames, %d bytes: %v", frames, got.Len(), err)
	}
	var a struct {
		OK     bool      `json:"ok"`
		Result GetResult `json:"result"`
	}
	if json.Unmarshal(answer, &a) != nil || !a.OK || a.Result.Size != int64(len(data)) {
		t.Fatalf("answer %s", answer)
	}
}

func TestPutThroughTheHelper(t *testing.T) {
	path := filepath.Join(tempDir(t), "f")
	body := []byte("the file's bytes")
	req, _ := json.Marshal(helperRequest{Put: &protocol.FilePutParams{Path: path, Size: int64(len(body)), SHA256: strings.ToUpper(sha(body))}})
	in := io.MultiReader(bytes.NewReader(append(req, '\n')), bytes.NewReader(body), strings.NewReader("past its size"))
	var out bytes.Buffer
	if err := ServeHelper(context.Background(), in, &out); err != nil {
		t.Fatal(err)
	}
	var a struct {
		OK     bool               `json:"ok"`
		Result protocol.PutResult `json:"result"`
	}
	if json.Unmarshal(out.Bytes(), &a) != nil || !a.OK || !a.Result.Created || a.Result.SHA256 != sha(body) {
		t.Fatalf("answer %s", out.String())
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, body) {
		t.Fatalf("wrote %q", got)
	}
}

func TestSpawnPipeRunsTheHelper(t *testing.T) {
	s := spawnable(t)
	path := filepath.Join(tempDir(t), "f")
	body := bytes.Repeat([]byte("spawned "), 10_000)
	var out bytes.Buffer
	err := s.spawnPipe(context.Background(), helperRequest{Put: &protocol.FilePutParams{Path: path, Size: int64(len(body)), SHA256: sha(body)}}, bytes.NewReader(body), &out)
	if err != nil || !strings.Contains(out.String(), `"ok":true`) {
		t.Fatalf("put: %v %s", err, out.String())
	}
	out.Reset()
	if err := s.spawnPipe(context.Background(), helperRequest{Get: &protocol.FileGetParams{Path: path}}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if _, err := readFrames(bufio.NewReader(&out), func(b []byte) error { got.Write(b); return nil }); err != nil || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("get: %v, %d bytes", err, got.Len())
	}
}
