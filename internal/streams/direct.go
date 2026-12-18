package streams

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"time"
)

// TailBytes is the most of its newest output a stream that goes direct keeps
// for a member who joins it again (stream_tail).
const TailBytes = 64 << 10

// directKinds may go direct (p2p); recordKinds may be recorded by the bridge
// (record). channelOnlyKinds go direct only: their data and acks never go on
// the socket, and they end when their channel does.
var (
	directKinds      = map[string]bool{"terminal": true, "exec": true, "logs": true, KindFileGet: true, KindFilePut: true}
	recordKinds      = map[string]bool{"terminal": true, "exec": true}
	channelOnlyKinds = map[string]bool{KindFileGet: true, KindFilePut: true}
)

// Channel is a direct path to whoever reads a stream (a WebRTC data channel):
// binary messages are pieces of data (EncodePiece), text ones acks (ChannelAck).
type Channel interface {
	Send(binary bool, b []byte) error
}

// Tap records what a stream sends, every byte, in order; Close comes once, when the stream ends.
type Tap interface {
	Write(p []byte)
	Close()
}

// ChannelAck is an ack as a text message on the channel: all that was read
// since the stream opened, as stream_ack's bytes on a stream that goes direct.
type ChannelAck struct {
	T     string `json:"t"`
	Bytes int64  `json:"bytes"`
	Reset bool   `json:"reset,omitempty"`
}

// piece is data sent and not acked yet: end is the stream's sent bytes once it was.
type piece struct {
	seq  uint64
	data []byte
	end  int64
}

// ErrPiece: a binary message on the channel that isn't a piece of data.
var ErrPiece = errors.New("a piece on the channel is a 4-byte seq and at most ChunkSize bytes")

// EncodePiece is a piece of data as a binary message: its seq, 4 bytes big-endian, then the bytes.
func EncodePiece(seq uint32, b []byte) []byte {
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out, seq)
	copy(out[4:], b)
	return out
}

// DecodePiece reads a binary message back into its seq and bytes.
func DecodePiece(msg []byte) (uint32, []byte, error) {
	if len(msg) < 4 || len(msg)-4 > ChunkSize {
		return 0, nil, ErrPiece
	}
	return binary.BigEndian.Uint32(msg), msg[4:], nil
}

// Direct is the open stream id when it goes direct, else nil.
func (r *Registry) Direct(id string) *Stream {
	if s := r.get(id); s != nil && s.p2p {
		return s
	}
	return nil
}

