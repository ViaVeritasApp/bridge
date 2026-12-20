package rtc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"bridge/internal/config"
	"bridge/internal/protocol"
	"bridge/internal/streams"
)

type sent struct {
	event string
	data  any
}

type socket struct {
	mu  sync.Mutex
	all []sent
	got chan sent
}

func newSocket() *socket { return &socket{got: make(chan sent, 1024)} }

func (s *socket) Emit(_ context.Context, event string, data any, _ bool) error {
	s.got <- sent{event, data}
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

func (s *socket) emit(event string, data any) error {
	return s.Emit(context.Background(), event, data, false)
}

func (s *socket) next(t *testing.T, event string, within time.Duration) sent {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-s.got:
			if e.event == event {
				return e
			}
		case <-deadline:
			t.Fatalf("no %s within %s", event, within)
		}
	}
}

func registry(t *testing.T, sock *socket) *streams.Registry {
	t.Helper()
	r := streams.New()
	r.SetConfig(config.Defaults)
	r.Handle("terminal", "", 0, streams.Echo)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.Attach(ctx, sock)
	return r
}

func offer(t *testing.T, m *Manager, id, sdp string) protocol.RTCOfferAnswer {
	t.Helper()
	raw, _ := json.Marshal(protocol.RTCOffer{SessionID: id, SDP: sdp})
	a, then := m.Offer(context.Background(), raw)
	if then != nil {
		then()
	}
	return a.(protocol.RTCOfferAnswer)
}

func TestOffersAreRefusedUnlessTheStreamGoesDirect(t *testing.T) {
	sock := newSocket()
	r := registry(t, sock)
	m := New(r, nil, sock.emit)
	if a := r.Open(streams.Open{ID: "plain", Kind: "terminal"}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	for _, c := range []struct{ id, sdp, code string }{
		{"plain", "v=0", protocol.CodeRTCUnavailable},
		{"nobody", "v=0", protocol.CodeRTCUnavailable},
		{"", "v=0", protocol.CodeRTCInvalid},
		{"plain", "", protocol.CodeRTCInvalid},
	} {
		if a := offer(t, m, c.id, c.sdp); a.OK || a.Code != c.code {
			t.Fatalf("%q: %+v", c.id, a)
		}
	}
	if a := r.Open(streams.Open{ID: "direct", Kind: "terminal", P2P: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	if a := offer(t, m, "direct", "not an sdp"); a.OK || a.Code != protocol.CodeRTCInvalid {
		t.Fatalf("garbage sdp: %+v", a)
	}
	// An offer pion can't read is refused with the step alone, never pion's
	// error, which would quote the SDP and its addresses.
	leaky := "v=0\r\no=- 1 1 IN IP4 192.168.1.20\r\ns=-\r\nc=IN IP4 203.0.113.7\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=candidate:1 1 udp 2122260223 192.168.1.20 54321 typ host\r\n"
	if a := offer(t, m, "direct", leaky); a.OK || a.Message != errOfferNotTaken.Error() {
		t.Fatalf("leaky sdp: %+v", a)
	}
	if m.Peers() != 0 {
		t.Fatalf("%d peers left", m.Peers())
	}
}

func TestTail(t *testing.T) {
	sock := newSocket()
	r := registry(t, sock)
	m := New(r, nil, sock.emit)
	raw, _ := json.Marshal(protocol.StreamTail{ID: "x"})
	if a := m.Tail(context.Background(), raw).(protocol.StreamTailAnswer); a.OK || a.Code != protocol.CodeRTCUnavailable {
		t.Fatalf("tail of nothing: %+v", a)
	}
	r.Open(streams.Open{ID: "x", Kind: "terminal", P2P: true})
	r.Data("x", 0, []byte("hello"))
	sock.next(t, "stream_data", time.Second)
	a := m.Tail(context.Background(), raw).(protocol.StreamTailAnswer)
	if b, _ := base64.StdEncoding.DecodeString(a.D); !a.OK || a.Seq != 1 || string(b) != "hello" {
		t.Fatalf("tail: %+v", a)
	}
}

// A real peer connection in the test plays the browser: it offers, the
// candidates cross both ways, the stream's data moves onto the channel, and
// when the browser goes, what wasn't acked comes back on the socket.
func TestDirectWithARealPeer(t *testing.T) {
	sock := newSocket()
	r := registry(t, sock)
	loopback := func(se *webrtc.SettingEngine) { se.SetIncludeLoopbackCandidate(true) }
	m := newManager(r, func() []string { return []string{"turn:ignored.example:3478"} }, sock.emit, loopback)
	const id = "sess-1"
	if a := r.Open(streams.Open{ID: id, Kind: "terminal", P2P: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}

	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	browser, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	dc, err := browser.CreateDataChannel(id, nil)
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{})
	msgs := make(chan webrtc.DataChannelMessage, 64)
	dc.OnOpen(func() { close(opened) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) { msgs <- msg })
	var mine []webrtc.ICECandidateInit
	var mineMu sync.Mutex
	gathered := make(chan struct{})
	browser.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			close(gathered)
			return
		}
		mineMu.Lock()
		mine = append(mine, c.ToJSON())
		mineMu.Unlock()
	})
	o, err := browser.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := browser.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-gathered
	// A candidate may come before the offer: it waits for it.
	mineMu.Lock()
	early := mine[0]
	rest := mine[1:]
	mineMu.Unlock()
	candidate := func(c webrtc.ICECandidateInit) {
		raw, _ := json.Marshal(protocol.RTCCandidate{SessionID: id, Candidate: &protocol.ICECandidate{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex}})
		m.Candidate(context.Background(), raw)
	}
	candidate(early)
	m.Candidate(context.Background(), json.RawMessage(`{"session_id":"sess-1","candidate":null}`))

	a := offer(t, m, id, browser.LocalDescription().SDP)
	if !a.OK {
		t.Fatalf("answer: %+v", a)
	}
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: a.SDP}); err != nil {
		t.Fatal(err)
	}
	for _, c := range rest {
		candidate(c)
	}
	go func() {
		for e := range sock.got {
			if e.event != protocol.EventRTCCandidate {
				sock.mu.Lock()
				sock.all = append(sock.all, e)
				sock.mu.Unlock()
				continue
			}
			c := e.data.(protocol.RTCCandidate)
			if c.Candidate == nil {
				continue
			}
			_ = browser.AddICECandidate(webrtc.ICECandidateInit{Candidate: c.Candidate.Candidate, SDPMid: c.Candidate.SDPMid, SDPMLineIndex: c.Candidate.SDPMLineIndex})
		}
	}()

	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Skip("no ICE pair connected here (no usable interface)")
	}
	waitFor := func(what string, ok func(sent) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sock.mu.Lock()
			for _, e := range sock.all {
				if ok(e) {
					sock.mu.Unlock()
					return
				}
			}
			sock.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no %s", what)
	}
	waitFor("rtc_state connected", func(e sent) bool {
		s, ok := e.data.(protocol.RTCState)
		return ok && e.event == protocol.EventRTCState && s.State == protocol.RTCConnected
	})

	if err := dc.Send(streams.EncodePiece(0, []byte("ping"))); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-msgs:
		seq, b, err := streams.DecodePiece(msg.Data)
		if msg.IsString || err != nil || seq != 0 || string(b) != "ping" {
			t.Fatalf("echo on the channel: %v %d %q %v", msg.IsString, seq, b, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no echo on the channel")
	}

	// Not acked when the browser goes: the echo comes again on the socket.
	_ = browser.Close()
	waitFor("the echo resent on the socket", func(e sent) bool { return e.event == "stream_data" })
	waitFor("rtc_state closed", func(e sent) bool {
		s, ok := e.data.(protocol.RTCState)
		return ok && s.State == protocol.RTCClosed
	})
	deadline := time.Now().Add(5 * time.Second)
	for m.Peers() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the peer connection stays")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r.Direct(id) == nil {
		t.Fatal("the stream ended with its peer connection")
	}
}

