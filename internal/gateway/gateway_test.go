package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"bridge/internal/config"
	"bridge/internal/heartbeat"
	"bridge/internal/protocol"
)

// fakeGateway accepts the bridge as bridge-gateway does and hands each
// connection, past hello, to the test.
type fakeGateway struct {
	t       *testing.T
	srv     *httptest.Server
	refuse  atomic.Bool
	welcome func() protocol.Welcome
	conns   chan *peer
	hellos  atomic.Int64
	auth    atomic.Value
}

// peer is the gateway's side of one connection.
type peer struct {
	ws     *websocket.Conn
	hello  protocol.Message
	frames chan frame
	at     time.Time
}

type frame struct {
	binary bool
	b      []byte
}

func newGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{t: t, conns: make(chan *peer, 8)}
	g.welcome = func() protocol.Welcome {
		return protocol.Welcome{ConnID: "0193f6a1-5555-7000-8000-000000000001", Protocol: protocol.Version, HeartbeatSeconds: 30}
	}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.auth.Store(r.Header.Get("Authorization"))
		if r.URL.Path != protocol.ConnectPath {
			http.NotFound(w, r)
			return
		}
		if g.refuse.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthorized"}`))
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol.Subprotocol}})
		if err != nil {
			return
		}
		ctx := context.Background()
		_, b, err := ws.Read(ctx)
		if err != nil {
			return
		}
		g.hellos.Add(1)
		hello, err := protocol.Decode(b)
		if err != nil {
			t.Errorf("hello: %v", err)
			return
		}
		p := &peer{ws: ws, hello: hello, frames: make(chan frame, 64), at: time.Now()}
		data, _ := protocol.Marshal(g.welcome())
		w1, _ := protocol.Encode(protocol.Message{Type: protocol.TypeWelcome, Data: data})
		if ws.Write(ctx, websocket.MessageText, w1) != nil {
			return
		}
		g.conns <- p
		for {
			typ, b, err := ws.Read(ctx)
			if err != nil {
				close(p.frames)
				return
			}
			p.frames <- frame{binary: typ == websocket.MessageBinary, b: b}
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) url() string { return "ws" + strings.TrimPrefix(g.srv.URL, "http") }

func (g *fakeGateway) next(t *testing.T) *peer {
	t.Helper()
	select {
	case p := <-g.conns:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge didn't connect")
		return nil
	}
}

func (p *peer) send(t *testing.T, m protocol.Message) {
	t.Helper()
	b, err := protocol.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ws.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// expect waits for the first text frame of type typ (and event, when given),
// passing over the others.
func (p *peer) expect(t *testing.T, typ, event string) protocol.Message {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-p.frames:
			if !ok {
				t.Fatalf("the connection closed while waiting for %s", typ)
			}
			if f.binary {
				continue
			}
			m, err := protocol.Decode(f.b)
			if err != nil {
				t.Fatalf("the bridge sent a frame the gateway can't read: %v (%s)", err, f.b)
			}
			if m.Type == typ && (event == "" || m.Event == event) {
				return m
			}
		case <-deadline:
			t.Fatalf("no %s %s from the bridge", typ, event)
		}
	}
}

func (p *peer) expectBinary(t *testing.T) protocol.Data {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-p.frames:
			if !ok {
				t.Fatal("the connection closed while waiting for data")
			}
			if !f.binary {
				continue
			}
			d, err := protocol.DecodeData(f.b)
			if err != nil {
				t.Fatalf("binary frame: %v", err)
			}
			return d
		case <-deadline:
			t.Fatal("no binary frame from the bridge")
		}
	}
}

// paired saves a paired config that connects to gw, and runs the bridge's
// side until the test ends.
func paired(t *testing.T, gw string) *config.Live {
	t.Helper()
	config.SetPath(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPath("") })
	cfg := config.Defaults()
	cfg.BridgeID, cfg.ClientID, cfg.ClientSecret, cfg.GatewayURL = "b1", "id", "secret", gw
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return config.NewLive(cfg)
}

