// Package streams carries what goes on for a while between ViaVeritas and this
// computer (a terminal, a command's output, a connection into its network) as
// streams on the bridge's socket. ViaVeritas opens one (stream_open, answered
// by its ack); both sides send data (stream_data: base64, numbered by seq, at
// most ChunkSize bytes each); each grants the other room to send more
// (stream_ack, Window bytes at most unanswered); either ends it
// (stream_close). A stream belongs to the socket it was opened on and ends with
// it. What a stream may do is its kind's feature: a kind whose feature isn't
// Effective is refused, and closed as soon as it stops being. A terminal, a
// command or a log opened with p2p may also move its data and acks onto a
// direct channel to the browser (direct.go), and one opened with record is
// recorded by the bridge (Tap). A file read or written for the members' file
// browser (file_get, file_put) goes on that channel only.
package streams

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/utils"
)

const (
	// ChunkSize is the most one stream_data carries: well under the API's 1 MB message limit once in base64.
	ChunkSize = 32 << 10
	// Window is how much a side sends before the other acks it.
	Window = 256 << 10
	// MaxStreams is how many streams one bridge holds open at once.
	MaxStreams = 8

	ackEvery   = Window / 4
	maxPending = 64
)

// Codes a stream closes with.
const (
	CodeDone        = "done"
	CodeFeatureOff  = "feature_off"
	CodePaused      = "paused"
	CodeLimit       = "limit"
	CodeUnknownKind = "unknown_kind"
	CodeInvalid     = "invalid"
	CodeFlow        = "flow"
	// CodeEnded: ended on this computer (its dashboard, or the CLI).
	CodeEnded = "ended"
	CodeError = "error"
	// CodeUnavailable: what the stream needs isn't there (nobody is signed in to run a terminal as).
	CodeUnavailable = "unavailable"
	// CodeIdle, CodeTimeout and CodeTooLong: a terminal left idle, a command past its time, a session past its longest.
	CodeIdle    = "idle"
	CodeTimeout = "timeout"
	CodeTooLong = "max_time"
	// CodeBudget and CodeWindow: an AI session past its output budget, or past the window it was armed for.
	CodeBudget = "budget"
	CodeWindow = "window"
	// CodeNoChannel and CodeChannelLost: a stream that goes on its direct
	// channel only (a file read or written) got none in time, or lost it.
	CodeNoChannel   = "no_channel"
	CodeChannelLost = "channel_lost"
)

// Kinds of stream for an AI session's shell and its one-off commands (feature
// ai_sessions), and for a member's file browser, the session its data channel
// belongs to, and a file read or written over that channel (feature
// files_remote). Their params are in internal/protocol.
const (
	KindAIShell = "ai_shell"
	KindAIExec  = "ai_exec"
	KindFiles   = "files"
	KindFileGet = "file_get"
	KindFilePut = "file_put"
)

// Refusal is a kind's check refusing a stream with a code of its own (a
// proxy's target not on the list: "not_allowed"); any other error refuses it
// as CodeUnavailable.
type Refusal struct{ Code, Message string }

func (r *Refusal) Error() string { return r.Message }

// ErrClosed is what Read and Write answer once the stream has ended.
var ErrClosed = errors.New("the stream is closed")

// Sender emits events on the socket the streams were opened on. Data
// (control false) waits behind acks, closes and pings.
type Sender interface {
	Emit(ctx context.Context, event string, data any, control bool) error
}

// User is who opened a stream in ViaVeritas.
type User struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// Size is a terminal's, in characters.
type Size struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// Handler runs one stream until it's done. The stream closes when it returns:
// with CodeDone for nil, else CodeError and the error's message.
type Handler func(s *Stream) error