// The stream ending closes its peer connection.
func TestStreamEndClosesThePeer(t *testing.T) {
	sock := newSocket()
	r := registry(t, sock)
	m := New(r, nil, sock.emit)
	r.Open(streams.Open{ID: "s", Kind: "terminal", P2P: true})
	browser, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	if _, err := browser.CreateDataChannel("s", nil); err != nil {
		t.Fatal(err)
	}
	o, _ := browser.CreateOffer(nil)
	_ = browser.SetLocalDescription(o)
	if a := offer(t, m, "s", o.SDP); !a.OK {
		t.Fatalf("answer: %+v", a)
	}
	if m.Peers() != 1 {
		t.Fatalf("%d peers", m.Peers())
	}
	r.End("s", streams.CodeEnded, "ended here")
	for {
		e := sock.next(t, protocol.EventRTCState, 2*time.Second)
		if e.data.(protocol.RTCState).State == protocol.RTCClosed {
			break
		}
	}
	if m.Peers() != 0 {
		t.Fatalf("%d peers", m.Peers())
	}
}

// A file read or written for the file browser gets its peer connection as a
// direct terminal does, counted with the rest.
func TestAFileTransferGetsItsPeer(t *testing.T) {
	sock := newSocket()
	r := registry(t, sock)
	r.Handle(streams.KindFileGet, "", 0, func(s *streams.Stream) error { <-s.Context().Done(); return nil })
	m := New(r, nil, sock.emit)
	if a := r.Open(streams.Open{ID: "g", Kind: streams.KindFileGet, P2P: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	browser, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	if _, err := browser.CreateDataChannel("g", nil); err != nil {
		t.Fatal(err)
	}
	o, _ := browser.CreateOffer(nil)
	_ = browser.SetLocalDescription(o)
	if a := offer(t, m, "g", o.SDP); !a.OK || m.Peers() != 1 {
		t.Fatalf("answer: %+v, %d peers", a, m.Peers())
	}
	r.End("g", streams.CodeEnded, "ended here")
	for {
		e := sock.next(t, protocol.EventRTCState, 2*time.Second)
		if e.data.(protocol.RTCState).State == protocol.RTCClosed {
			break
		}
	}
	if m.Peers() != 0 {
		t.Fatalf("%d peers", m.Peers())
	}
}

func TestPionLogsKeepNoAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"Failed to read from candidate udp4 host 192.168.1.20:54321":         "Failed to read from candidate udp4 host [address]",
		"Discarding message from 203.0.113.7, unknown remote":                "Discarding message from [address], unknown remote",
		"srflx [2001:db8::1]:3478 and fe80::1ff:fe23:4567:890a were dropped": "srflx [address] and [address] were dropped",
		"resolving 1f0b2c3d-4e5f-6789-abcd-ef0123456789.local failed":        "resolving [address] failed",
		"pingAllCandidates called with no candidate pairs":                   "pingAllCandidates called with no candidate pairs",
	} {
		if got := maskAddresses(in); got != want {
			t.Errorf("maskAddresses(%q) = %q, want %q", in, got, want)
		}
	}
	if got := withoutArgs("Failed to read from candidate %s: %v (%d%%)"); got != "Failed to read from candidate …: … (……)" {
		t.Errorf("withoutArgs = %q", got)
	}
}
