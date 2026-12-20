package streams

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/config"
)

type chMsg struct {
	binary bool
	b      []byte
}

type fakeChannel struct {
	mu   sync.Mutex
	msgs []chMsg
	got  chan chMsg
	fail bool
}

func newChannel() *fakeChannel { return &fakeChannel{got: make(chan chMsg, 1024)} }

func (c *fakeChannel) Send(binary bool, b []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return errors.New("closed")
	}
	m := chMsg{binary, append([]byte(nil), b...)}
	c.msgs = append(c.msgs, m)
	c.got <- m
	return nil
}

func (c *fakeChannel) next(t *testing.T, binary bool) chMsg {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case m := <-c.got:
			if m.binary == binary {
				return m
			}
		case <-deadline:
			t.Fatalf("nothing on the channel within a second (binary %v)", binary)
		}
	}
}

type fakeTap struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (f *fakeTap) Write(p []byte) { f.mu.Lock(); f.buf.Write(p); f.mu.Unlock() }
func (f *fakeTap) Close()         { f.mu.Lock(); f.closed = true; f.mu.Unlock() }

func ackJSON(bytes int64, reset bool) []byte {
	b, _ := json.Marshal(ChannelAck{T: "ack", Bytes: bytes, Reset: reset})
	return b
}

func socketAck(id string, bytes int64, reset bool) (string, json.RawMessage) {
	b, _ := json.Marshal(ackMsg{Bytes: bytes, Reset: reset})
	return id, b
}

func directSetup(t *testing.T) (*Registry, *fakeSender) {
	t.Helper()
	r, f := setup(t, config.Defaults())
	r.Handle("terminal", "", 0, Echo)
	return r, f
}

func TestPieceFraming(t *testing.T) {
	msg := EncodePiece(0x01020304, []byte("hey"))
	if !bytes.Equal(msg, []byte{1, 2, 3, 4, 'h', 'e', 'y'}) {
		t.Fatalf("encoded %v", msg)
	}
	seq, b, err := DecodePiece(msg)
	if err != nil || seq != 0x01020304 || string(b) != "hey" {
		t.Fatalf("decoded %d %q %v", seq, b, err)
	}
	if _, b, err := DecodePiece([]byte{0, 0, 0, 7}); err != nil || len(b) != 0 {
		t.Fatalf("an empty piece: %v", err)
	}
	for _, bad := range [][]byte{nil, {1, 2, 3}, make([]byte, 4+ChunkSize+1)} {
		if _, _, err := DecodePiece(bad); !errors.Is(err, ErrPiece) {
			t.Fatalf("%d bytes: %v", len(bad), err)
		}
	}
	if _, _, err := DecodePiece(make([]byte, 4+ChunkSize)); err != nil {
		t.Fatalf("a full piece: %v", err)
	}
}

func TestDirectAndRecordOnlyForTheirKinds(t *testing.T) {
	r, _ := directSetup(t)
	if a := r.Open(Open{ID: "e1", Kind: "echo", P2P: true}); a.OK || a.Code != CodeInvalid {
		t.Fatalf("p2p echo = %+v", a)
	}
	if a := r.Open(Open{ID: "e2", Kind: "echo", Record: true}); a.OK || a.Code != CodeInvalid {
		t.Fatalf("recorded echo = %+v", a)
	}
	if a := r.Open(Open{ID: "t1", Kind: "terminal", Record: true}); a.OK || a.Code != CodeUnavailable {
		t.Fatalf("recorded without a recorder = %+v", a)
	}
	r.SetRecorder(func(string) Tap { return nil })
	if a := r.Open(Open{ID: "t2", Kind: "terminal", Record: true}); a.OK || a.Code != CodeUnavailable {
		t.Fatalf("recorder gave none = %+v", a)
	}
	if a := r.Open(Open{ID: "t3", Kind: "terminal"}); !a.OK {
		t.Fatalf("plain terminal = %+v", a)
	}
	if r.Direct("t3") != nil {
		t.Fatal("a stream without p2p is direct")
	}
	if _, _, ok := r.Tail("t3"); ok {
		t.Fatal("a stream without p2p keeps a tail")
	}
}

