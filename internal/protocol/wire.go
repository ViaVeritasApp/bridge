package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The bridge's connection to bridge-gateway, as bridge-gateway's PROTOCOL.md
// sets it out: JSON text frames for everything but stream bytes, which go in
// binary frames.
const (
	// Subprotocol is what the bridge offers at the upgrade.
	Subprotocol = "viaveritas-bridge.4"
	// Version is hello's protocol.
	Version = 4
	// ConnectPath is where the bridge connects, under its gateway_url.
	ConnectPath = "/v1/connect"
	// SpeedtestPath is where its speedtests go, under the https form of gateway_url.
	SpeedtestPath = "/v1/speedtest"

	// MaxFrame is the most either side reads in one frame, text or binary.
	MaxFrame = 1 << 20
	// ChunkMax is the most stream bytes one binary frame carries.
	ChunkMax = 32 << 10

	// FrameData is a binary frame's first byte: stream bytes.
	FrameData byte = 0x01
	// HeaderSize is a binary frame's header: its kind, the stream's UUID, its seq.
	HeaderSize = 1 + 16 + 8
)

// Close codes the gateway uses besides WebSocket's own.
const (
	CloseProtocol     = 4400
	CloseUnauthorized = 4401
	CloseSilent       = 4408
	CloseReplaced     = 4409
)

// Text frame types.
const (
	TypeHello           = "hello"
	TypeWelcome         = "welcome"
	TypeHeartbeat       = "heartbeat"
	TypeHeartbeatAnswer = "heartbeat_answer"
	TypeReport          = "report"
	TypeReportAck       = "report_ack"
	TypeAsk             = "ask"
	TypeAnswer          = "answer"
	TypeSend            = "send"
	TypeStreamOpen      = "stream_open"
	TypeStreamOpened    = "stream_opened"
	TypeStreamAck       = "stream_ack"
	TypeStreamClose     = "stream_close"
	TypeStreamInfo      = "stream_info"
	TypeStreamResize    = "stream_resize"
	TypeGoaway          = "goaway"
)

// Report kinds, and the statuses of their acks.
const (
	ReportMetrics   = "metrics"
	ReportEvents    = "events"
	ReportInventory = "inventory"
	ReportPosture   = "posture"

	StatusOK      = "ok"
	StatusRetry   = "retry"
	StatusDropped = "dropped"
)

// Error codes in a frame's error.
const (
	ErrRetry   = "retry"
	ErrInvalid = "invalid"
	ErrUnknown = "unknown_event"
	ErrOffline = "offline"
	ErrTimeout = "timeout"
)

// Message is a text frame.
type Message struct {
	Type string `json:"type"`
	// ID pairs a question with its answer; on a stream's frames it is the stream's UUID.
	ID    string          `json:"id,omitempty"`
	Event string          `json:"event,omitempty"`
	Kind  string          `json:"kind,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *Error          `json:"error,omitempty"`
}

// Error is an answer that failed, in place of its data.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	AfterMS int64  `json:"after_ms,omitempty"`
}

// AnswerError is an ask the gateway answered with an error: Retry says it
// may be asked again after After.
type AnswerError struct {
	Code    string
	Message string
	After   time.Duration
}

func (e *AnswerError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("the gateway answered %s: %s", e.Code, e.Message)
	}
	return "the gateway answered " + e.Code
}

// Retry reports whether the ask may go again after After.
func (e *AnswerError) Retry() bool { return e.Code == ErrRetry }

// AsAnswerError is e as the error an ask returns.
func (e *Error) AsAnswerError() *AnswerError {
	return &AnswerError{Code: e.Code, Message: e.Message, After: time.Duration(max(e.AfterMS, 0)) * time.Millisecond}
}

// Hello is the bridge's first frame.
type Hello struct {
	Protocol     int      `json:"protocol"`
	Version      string   `json:"version"`
	OS           string   `json:"os,omitempty"`
	Arch         string   `json:"arch,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Welcome is the gateway's answer to hello.
type Welcome struct {
	ConnID           string `json:"conn_id"`
	Protocol         int    `json:"protocol"`
	HeartbeatSeconds int    `json:"heartbeat_seconds"`
	GatewayURL       string `json:"gateway_url,omitempty"`
}

// ReportAck is report_ack's data.
type ReportAck struct {
	Status  string          `json:"status"`
	AfterMS int64           `json:"after_ms,omitempty"`
	Answer  json.RawMessage `json:"answer,omitempty"`
}

// Goaway is goaway's data.
type Goaway struct {
	ReconnectInMS int64 `json:"reconnect_in_ms"`
}

// Encode is m as one text frame, its data as it was built.
func Encode(m Message) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// Marshal is json.Marshal without HTML escaping, for a frame's data.
func Marshal(v any) (json.RawMessage, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// ErrFrame is a frame this protocol doesn't have.
var ErrFrame = errors.New("not a frame of " + Subprotocol)

// Decode reads a text frame: an object with a string type at least.
func Decode(frame []byte) (Message, error) {
	var m Message
	if err := json.Unmarshal(frame, &m); err != nil || m.Type == "" {
		return Message{}, ErrFrame
	}
	if string(m.Data) == "null" {
		m.Data = nil
	}
	return m, nil
}

// UUID is a stream's id as its 16 bytes.
type UUID [16]byte

// ParseUUID reads a UUID's canonical text form, in either case.
func ParseUUID(s string) (UUID, bool) {
	var u UUID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, false
	}
	if _, err := hex.Decode(u[:], []byte(strings.ReplaceAll(s, "-", ""))); err != nil {
		return u, false
	}
	return u, true
}

func (u UUID) String() string {
	h := hex.EncodeToString(u[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// NewUUIDv7 is a time-ordered UUID: a report's id, an ask's, a heartbeat's.
func NewUUIDv7(now time.Time) UUID {
	var u UUID
	_, _ = rand.Read(u[6:])
	ms := uint64(now.UnixMilli())
	for i := 0; i < 6; i++ {
		u[i] = byte(ms >> (40 - 8*i))
	}
	u[6] = u[6]&0x0f | 0x70
	u[8] = u[8]&0x3f | 0x80
	return u
}

// EncodeData is a binary frame of stream bytes.
func EncodeData(stream UUID, seq uint64, payload []byte) []byte {
	out := make([]byte, HeaderSize+len(payload))
	out[0] = FrameData
	copy(out[1:17], stream[:])
	binary.BigEndian.PutUint64(out[17:25], seq)
	copy(out[HeaderSize:], payload)
	return out
}

// Data is a binary frame read; Payload shares the frame's bytes.
type Data struct {
	Stream  UUID
	Seq     uint64
	Payload []byte
}

// DecodeData reads a binary frame: of kind FrameData, with at most ChunkMax bytes.
func DecodeData(frame []byte) (Data, error) {
	if len(frame) < HeaderSize || frame[0] != FrameData || len(frame)-HeaderSize > ChunkMax {
		return Data{}, ErrFrame
	}
	var d Data
	copy(d.Stream[:], frame[1:17])
	d.Seq = binary.BigEndian.Uint64(frame[17:25])
	d.Payload = frame[HeaderSize:]
	return d, nil
}