// Open is what stream_open carries. Window is how much the bridge may send
// before ViaVeritas acks it.
type Open struct {
	ID     string          `json:"id"`
	Kind   string          `json:"kind"`
	User   User            `json:"user"`
	Params json.RawMessage `json:"params,omitempty"`
	Window int             `json:"window,omitempty"`
	// P2P: the browser may offer a data channel for the stream (rtc_offer).
	P2P bool `json:"p2p,omitempty"`
	// Record: the bridge records what the stream sends, and ViaVeritas records none of it.
	Record bool `json:"record,omitempty"`
}

// OpenAnswer is stream_open's ack. Window is how much ViaVeritas may send
// before the bridge acks it.
type OpenAnswer struct {
	OK      bool   `json:"ok"`
	Window  int    `json:"window,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type dataMsg struct {
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
	D   string `json:"d"`
}

type ackMsg struct {
	ID string `json:"id"`
	// Bytes is room granted on a stream that doesn't go direct, and all that was
	// read since it opened on one that does (p2p), so either path's newest wins.
	Bytes int64 `json:"bytes"`
	// Reset: whoever reads the stream lost what was in flight (it came back from
	// a dropped connection), so all of the window is free again.
	Reset bool `json:"reset,omitempty"`
}

type closeMsg struct {
	ID       string `json:"id"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	// What went each way, for ViaVeritas's record of the session.
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
}

type resizeMsg struct {
	ID string `json:"id"`
	Size
}

// Info is an open stream, as the dashboard lists it.
type Info struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	User     User      `json:"user"`
	OpenedAt time.Time `json:"opened_at"`
	BytesIn  int64     `json:"bytes_in"`
	BytesOut int64     `json:"bytes_out"`
	// Detail is what the kind's handler said of it (Describe): an AI session's who, why and until when.
	Detail json.RawMessage `json:"detail,omitempty"`
}

type kind struct {
	feature config.Feature
	max     int
	check   func(Open) error
	handler Handler
}

// Registry holds the kinds of stream this bridge offers and those open now.
type Registry struct {
	mu       sync.Mutex
	kinds    map[string]kind
	open     map[string]*Stream
	sender   Sender
	ctx      context.Context
	config   func() config.Config
	recorder func(id string) Tap
}

// New is an empty registry.
func New() *Registry {
	return &Registry{kinds: map[string]kind{}, open: map[string]*Stream{}, config: config.LoadOrDefaults}
}

// Default is the service's registry: the socket attaches to it, the dashboard lists it.
var Default = New()

// Handle offers a kind of stream: feature decides whether it may run ("" for
// always), max how many of it may be open at once (0: MaxStreams).
func (r *Registry) Handle(name string, feature config.Feature, max int, h Handler) {
	r.HandleChecked(name, feature, max, nil, h)
}

// HandleChecked offers a kind of stream whose check says, before the stream is
// answered, whether what it needs is there: its error refuses the stream as
// CodeUnavailable, with its text as the reason.
func (r *Registry) HandleChecked(name string, feature config.Feature, max int, check func(Open) error, h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kinds[name] = kind{feature: feature, max: max, check: check, handler: h}
}

// SetConfig is where the registry reads the switches from.
func (r *Registry) SetConfig(fn func() config.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.config = fn
}

// SetRecorder is what records a stream opened with record: the stream's id
// is its session's. Without one, or when it gives none, such a stream is refused.
func (r *Registry) SetRecorder(fn func(id string) Tap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorder = fn
}

// Attach takes a new socket: streams open on it from now on.
func (r *Registry) Attach(ctx context.Context, s Sender) {
	r.Detach()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctx, r.sender = ctx, s
}

// Detach ends every stream with the socket they were on: nothing is sent, the
// socket is gone.
func (r *Registry) Detach() {
	r.mu.Lock()
	open := r.open
	r.open = map[string]*Stream{}
	r.sender, r.ctx = nil, nil
	r.mu.Unlock()
	for _, s := range open {
		s.stop()
	}
}