// Pieces from the channel and the socket are read once each, in seq order.
func TestDirectReadsBothPathsInOrder(t *testing.T) {
	r, f := directSetup(t)
	if a := r.Open(Open{ID: "d1", Kind: "terminal", P2P: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	s := r.Direct("d1")
	ch := newChannel()
	s.UseChannel(ch)
	s.FromChannel(true, EncodePiece(1, []byte("b")))
	r.Data(data("d1", 0, "a"))
	r.Data(data("d1", 1, "b"))
	s.FromChannel(true, EncodePiece(0, []byte("a")))
	s.FromChannel(true, EncodePiece(2, []byte("c")))
	var got strings.Builder
	for want := uint32(0); got.Len() < 3; want++ {
		seq, b, err := DecodePiece(ch.next(t, true).b)
		if err != nil || seq != want {
			t.Fatalf("seq %d (%v), want %d", seq, err, want)
		}
		got.Write(b)
	}
	if got.String() != "abc" {
		t.Fatalf("echoed %q", got.String())
	}
	f.none(t, "stream_data") // the channel is open: nothing on the socket
}

// Acks are all that was read since the stream opened, from either path: the
// newest gives room back, an older one changes nothing, and a reset counts
// again from what it names.
func TestDirectAcksAreCumulative(t *testing.T) {
	r, f := directSetup(t)
	out := make(chan []byte, 1)
	r.Handle("terminal", "", 0, func(s *Stream) error {
		_, err := s.Write(<-out)
		<-s.Context().Done()
		return err
	})
	if a := r.Open(Open{ID: "d2", Kind: "terminal", P2P: true, Window: 2 * ChunkSize}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	s := r.Direct("d2")
	ch := newChannel()
	s.UseChannel(ch)
	out <- bytes.Repeat([]byte("x"), 7*ChunkSize)

	ch.next(t, true)
	ch.next(t, true)
	expectNone := func() {
		t.Helper()
		select {
		case m := <-ch.got:
			t.Fatalf("sent past its window: %d bytes", len(m.b))
		case <-time.After(100 * time.Millisecond):
		}
	}
	expectNone()

	r.Ack(socketAck("d2", ChunkSize, false)) // the socket's ack: one piece's room
	ch.next(t, true)
	expectNone()
	s.FromChannel(false, ackJSON(ChunkSize, false)) // older than the newest: nothing
	expectNone()
	s.FromChannel(false, ackJSON(3*ChunkSize, false))
	ch.next(t, true)
	ch.next(t, true)
	expectNone()
	r.Ack(socketAck("d2", 2*ChunkSize, false)) // a late one from the socket
	expectNone()

	// A member came back with a snapshot: what it names counts as all read so far.
	s.FromChannel(false, ackJSON(100, true))
	ch.next(t, true)
	if m := ch.next(t, true); len(m.b) != 4+ChunkSize {
		t.Fatalf("piece of %d", len(m.b))
	}
	s.mu.Lock()
	credit, unacked := s.credit, len(s.unacked)
	s.mu.Unlock()
	if credit != 0 || unacked != 2 {
		t.Fatalf("credit %d, %d unacked", credit, unacked)
	}
	s.FromChannel(false, ackJSON(100+2*ChunkSize, false))
	s.mu.Lock()
	credit, unacked = s.credit, len(s.unacked)
	s.mu.Unlock()
	if credit != 2*ChunkSize || unacked != 0 {
		t.Fatalf("after the re-based ack: credit %d, %d unacked", credit, unacked)
	}
	f.none(t, "stream_data")
}

// When the channel fails, what wasn't acked goes again on the socket, with
// the newest ack of what came in, and from then on everything goes there.
func TestDirectResendsOnTheSocketWhenTheChannelGoes(t *testing.T) {
	r, f := directSetup(t)
	out := make(chan []byte, 4)
	r.Handle("terminal", "", 0, func(s *Stream) error {
		buf := make([]byte, ChunkSize)
		for {
			select {
			case b := <-out:
				if _, err := s.Write(b); err != nil {
					return err
				}
			default:
			}
			if _, err := s.Read(buf); err != nil {
				return nil
			}
		}
	})
	if a := r.Open(Open{ID: "d3", Kind: "terminal", P2P: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	s := r.Direct("d3")
	ch := newChannel()
	s.UseChannel(ch)
	// Enough in to make the bridge ack once, on the channel.
	for i := 0; i < ackEvery/ChunkSize; i++ {
		s.FromChannel(true, EncodePiece(uint32(i), bytes.Repeat([]byte("i"), ChunkSize)))
	}
	var a ChannelAck
	if err := json.Unmarshal(ch.next(t, false).b, &a); err != nil || a.T != "ack" || a.Bytes != ackEvery {
		t.Fatalf("ack %+v %v", a, err)
	}

	out <- []byte("one")
	s.FromChannel(true, EncodePiece(uint32(ackEvery/ChunkSize), []byte("w"))) // wake the reader
	ch.next(t, true)
	out <- []byte("two")
	s.FromChannel(true, EncodePiece(uint32(ackEvery/ChunkSize)+1, []byte("w")))
	ch.next(t, true)
	s.FromChannel(false, ackJSON(3, false)) // "one" arrived

	ch.mu.Lock()
	ch.fail = true
	ch.mu.Unlock()
	s.LeaveChannel(ch)
	m, d := decode(t, f.next(t, "stream_data"))
	if m.Seq != 1 || d != "two" {
		t.Fatalf("resent %d %q", m.Seq, d)
	}
	var ack ackMsg
	_ = json.Unmarshal(f.next(t, "stream_ack").data, &ack)
	if ack.Bytes != ackEvery {
		t.Fatalf("ack resent as %d", ack.Bytes)
	}

	out <- []byte("three")
	r.Data(data("d3", uint64(ackEvery/ChunkSize)+2, "w"))
	m, d = decode(t, f.next(t, "stream_data"))
	if m.Seq != 2 || d != "three" {
		t.Fatalf("after the channel: %d %q", m.Seq, d)
	}
}

// A stream ending while its channel is open sends what wasn't acked on the
// socket before its close.
func TestDirectEndFlushesBeforeTheClose(t *testing.T) {
	r, f := directSetup(t)
	tap := &fakeTap{}
	r.SetRecorder(func(string) Tap { return tap })
	ch := newChannel()
	r.Handle("terminal", "", 0, func(s *Stream) error {
		s.UseChannel(ch)
		_, err := s.Write([]byte("last words"))
		return err
	})
	if a := r.Open(Open{ID: "d4", Kind: "terminal", P2P: true, Record: true}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	ch.next(t, true)
	var order []string
	for len(order) < 2 {
		select {
		case e := <-f.ch:
			if e.event == "stream_data" || e.event == "stream_close" {
				order = append(order, e.event)
			}
		case <-time.After(time.Second):
			t.Fatalf("got %v", order)
		}
	}
	if order[0] != "stream_data" || order[1] != "stream_close" {
		t.Fatalf("order %v", order)
	}
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.buf.String() != "last words" || !tap.closed {
		t.Fatalf("recorded %q, closed %v", tap.buf.String(), tap.closed)
	}
}

func TestDirectTailKeepsTheNewest(t *testing.T) {
	r, _ := directSetup(t)
	out := make(chan []byte, 1)
	r.Handle("terminal", "", 0, func(s *Stream) error {
		_, err := s.Write(<-out)
		<-s.Context().Done()
		return err
	})
	if a := r.Open(Open{ID: "d5", Kind: "terminal", P2P: true, Window: 4 * Window}); !a.OK {
		t.Fatalf("open = %+v", a)
	}
	ch := newChannel()
	r.Direct("d5").UseChannel(ch)
	var all []byte
	for i := 0; i < 100<<10; i++ {
		all = append(all, byte('a'+i%26))
	}
	out <- all
	for i := 0; i < 4; i++ { // 100 KiB in 32 KiB pieces
		ch.next(t, true)
	}
	next, tail, ok := r.Tail("d5")
	if !ok || next != 4 || !bytes.Equal(tail, all[len(all)-TailBytes:]) {
		t.Fatalf("tail: ok %v, next %d, %d bytes", ok, next, len(tail))
	}
}

func channelOnlySetup(t *testing.T, h Handler) (*Registry, *fakeSender) {
	t.Helper()
	r, f := setup(t, config.Defaults())
	r.Handle(KindFileGet, "", 0, h)
	r.Handle(KindFiles, "", 0, func(s *Stream) error { <-s.Context().Done(); return nil })
	return r, f
}

func TestChannelOnlyKindsOpenDirectOnly(t *testing.T) {
	r, _ := channelOnlySetup(t, func(s *Stream) error { <-s.Context().Done(); return nil })
	if a := r.Open(Open{ID: "g1", Kind: KindFileGet}); a.OK || a.Code != CodeInvalid {
		t.Fatalf("without p2p = %+v", a)
	}
	r.SetRecorder(func(string) Tap { return &fakeTap{} })
	if a := r.Open(Open{ID: "g2", Kind: KindFileGet, P2P: true, Record: true}); a.OK || a.Code != CodeInvalid {
		t.Fatalf("recorded = %+v", a)
	}
	if a := r.Open(Open{ID: "g3", Kind: KindFileGet, P2P: true}); !a.OK || r.Direct("g3") == nil {
		t.Fatalf("p2p = %+v", a)
	}
	// A file browser's session carries no data: p2p is let pass and changes nothing.
	if a := r.Open(Open{ID: "f1", Kind: KindFiles, P2P: true}); !a.OK || r.Direct("f1") != nil {
		t.Fatalf("files with p2p = %+v", a)
	}
}

func TestChannelOnlyWaitsForItsChannel(t *testing.T) {
	waited := make(chan bool, 2)
	r, _ := channelOnlySetup(t, func(s *Stream) error {
		waited <- s.WaitChannel(50 * time.Millisecond)
		<-s.Context().Done()
		return nil
	})
	r.Open(Open{ID: "g1", Kind: KindFileGet, P2P: true})
	if <-waited {
		t.Fatal("waited and got a channel nobody gave")
	}
	r.Open(Open{ID: "g2", Kind: KindFileGet, P2P: true})
	r.Direct("g2").UseChannel(newChannel())
	if !<-waited {
		t.Fatal("the channel given didn't count")
	}
}

// Data and acks go on the channel only; data from the socket closes the
// stream, and losing the channel closes it with nothing sent again.
func TestChannelOnlyNeverUsesTheSocket(t *testing.T) {
	out := make(chan []byte, 1)
	r, f := channelOnlySetup(t, func(s *Stream) error {
		if !s.WaitChannel(time.Second) {
			return nil
		}
		if _, err := s.Write(<-out); err != nil {
			return nil
		}
		buf := make([]byte, ChunkSize)
		for {
			if _, err := s.Read(buf); err != nil {
				return nil
			}
		}
	})
	r.Open(Open{ID: "g1", Kind: KindFileGet, P2P: true})
	s := r.Direct("g1")
	ch := newChannel()
	s.UseChannel(ch)
	out <- bytes.Repeat([]byte("x"), 3*ChunkSize)
	for range 3 {
		ch.next(t, true)
	}
	for seq := range uint32(3) {
		s.FromChannel(true, EncodePiece(seq, bytes.Repeat([]byte("y"), ChunkSize)))
	}
	if m := ch.next(t, false); !strings.Contains(string(m.b), `"ack"`) {
		t.Fatalf("ack %s", m.b)
	}
	r.Ack(socketAck("g1", 3*ChunkSize, false))
	f.none(t, "stream_data")
	f.none(t, "stream_ack")
	if s.Drained(50 * time.Millisecond) {
		t.Fatal("drained before the browser acked")
	}
	s.FromChannel(false, ackJSON(3*ChunkSize, false))
	if !s.Drained(time.Second) {
		t.Fatal("not drained once all was acked")
	}

	s.LeaveChannel(ch)
	if got := closedWith(t, f); got != CodeChannelLost {
		t.Fatalf("closed %q, want %q", got, CodeChannelLost)
	}
	f.none(t, "stream_data")

	out <- []byte("z")
	r.Open(Open{ID: "g2", Kind: KindFileGet, P2P: true})
	r.Direct("g2").UseChannel(newChannel())
	r.Data(data("g2", 0, "on the socket"))
	if got := closedWith(t, f); got != CodeFlow {
		t.Fatalf("socket data closed %q, want %q", got, CodeFlow)
	}
}

// A channel-only stream that ends with its channel open sends nothing again
// on the socket before its close.
func TestChannelOnlyEndSendsNothingAgain(t *testing.T) {
	wrote := make(chan error, 1)
	r, f := channelOnlySetup(t, func(s *Stream) error {
		s.WaitChannel(time.Second)
		_, err := s.Write([]byte("unacked"))
		wrote <- err
		return nil
	})
	r.Open(Open{ID: "g1", Kind: KindFileGet, P2P: true, Window: Window})
	ch := newChannel()
	r.Direct("g1").UseChannel(ch)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	ch.next(t, true)
	if got := closedWith(t, f); got != CodeDone {
		t.Fatalf("closed %q", got)
	}
	f.none(t, "stream_data")
}