// Tail is the newest output (at most TailBytes) of the open stream id that
// goes direct, and the seq of the piece that comes after it.
func (r *Registry) Tail(id string) (next uint64, data []byte, ok bool) {
	s := r.Direct(id)
	if s == nil {
		return 0, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextOut, append([]byte(nil), s.tail...), true
}

// keep holds a piece about to be sent until it is acked, and adds it to the
// tail; s.mu is held.
func (s *Stream) keep(seq uint64, b []byte) {
	s.sent += int64(len(b))
	if s.channelOnly {
		s.unacked = append(s.unacked, piece{seq: seq, end: s.sent})
		return
	}
	s.unacked = append(s.unacked, piece{seq: seq, data: append([]byte(nil), b...), end: s.sent})
	if len(b) >= TailBytes {
		s.tail = append(s.tail[:0], b[len(b)-TailBytes:]...)
		return
	}
	if over := len(s.tail) + len(b) - TailBytes; over > 0 {
		s.tail = s.tail[:copy(s.tail, s.tail[over:])]
	}
	s.tail = append(s.tail, b...)
}

// sendPiece sends a piece on the channel when there is one, else on the socket.
func (s *Stream) sendPiece(ch Channel, seq uint64, b []byte) error {
	if ch != nil && seq <= math.MaxUint32 && ch.Send(true, EncodePiece(uint32(seq), b)) == nil {
		return nil
	}
	if s.channelOnly {
		return ErrClosed
	}
	return s.sender.Emit(s.ctx, "stream_data", dataMsg{ID: s.ID, Seq: seq, D: base64.StdEncoding.EncodeToString(b)}, false)
}

// sendAck acks all that was read, on the channel when there is one, else on the socket.
func (s *Stream) sendAck(ch Channel, all int64) {
	if ch != nil {
		if b, err := json.Marshal(ChannelAck{T: "ack", Bytes: all}); err == nil && ch.Send(false, b) == nil {
			return
		}
	}
	if s.channelOnly {
		return
	}
	_ = s.sender.Emit(s.sockCtx, "stream_ack", ackMsg{ID: s.ID, Bytes: all}, true)
}

// acked takes an ack of a stream that goes direct, from either path: the
// newest frees the pieces it covers and gives back their room. After a reset,
// whoever reads counts again from bytes, and all sent before counts as read.
func (s *Stream) acked(bytes int64, reset bool) {
	bytes = max(bytes, 0)
	s.mu.Lock()
	if reset {
		s.ackBase = s.sent - bytes
		s.ackOut = s.sent
		s.unacked = nil
	} else if at := min(s.ackBase+bytes, s.sent); at > s.ackOut {
		s.ackOut = at
		i := 0
		for i < len(s.unacked) && s.unacked[i].end <= at {
			i++
		}
		s.unacked = append(s.unacked[:0], s.unacked[i:]...)
	}
	s.credit = s.window - int(s.sent-s.ackOut)
	s.mu.Unlock()
	wake(s.creditNotify)
}

// UseChannel moves the stream's data and acks onto ch, once it is open.
func (s *Stream) UseChannel(ch Channel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.remoteClosed {
		return
	}
	s.ch = ch
	if s.chReady != nil && ch != nil {
		select {
		case <-s.chReady:
		default:
			close(s.chReady)
		}
	}
}

// WaitChannel waits up to d for the channel of a stream that goes direct
// only: false when none opened in time, or the stream ended first.
func (s *Stream) WaitChannel(d time.Duration) bool {
	if s.chReady == nil {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.chReady:
		return s.ctx.Err() == nil
	case <-s.ctx.Done():
	case <-t.C:
	}
	return false
}

// Drained waits up to d until all the stream sent is acked: true when it is.
func (s *Stream) Drained(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		s.mu.Lock()
		done := s.ackOut >= s.sent
		gone := s.closed || s.remoteClosed
		s.mu.Unlock()
		if done {
			return true
		}
		if gone {
			return false
		}
		select {
		case <-s.creditNotify:
		case <-s.ctx.Done():
			return false
		case <-t.C:
			return false
		}
	}
}

// LeaveChannel moves the stream back to the socket when ch closed or failed:
// what was sent and not acked goes again on the socket, and so does the
// newest ack, which may have been lost with the channel. A stream that goes
// direct only ends instead (CodeChannelLost).
func (s *Stream) LeaveChannel(ch Channel) {
	s.mu.Lock()
	if s.ch != ch || ch == nil {
		s.mu.Unlock()
		return
	}
	s.ch = nil
	again := append([]piece(nil), s.unacked...)
	ackedIn, gone := s.ackedIn, s.closed || s.remoteClosed
	s.mu.Unlock()
	if gone {
		return
	}
	if s.channelOnly {
		s.end(CodeChannelLost, "its direct connection was lost", nil)
		return
	}
	for _, p := range again {
		if s.sender.Emit(s.ctx, "stream_data", dataMsg{ID: s.ID, Seq: p.seq, D: base64.StdEncoding.EncodeToString(p.data)}, false) != nil {
			return
		}
	}
	if ackedIn > 0 {
		_ = s.sender.Emit(s.sockCtx, "stream_ack", ackMsg{ID: s.ID, Bytes: ackedIn}, true)
	}
}

// FromChannel takes a message from the stream's channel: a piece of data,
// read in seq order with what comes on the socket, or an ack.
func (s *Stream) FromChannel(binary bool, msg []byte) {
	if !binary {
		var a ChannelAck
		if json.Unmarshal(msg, &a) == nil && a.T == "ack" {
			s.acked(a.Bytes, a.Reset)
		}
		return
	}
	seq, b, err := DecodePiece(msg)
	if err != nil {
		s.end(CodeFlow, "a piece on the channel was unreadable or larger than a stream's chunks can be", nil)
		return
	}
	s.receive(uint64(seq), append([]byte(nil), b...))
}