func run(t *testing.T, live *config.Live) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, live)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The bridge signs in with its credentials, says hello, and heartbeats at once
// after the welcome; the answer is taken in.
func TestHelloThenHeartbeat(t *testing.T) {
	g := newGateway(t)
	live := paired(t, g.url())
	beats := make(chan heartbeat.Answer, 4)
	OnHeartbeat(func(a heartbeat.Answer) { beats <- a })
	t.Cleanup(func() { OnHeartbeat(nil) })
	run(t, live)

	p := g.next(t)
	if got := g.auth.Load(); got != "id:secret" {
		t.Fatalf("Authorization %q", got)
	}
	if p.ws.Subprotocol() != protocol.Subprotocol {
		t.Fatalf("subprotocol %q", p.ws.Subprotocol())
	}
	var hello protocol.Hello
	if p.hello.Type != protocol.TypeHello || json.Unmarshal(p.hello.Data, &hello) != nil || hello.Protocol != protocol.Version || hello.OS == "" || hello.Arch == "" {
		t.Fatalf("hello %+v", p.hello)
	}

	hb := p.expect(t, protocol.TypeHeartbeat, "")
	if _, ok := protocol.ParseUUID(hb.ID); !ok {
		t.Fatalf("heartbeat id %q", hb.ID)
	}
	var body map[string]any
	if json.Unmarshal(hb.Data, &body) != nil || body["protocol"] != float64(protocol.Version) {
		t.Fatalf("heartbeat data %s", hb.Data)
	}
	p.send(t, protocol.Message{Type: protocol.TypeHeartbeatAnswer, ID: hb.ID, Data: json.RawMessage(`{"signing_key":"k9","portal_features":{"files":true}}`)})
	select {
	case a := <-beats:
		if !a.OK {
			t.Fatalf("answer %+v", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat's answer wasn't taken")
	}
	if config.LoadOrDefaults().SigningKey != "k9" {
		t.Fatal("the signing key wasn't kept")
	}
	if s := CurrentStatus(); !s.Connected || s.Since == "" {
		t.Fatalf("status %+v", s)
	}
}

// A heartbeat answered `retry` is sent again after after_ms, not at once.
func TestHeartbeatRetryWaits(t *testing.T) {
	g := newGateway(t)
	g.welcome = func() protocol.Welcome {
		return protocol.Welcome{ConnID: "c", Protocol: protocol.Version, HeartbeatSeconds: 300}
	}
	run(t, paired(t, g.url()))
	p := g.next(t)
	hb := p.expect(t, protocol.TypeHeartbeat, "")
	p.send(t, protocol.Message{Type: protocol.TypeHeartbeatAnswer, ID: hb.ID, Error: &protocol.Error{Code: protocol.ErrRetry, AfterMS: 400}})
	start := time.Now()
	again := p.expect(t, protocol.TypeHeartbeat, "")
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Fatalf("the heartbeat came again after %s", waited)
	}
	if again.ID == hb.ID {
		t.Fatal("the heartbeat kept its id")
	}
}

// The welcome's gateway_url is kept for the next connection; one that leaves
// wss:// isn't.
func TestWelcomeGatewayURLIsKept(t *testing.T) {
	g := newGateway(t)
	other := newGateway(t)
	g.welcome = func() protocol.Welcome {
		return protocol.Welcome{ConnID: "c", Protocol: protocol.Version, GatewayURL: other.url() + "/"}
	}
	run(t, paired(t, g.url()))
	g.next(t)
	eventually(t, "the welcome's gateway_url kept", func() bool { return config.LoadOrDefaults().GatewayURL == other.url() })

	cfg := config.LoadOrDefaults()
	cfg.GatewayURL = "wss://bridges.example"
	keepGatewayURL(cfg, "ws://bridges.example")
	keepGatewayURL(cfg, "wss://user:pw@bridges.example")
	if got := config.LoadOrDefaults().GatewayURL; got != other.url() {
		t.Fatalf("gateway_url became %q", got)
	}
}

// Asks are answered by their handler, or with unknown_event; the bridge's own
// asks wait for their answer; sends need none.
func TestAsksBothWays(t *testing.T) {
	g := newGateway(t)
	Handle("test_echo", func(_ context.Context, data json.RawMessage) any { return data })
	run(t, paired(t, g.url()))
	p := g.next(t)

	p.send(t, protocol.Message{Type: protocol.TypeAsk, ID: "a1", Event: "test_echo", Data: json.RawMessage(`{"x":1}`)})
	a := p.expect(t, protocol.TypeAnswer, "")
	if a.ID != "a1" || a.Error != nil || string(a.Data) != `{"x":1}` {
		t.Fatalf("answer %+v", a)
	}
	p.send(t, protocol.Message{Type: protocol.TypeAsk, ID: "a2", Event: "nothing_like_it"})
	a = p.expect(t, protocol.TypeAnswer, "")
	if a.ID != "a2" || a.Error == nil || a.Error.Code != protocol.ErrUnknown {
		t.Fatalf("answer %+v", a)
	}

	eventually(t, "connected", func() bool { return connected() != nil })
	type result struct {
		data json.RawMessage
		err  error
	}
	got := make(chan result, 1)
	go func() {
		d, err := Ask(context.Background(), "recording_upload", map[string]string{"stream_id": "s"}, 5*time.Second)
		got <- result{d, err}
	}()
	ask := p.expect(t, protocol.TypeAsk, "recording_upload")
	p.send(t, protocol.Message{Type: protocol.TypeAnswer, ID: ask.ID, Error: &protocol.Error{Code: protocol.ErrRetry, AfterMS: 7000}})
	r := <-got
	var ae *protocol.AnswerError
	if !errors.As(r.err, &ae) || !ae.Retry() || ae.After != 7*time.Second {
		t.Fatalf("Ask = %s, %v", r.data, r.err)
	}

	if err := Send("rtc_candidate", map[string]string{"stream_id": "s"}); err != nil {
		t.Fatal(err)
	}
	if s := p.expect(t, protocol.TypeSend, "rtc_candidate"); s.ID != "" {
		t.Fatalf("send %+v", s)
	}
}

// A stream's bytes go both ways in binary frames, under its UUID.
func TestStreamOverBinaryFrames(t *testing.T) {
	g := newGateway(t)
	run(t, paired(t, g.url()))
	p := g.next(t)

	id := protocol.NewUUIDv7(time.Now())
	p.send(t, protocol.Message{Type: protocol.TypeStreamOpen, ID: strings.ToUpper(id.String()), Data: json.RawMessage(`{"id":"` + id.String() + `","kind":"echo","user":{"id":"u"}}`)})
	opened := p.expect(t, protocol.TypeStreamOpened, "")
	var answer struct {
		OK bool `json:"ok"`
	}
	if opened.ID != id.String() || json.Unmarshal(opened.Data, &answer) != nil || !answer.OK {
		t.Fatalf("stream_opened %+v %s", opened, opened.Data)
	}
	if err := p.ws.Write(context.Background(), websocket.MessageBinary, protocol.EncodeData(id, 0, []byte("hello"))); err != nil {
		t.Fatal(err)
	}
	d := p.expectBinary(t)
	if d.Stream != id || string(d.Payload) != "hello" {
		t.Fatalf("data frame %+v", d)
	}

	p.send(t, protocol.Message{Type: protocol.TypeStreamOpen, ID: "not-a-uuid", Data: json.RawMessage(`{"id":"not-a-uuid","kind":"echo"}`)})
	opened = p.expect(t, protocol.TypeStreamOpened, "")
	var refused struct {
		OK   bool   `json:"ok"`
		Code string `json:"code"`
	}
	if opened.ID != "not-a-uuid" || json.Unmarshal(opened.Data, &refused) != nil || refused.OK || refused.Code != "invalid" {
		t.Fatalf("stream_opened %+v %s", opened, opened.Data)
	}
}

type fakeReports struct {
	mu   sync.Mutex
	runs int
	acks map[string]string
}

func (f *fakeReports) Run(ctx context.Context, send func([]byte) error) {
	f.mu.Lock()
	f.runs++
	f.mu.Unlock()
	_ = send([]byte(`{"type":"report","id":"0193f6a1-0000-7000-8000-000000000002","kind":"events","data":{"items":[]}}`))
	<-ctx.Done()
}

func (f *fakeReports) Ack(id string, data json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks[id] = string(data)
}

// Reports go out on each connection and their acks come back to the outbox.
func TestReportsAndAcks(t *testing.T) {
	g := newGateway(t)
	box := &fakeReports{acks: map[string]string{}}
	UseReports(box)
	t.Cleanup(func() { UseReports(nil) })
	run(t, paired(t, g.url()))
	p := g.next(t)
	r := p.expect(t, protocol.TypeReport, "")
	p.send(t, protocol.Message{Type: protocol.TypeReportAck, ID: r.ID, Data: json.RawMessage(`{"status":"ok"}`)})
	eventually(t, "the ack reached the outbox", func() bool {
		box.mu.Lock()
		defer box.mu.Unlock()
		return box.acks[r.ID] == `{"status":"ok"}`
	})

	_ = p.ws.Close(websocket.StatusGoingAway, "")
	p = g.next(t)
	p.expect(t, protocol.TypeReport, "")
	box.mu.Lock()
	runs := box.runs
	box.mu.Unlock()
	if runs != 2 {
		t.Fatalf("the outbox ran %d times", runs)
	}
}

// A goaway is followed by a new connection after the wait it asked for, with no
// backoff; a gateway that went away (1001) is replaced at once.
func TestGoawayAndGoingAway(t *testing.T) {
	g := newGateway(t)
	run(t, paired(t, g.url()))
	p := g.next(t)
	sent := time.Now()
	p.send(t, protocol.Message{Type: protocol.TypeGoaway, Data: json.RawMessage(`{"reason":"draining","reconnect_in_ms":400}`)})
	for range p.frames {
	}
	var ce websocket.CloseError
	_, _, err := p.ws.Read(context.Background())
	if errors.As(err, &ce) && ce.Code != websocket.StatusNormalClosure {
		t.Fatalf("the bridge closed with %d", ce.Code)
	}
	p = g.next(t)
	if waited := p.at.Sub(sent); waited < 350*time.Millisecond || waited > 2*time.Second {
		t.Fatalf("connected again after %s", waited)
	}

	_ = p.ws.Close(websocket.StatusGoingAway, "pod stopping")
	closedAt := time.Now()
	p = g.next(t)
	if waited := p.at.Sub(closedAt); waited > 500*time.Millisecond {
		t.Fatalf("connected again after %s", waited)
	}
}

// A 401, or a close with 4401, waits five minutes and says to pair again.
func TestRefusedCredentials(t *testing.T) {
	g := newGateway(t)
	g.refuse.Store(true)
	run(t, paired(t, g.url()))
	eventually(t, "refused", func() bool { return CurrentStatus().Refused })
	time.Sleep(300 * time.Millisecond)
	if n := g.hellos.Load(); n != 0 {
		t.Fatalf("%d hellos", n)
	}

	if err := closed(websocket.CloseError{Code: protocol.CloseUnauthorized, Reason: "unpaired"}); !errors.Is(err, errRefused) {
		t.Fatalf("4401 = %v", err)
	}
	if err := closed(websocket.CloseError{Code: websocket.StatusGoingAway}); !errors.Is(err, errAtOnce) {
		t.Fatalf("1001 = %v", err)
	}
	if err := closed(websocket.CloseError{Code: protocol.CloseProtocol, Reason: "bad\x1b[31m frame"}); strings.ContainsRune(err.Error(), 0x1b) {
		t.Fatalf("4400 kept a control character: %q", err)
	}
}

// A bridge paired before the claim named its gateway syncs on and says to pair
// again; once a gateway_url arrives it connects.
func TestWithoutGatewayURL(t *testing.T) {
	g := newGateway(t)
	live := paired(t, "")
	run(t, live)
	eventually(t, "the missing gateway named", func() bool { return CurrentStatus().Error == errNoGateway.Error() })
	if g.hellos.Load() != 0 {
		t.Fatal("it connected with no gateway_url")
	}

	if _, err := config.Update(func(c *config.Config) error {
		c.GatewayURL = g.url()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(config.Path(), future, future)
	live.Reload()
	g.next(t)
}

// A connection that hears nothing for silentFor is taken for dead and opened again.
func TestSilenceEndsTheConnection(t *testing.T) {
	before := silentFor
	silentFor = 300 * time.Millisecond
	t.Cleanup(func() { silentFor = before })
	g := newGateway(t)
	run(t, paired(t, g.url()))
	p := g.next(t)
	for range p.frames {
	}
	g.next(t)
}

// ViaVeritas's switches arrive as a `features` send.
func TestFeaturesSend(t *testing.T) {
	g := newGateway(t)
	run(t, paired(t, g.url()))
	p := g.next(t)
	p.send(t, protocol.Message{Type: protocol.TypeSend, Event: "features", Data: json.RawMessage(`{"portal":{"files":false}}`)})
	eventually(t, "the switch kept", func() bool { return !config.LoadOrDefaults().PortalAllows(config.FeatureFiles) })
}