// Open answers a stream_open, starting its handler when it may run.
func (r *Registry) Open(o Open) OpenAnswer {
	// The kind's own check runs outside the lock: it may ask the system (who is
	// signed in). It runs only for a kind this computer lets run now.
	r.mu.Lock()
	k, known := r.kinds[o.Kind]
	current := r.config
	r.mu.Unlock()
	if known && k.feature != "" {
		if code, msg := refusal(current(), k.feature); code != "" {
			return OpenAnswer{Code: code, Message: msg}
		}
	}
	if known && k.check != nil {
		if err := k.check(o); err != nil {
			var refusal *Refusal
			if errors.As(err, &refusal) {
				return OpenAnswer{Code: refusal.Code, Message: refusal.Message}
			}
			return OpenAnswer{Code: CodeUnavailable, Message: err.Error()}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sender == nil {
		return OpenAnswer{Code: CodeInvalid, Message: "the bridge isn't connected"}
	}
	if o.ID == "" {
		return OpenAnswer{Code: CodeInvalid, Message: "the stream has no id"}
	}
	if _, taken := r.open[o.ID]; taken {
		return OpenAnswer{Code: CodeInvalid, Message: "a stream with that id is open"}
	}
	k, ok := r.kinds[o.Kind]
	if !ok {
		return OpenAnswer{Code: CodeUnknownKind, Message: "this bridge has no " + o.Kind + " streams"}
	}
	if o.Kind == KindFiles {
		// The file browser's session carries no data: its transfers go direct, each a stream of its own.
		o.P2P = false
	}
	if o.P2P && !directKinds[o.Kind] {
		return OpenAnswer{Code: CodeInvalid, Message: "a " + o.Kind + " stream can't go direct"}
	}
	if o.Record && !recordKinds[o.Kind] {
		return OpenAnswer{Code: CodeInvalid, Message: "a " + o.Kind + " stream isn't recorded by the bridge"}
	}
	if channelOnlyKinds[o.Kind] && (!o.P2P || o.Record) {
		return OpenAnswer{Code: CodeInvalid, Message: "a " + o.Kind + " stream goes direct only, and is never recorded"}
	}
	if k.feature != "" {
		if code, msg := refusal(r.config(), k.feature); code != "" {
			return OpenAnswer{Code: code, Message: msg}
		}
	}
	if len(r.open) >= MaxStreams {
		return OpenAnswer{Code: CodeLimit, Message: "too many streams are open on this bridge"}
	}
	if k.max > 0 {
		n := 0
		for _, s := range r.open {
			if s.Kind == o.Kind {
				n++
			}
		}
		if n >= k.max {
			return OpenAnswer{Code: CodeLimit, Message: "too many " + o.Kind + " streams are open on this bridge"}
		}
	}

	var tap Tap
	if o.Record {
		if r.recorder != nil {
			tap = r.recorder(o.ID)
		}
		if tap == nil {
			return OpenAnswer{Code: CodeUnavailable, Message: "this bridge can't record the session now"}
		}
	}

	window := o.Window
	if window <= 0 || window > Window {
		window = Window
	}
	ctx, cancel := context.WithCancel(r.ctx)
	s := &Stream{
		ID: o.ID, Kind: o.Kind, User: o.User, Params: o.Params, OpenedAt: time.Now(),
		r: r, sender: r.sender, sockCtx: r.ctx, ctx: ctx, cancel: cancel,
		credit: window, window: window,
		notify: make(chan struct{}, 1), creditNotify: make(chan struct{}, 1),
		resizes: make(chan Size, 4), pending: map[uint64][]byte{},
		p2p: o.P2P, tap: tap,
	}
	switch {
	case channelOnlyKinds[o.Kind]:
		s.channelOnly, s.chReady = true, make(chan struct{})
	case o.P2P:
		s.tail = make([]byte, 0, TailBytes)
	}
	r.open[o.ID] = s
	logx.Info("streams", "opened %s stream %s for %s", o.Kind, short(o.ID), who(o.User))
	go func() {
		defer func() {
			if p := recover(); p != nil {
				logx.Error("streams", "%s stream %s failed: %v", o.Kind, short(o.ID), p)
				s.end(CodeError, "the bridge failed while running it", nil)
			}
		}()
		err := k.handler(s)
		if err != nil {
			s.end(CodeError, err.Error(), nil)
			return
		}
		s.end(CodeDone, "", nil)
	}()
	return OpenAnswer{OK: true, Window: Window}
}

// Refuses is why what runs under feature f may not run now (CodeFeatureOff or
// CodePaused, with its message), or "": ViaVeritas maps the codes the same
// wherever they come back.
func Refuses(cfg config.Config, f config.Feature) (code, message string) { return refusal(cfg, f) }

// refusal is why a stream of a kind under feature may not run now, or "".
func refusal(cfg config.Config, f config.Feature) (code, message string) {
	switch {
	case !cfg.Allows(f):
		return CodeFeatureOff, "it is switched off on this computer"
	case cfg.Paused(f):
		return CodePaused, "remote access is paused on this computer"
	case !cfg.PortalAllows(f):
		return CodeFeatureOff, "it is switched off in ViaVeritas"
	}
	return "", ""
}

func (r *Registry) get(id string) *Stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open[id]
}

// Data takes a stream_data: called by the socket's reader, it never blocks.
func (r *Registry) Data(raw json.RawMessage) {
	var m dataMsg
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	s := r.get(m.ID)
	if s == nil {
		return
	}
	if s.channelOnly {
		s.end(CodeFlow, "data for a stream that goes direct only came on the socket", nil)
		return
	}
	if len(m.D) > base64.StdEncoding.EncodedLen(ChunkSize) {
		s.end(CodeFlow, "a chunk was larger than a stream's chunks can be", nil)
		return
	}
	b, err := base64.StdEncoding.DecodeString(m.D)
	if err != nil {
		s.end(CodeInvalid, "unreadable data", nil)
		return
	}
	if len(b) > ChunkSize {
		s.end(CodeFlow, "a chunk was larger than a stream's chunks can be", nil)
		return
	}
	s.receive(m.Seq, b)
}

// Ack takes a stream_ack: room to send more.
func (r *Registry) Ack(raw json.RawMessage) {
	var m ackMsg
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	if s := r.get(m.ID); s != nil && !s.channelOnly {
		if s.p2p {
			s.acked(m.Bytes, m.Reset)
		} else {
			s.grant(int(min(m.Bytes, int64(Window))), m.Reset)
		}
	}
}

// Close takes a stream_close: ViaVeritas ended it.
func (r *Registry) Close(raw json.RawMessage) {
	var m closeMsg
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	if s := r.get(m.ID); s != nil {
		s.closeRemote(m.Code, m.Message)
	}
}

// Resize takes a stream_resize: a terminal's new size.
func (r *Registry) Resize(raw json.RawMessage) {
	var m resizeMsg
	if json.Unmarshal(raw, &m) != nil || m.Cols <= 0 || m.Rows <= 0 {
		return
	}
	if s := r.get(m.ID); s != nil {
		select {
		case s.resizes <- m.Size:
		default: // the handler hasn't taken the last ones: the newest is what counts
			select {
			case <-s.resizes:
			default:
			}
			select {
			case s.resizes <- m.Size:
			default:
			}
		}
	}
}

// End closes a stream from this computer, saying why; false when it isn't open.
func (r *Registry) End(id, code, message string) bool {
	s := r.get(id)
	if s == nil {
		return false
	}
	s.end(code, message, nil)
	return true
}

// Enforce closes the streams whose feature cfg no longer lets run.
func (r *Registry) Enforce(cfg config.Config) {
	r.mu.Lock()
	var stop []*Stream
	for _, s := range r.open {
		if f := r.kinds[s.Kind].feature; f != "" {
			if code, _ := refusal(cfg, f); code != "" {
				stop = append(stop, s)
			}
		}
	}
	r.mu.Unlock()
	for _, s := range stop {
		code, msg := refusal(cfg, r.kinds[s.Kind].feature)
		s.end(code, msg, nil)
	}
}

// List is every open stream, oldest first.
func (r *Registry) List() []Info {
	r.mu.Lock()
	out := make([]Info, 0, len(r.open))
	for _, s := range r.open {
		out = append(out, s.info())
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].OpenedAt.Before(out[j].OpenedAt) })
	return out
}

func (r *Registry) remove(s *Stream) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open[s.ID] == s {
		delete(r.open, s.ID)
	}
}

// Stream is one open stream, as its handler sees it: an io.Reader of what
// ViaVeritas sends and an io.Writer back. Write from one goroutine at a time.
type Stream struct {
	ID       string
	Kind     string
	User     User
	Params   json.RawMessage
	OpenedAt time.Time

	r       *Registry
	sender  Sender
	sockCtx context.Context
	ctx     context.Context
	cancel  context.CancelFunc

	mu           sync.Mutex
	inbound      [][]byte
	queued       int
	consumed     int
	nextIn       uint64
	pending      map[uint64][]byte
	pendingBytes int
	remoteClosed bool
	remoteCode   string
	closed       bool
	credit       int
	window       int
	nextOut      uint64
	notify       chan struct{}
	creditNotify chan struct{}
	resizes      chan Size

	wmu      sync.Mutex
	finished sync.Once
	bytesIn  atomic.Int64
	bytesOut atomic.Int64
	detail   atomic.Pointer[json.RawMessage]
	endedAs  atomic.Pointer[string]

	// A stream that goes direct (p2p), under mu: its channel while one is open,
	// what it sent and what was acked of it (bytes since it opened), the pieces
	// not acked yet, what it read and acked of what came in, and its newest output.
	p2p     bool
	ch      Channel
	sent    int64
	ackOut  int64
	ackBase int64
	unacked []piece
	readAll int64
	ackedIn int64
	tail    []byte

	// channelOnly: data and acks go on the channel and nowhere else; chReady
	// closes once it has one.
	channelOnly bool
	chReady     chan struct{}

	tap Tap
}

// Context ends when the stream does.
func (s *Stream) Context() context.Context { return s.ctx }

// Resizes are a terminal's new sizes, newest last.
func (s *Stream) Resizes() <-chan Size { return s.resizes }

func (s *Stream) info() Info {
	i := Info{ID: s.ID, Kind: s.Kind, User: s.User, OpenedAt: s.OpenedAt, BytesIn: s.bytesIn.Load(), BytesOut: s.bytesOut.Load()}
	if d := s.detail.Load(); d != nil {
		i.Detail = *d
	}
	return i
}

// Describe is what the dashboard and the CLI show of the stream besides its
// kind and who opened it.
func (s *Stream) Describe(v any) {
	if b, err := json.Marshal(v); err == nil {
		raw := json.RawMessage(b)
		s.detail.Store(&raw)
	}
}

// EndedWith is the code this side closed the stream with (End, Enforce, the
// handler's Close), or "" while it is open, and when ViaVeritas closed it or
// the socket went.
func (s *Stream) EndedWith() string {
	if c := s.endedAs.Load(); c != nil {
		return *c
	}
	return ""
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// receive queues data in seq order, holding what comes early.
func (s *Stream) receive(seq uint64, b []byte) {
	s.mu.Lock()
	if s.closed || s.remoteClosed {
		s.mu.Unlock()
		return
	}
	switch {
	case seq < s.nextIn:
		s.mu.Unlock()
		return // seen already
	case seq > s.nextIn:
		if _, seen := s.pending[seq]; seen {
			s.mu.Unlock()
			return
		}
		s.pending[seq] = b
		s.pendingBytes += len(b)
		if len(s.pending) > maxPending || s.queued+s.pendingBytes > Window {
			s.mu.Unlock()
			s.end(CodeFlow, "data arrived out of order", nil)
			return
		}
		s.mu.Unlock()
		return
	}
	s.push(b)
	for {
		next, ok := s.pending[s.nextIn]
		if !ok {
			break
		}
		delete(s.pending, s.nextIn)
		s.pendingBytes -= len(next)
		s.push(next)
	}
	over := s.queued+s.pendingBytes > Window
	s.mu.Unlock()
	if over {
		s.end(CodeFlow, "more data arrived than the bridge made room for", nil)
		return
	}
	wake(s.notify)
}

// push appends in-order data; s.mu is held.
func (s *Stream) push(b []byte) {
	s.nextIn++
	if len(b) == 0 {
		return
	}
	s.inbound = append(s.inbound, b)
	s.queued += len(b)
	s.bytesIn.Add(int64(len(b)))
}

// Read is what ViaVeritas sent, in order. io.EOF once it ended the stream and
// everything it sent was read.
func (s *Stream) Read(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if len(s.inbound) > 0 {
			head := s.inbound[0]
			n := copy(p, head)
			if n < len(head) {
				s.inbound[0] = head[n:]
			} else {
				s.inbound[0] = nil
				s.inbound = s.inbound[1:]
			}
			s.queued -= n
			s.consumed += n
			s.readAll += int64(n)
			grant := 0
			if s.consumed >= ackEvery && !s.closed {
				grant, s.consumed = s.consumed, 0
			}
			ch, all := s.ch, s.readAll
			if grant > 0 && s.p2p {
				s.ackedIn = all
			}
			s.mu.Unlock()
			switch {
			case grant > 0 && s.p2p:
				s.sendAck(ch, all)
			case grant > 0:
				_ = s.sender.Emit(s.sockCtx, "stream_ack", ackMsg{ID: s.ID, Bytes: int64(grant)}, true)
			}
			return n, nil
		}
		if s.remoteClosed || s.closed {
			s.mu.Unlock()
			return 0, io.EOF
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-s.ctx.Done():
		}
	}
}

// Write sends p to ViaVeritas in chunks, waiting for room when it has none.
func (s *Stream) Write(p []byte) (int, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	total := 0
	for len(p) > 0 {
		n := min(len(p), ChunkSize)
		var seq uint64
		var ch Channel
		for {
			s.mu.Lock()
			if s.closed || s.remoteClosed {
				s.mu.Unlock()
				return total, ErrClosed
			}
			if s.credit > 0 {
				n = min(n, s.credit)
				s.credit -= n
				seq = s.nextOut
				s.nextOut++
				if s.p2p {
					s.keep(seq, p[:n])
					ch = s.ch
				}
				s.mu.Unlock()
				break
			}
			s.mu.Unlock()
			select {
			case <-s.creditNotify:
			case <-s.ctx.Done():
				return total, ErrClosed
			}
		}
		if s.tap != nil {
			s.tap.Write(p[:n])
		}
		if err := s.sendPiece(ch, seq, p[:n]); err != nil {
			return total, ErrClosed
		}
		s.bytesOut.Add(int64(n))
		p = p[n:]
		total += n
	}
	return total, nil
}

func (s *Stream) grant(bytes int, reset bool) {
	s.mu.Lock()
	if reset {
		s.credit = s.window
	} else if bytes > 0 {
		s.credit = min(s.credit+bytes, s.window)
	}
	s.mu.Unlock()
	wake(s.creditNotify)
}

// Exit closes the stream with what a command ended with.
func (s *Stream) Exit(code int) {
	s.end(CodeDone, "", &code)
}

// Close ends the stream from this side, saying why (CodeIdle, CodeTimeout…).
func (s *Stream) Close(code, message string) {
	s.end(code, message, nil)
}

// Info tells ViaVeritas something about the stream while it is open (what a
// terminal runs as): a stream_info event carrying fields and the stream's id.
func (s *Stream) Info(fields map[string]any) {
	msg := map[string]any{}
	for k, v := range fields {
		msg[k] = v
	}
	msg["id"] = s.ID
	_ = s.sender.Emit(s.sockCtx, "stream_info", msg, true)
}

// end closes the stream from this side, telling ViaVeritas why, once.
func (s *Stream) end(code, message string, exitCode *int) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	tell, remote := !s.remoteClosed, s.remoteCode
	if tell {
		s.endedAs.Store(&code)
	}
	// What is still on its way over the channel goes again on the socket, ahead of the close.
	var again []piece
	if s.ch != nil {
		if !s.channelOnly {
			again = append([]piece(nil), s.unacked...)
		}
		s.ch = nil
	}
	s.mu.Unlock()
	if tell && s.sockCtx.Err() == nil {
		for _, pc := range again {
			_ = s.sender.Emit(s.sockCtx, "stream_data", dataMsg{ID: s.ID, Seq: pc.seq, D: base64.StdEncoding.EncodeToString(pc.data)}, false)
		}
		// Queued with the data, behind what the stream sent before it: as control it could overtake its last chunks.
		_ = s.sender.Emit(s.sockCtx, "stream_close", closeMsg{ID: s.ID, Code: code, Message: message, ExitCode: exitCode, BytesIn: s.bytesIn.Load(), BytesOut: s.bytesOut.Load()}, false)
	}
	// ViaVeritas closed it: once its handler is done, the close goes back with
	// ViaVeritas's code and what went each way, for its record. A close for
	// a stream the bridge no longer has is let be, so this never answers itself.
	if !tell && s.sockCtx.Err() == nil {
		_ = s.sender.Emit(s.sockCtx, "stream_close", closeMsg{ID: s.ID, Code: remote, BytesIn: s.bytesIn.Load(), BytesOut: s.bytesOut.Load()}, false)
	}
	s.finish(code)
}

// closeRemote: ViaVeritas ended the stream, with its reason in the log; what it
// sent before still reads.
func (s *Stream) closeRemote(code, message string) {
	s.mu.Lock()
	if s.closed || s.remoteClosed {
		s.mu.Unlock()
		return
	}
	s.remoteClosed, s.remoteCode = true, code
	s.mu.Unlock()
	wake(s.notify)
	why := "remote"
	if code != "" {
		why += " " + code
	}
	if message != "" {
		why += fmt.Sprintf(" %q", message[:min(len(message), 200)])
	}
	s.finish(why)
}

// stop ends the stream with its socket: there is nothing to tell.
func (s *Stream) stop() {
	s.mu.Lock()
	already := s.closed
	s.closed = true
	s.mu.Unlock()
	if !already {
		s.finish("gone")
	}
}

func (s *Stream) finish(why string) {
	s.finished.Do(func() {
		s.cancel()
		if s.tap != nil {
			s.tap.Close()
		}
		wake(s.notify)
		wake(s.creditNotify)
		s.r.remove(s)
		logx.Info("streams", "closed %s stream %s (%s; %d bytes in, %d out)", s.Kind, short(s.ID), why, s.bytesIn.Load(), s.bytesOut.Load())
	})
}

// Echo sends back what it reads: how the API checks a bridge's streams end to end.
func Echo(s *Stream) error {
	buf := make([]byte, ChunkSize)
	for {
		n, err := s.Read(buf)
		if n > 0 {
			if _, werr := s.Write(buf[:n]); werr != nil {
				return nil
			}
		}
		if err != nil {
			return nil
		}
	}
}

func init() {
	Default.Handle("echo", "", 2, Echo)
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func who(u User) string {
	u.Name, u.Email, u.ID = utils.Printable(u.Name, false), utils.Printable(u.Email, false), utils.Printable(u.ID, false)
	switch {
	case u.Name != "" && u.Email != "":
		return u.Name + " <" + u.Email + ">"
	case u.Email != "":
		return u.Email
	case u.Name != "":
		return u.Name
	case u.ID != "":
		return u.ID
	}
	return "ViaVeritas"
}
