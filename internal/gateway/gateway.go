// Package gateway keeps the bridge's connection to ViaVeritas: a WebSocket to
// bridge-gateway at its gateway_url, speaking viaveritas-bridge.4 as the
// gateway's PROTOCOL.md sets it out. The bridge says hello, the gateway
// welcomes it, and from then on the bridge heartbeats on it, sends its
// reports (internal/outbox), answers what ViaVeritas asks (file commands,
// updates, diagnostics, file operations, WebRTC offers…), takes what it sends
// (its switches, live metrics, WebRTC candidates), asks it for recording
// uploads, and carries streams (internal/streams), their bytes in binary frames.
//
// One goroutine reads, one writes. The writer sends control frames (answers,
// acks, the heartbeat) ahead of the rest, so a busy stream never delays them.
// The reader hands stream frames to the registry in the order they came.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"bridge/internal/commands"
	"bridge/internal/config"
	"bridge/internal/heartbeat"
	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/streams"
	"bridge/internal/utils"
)

const (
	minBackoff     = 1 * time.Second
	maxBackoff     = 30 * time.Second
	refusedBackoff = 5 * time.Minute
	healthyWindow  = 60 * time.Second
	writeTimeout   = 10 * time.Second
	dialTimeout    = 20 * time.Second
	welcomeWait    = 20 * time.Second
	heartbeatWait  = 20 * time.Second
	// goawayAtMost bounds the wait a goaway asks for.
	goawayAtMost = 5 * time.Minute
)

// silentFor is how long the connection may go without a frame or a ping
// before it is taken for dead; the gateway pings every 25 seconds. Tests shorten it.
var silentFor = 60 * time.Second

var (
	// errRefused: the gateway turned the bridge's credentials down (401, or
	// close 4401). Trying again soon won't change that.
	errRefused = errors.New("ViaVeritas refused this bridge's credentials")
	// errNoGateway: the bridge was paired before the claim named its gateway.
	errNoGateway = errors.New("this bridge has no address to connect to ViaVeritas: pair it again")
	// errAtOnce: the gateway's pod stopped (close 1001); another takes the bridge now.
	errAtOnce = errors.New("the gateway went away")
	errGone   = errors.New("the connection closed")
)

// ErrNotConnected: there is no connection to the gateway now.
var ErrNotConnected = errors.New("the bridge isn't connected to ViaVeritas")

// ErrTooLarge: the frame is over protocol.MaxFrame, and wasn't sent.
var ErrTooLarge = errors.New("the frame is over the gateway's limit")

// goaway is the gateway asking the bridge to connect again after wait.
type goaway struct{ wait time.Duration }

func (g *goaway) Error() string {
	return fmt.Sprintf("the gateway asked to connect again in %s", g.wait)
}

// Status is the connection as it stands, for the dashboard and `bridge status`.
type Status struct {
	Connected bool   `json:"connected"`
	Since     string `json:"since,omitempty"`
	// Error is why the last connection ended, or why there is none.
	Error string `json:"error,omitempty"`
	// Refused: ViaVeritas refused its credentials; pairing again fixes it.
	Refused bool `json:"refused,omitempty"`
}

// A Handler answers an ask or takes a send from ViaVeritas; what it returns
// is an ask's answer. It runs in a goroutine of its own.
type Handler func(ctx context.Context, data json.RawMessage) any

// A ThenHandler answers as a Handler does; then, what it returned runs once the
// answer is queued, so what then sends goes after it (a WebRTC answer's
// candidates after the answer).
type ThenHandler func(ctx context.Context, data json.RawMessage) (answer any, then func())

// Reports is the outbox: Run sends its reports on one connection until ctx
// ends, Ack takes their acks.
type Reports interface {
	Run(ctx context.Context, send func(frame []byte) error)
	Ack(id string, data json.RawMessage)
}

var (
	hooksMu      sync.Mutex
	handlers     = map[string]Handler{}
	thenHandlers = map[string]ThenHandler{}
	onConn       []func(ctx context.Context)
	onBeat       func(heartbeat.Answer)
	reports      Reports

	statusMu sync.Mutex
	status   Status
	current  *conn

	connects atomic.Int64
)

// Handle answers an event ViaVeritas asks or sends.
func Handle(event string, h Handler) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	handlers[event] = h
}

// HandleThen answers an event ViaVeritas asks with h.
func HandleThen(event string, h ThenHandler) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	thenHandlers[event] = h
}

// OnConnect runs fn each time the gateway welcomes the bridge, in a goroutine
// of its own, with a context that ends with the connection.
func OnConnect(fn func(ctx context.Context)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	onConn = append(onConn, fn)
}

// OnHeartbeat runs fn with each heartbeat ViaVeritas took.
func OnHeartbeat(fn func(heartbeat.Answer)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	onBeat = fn
}

// UseReports sends r's reports on each connection.
func UseReports(r Reports) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	reports = r
}

// Reconnects is how often the bridge connected again since it started.
func Reconnects() int { return int(max(connects.Load()-1, 0)) }

// CurrentStatus is the connection as it stands now.
func CurrentStatus() Status {
	statusMu.Lock()
	defer statusMu.Unlock()
	return status
}

func setStatus(s Status) {
	statusMu.Lock()
	status = s
	statusMu.Unlock()
}

func connected() *conn {
	statusMu.Lock()
	defer statusMu.Unlock()
	return current
}

// Send sends an event to ViaVeritas with no answer (WebRTC signalling),
// behind the streams' data. ErrNotConnected while there is no connection.
func Send(event string, data any) error {
	c := connected()
	if c == nil {
		return ErrNotConnected
	}
	raw, err := protocol.Marshal(data)
	if err != nil {
		return err
	}
	return c.message(c.ctx, protocol.Message{Type: protocol.TypeSend, Event: event, Data: raw}, false)
}

// Ask asks ViaVeritas something and waits up to timeout for its answer's
// data. An answer with an error is a *protocol.AnswerError.
func Ask(ctx context.Context, event string, data any, timeout time.Duration) (json.RawMessage, error) {
	c := connected()
	if c == nil {
		return nil, ErrNotConnected
	}
	return c.exchange(ctx, protocol.Message{Type: protocol.TypeAsk, Event: event}, data, timeout, false)
}

// Run keeps one connection to the gateway until ctx ends. However it ends, it
// connects again: after a second, doubling up to 30 seconds while
// connections keep ending within a minute, back to a second after a healthy
// one; after 5 minutes when its credentials were refused; at once when the
// gateway's pod went away; after the wait a goaway asked for. A bridge with no
// gateway_url waits for one.
func Run(ctx context.Context, live *config.Live) {
	streams.Default.SetConfig(live.Get)
	moved := make(chan struct{}, 1)
	live.OnChange(func(old, next config.Config) {
		if config.SwitchesChanged(old, next) {
			streams.Default.Enforce(next)
		}
		if old.GatewayURL != next.GatewayURL || old.ClientID != next.ClientID {
			select {
			case moved <- struct{}{}:
			default:
			}
		}
	})

	backoff := minBackoff
	warned := false
	for ctx.Err() == nil {
		cfg := live.Get()
		if _, ok := config.CleanGatewayURL(cfg.GatewayURL); !ok {
			if !warned {
				logx.Warn("gateway", "%v; until then it syncs, and nothing from ViaVeritas reaches it", errNoGateway)
				warned = true
			}
			setStatus(Status{Error: errNoGateway.Error()})
			select {
			case <-ctx.Done():
				return
			case <-moved:
			}
			continue
		}
		warned = false

		start := time.Now()
		err := serveConn(ctx, live, cfg)
		if ctx.Err() != nil {
			setStatus(Status{})
			return
		}
		if time.Since(start) > healthyWindow {
			backoff = minBackoff
		}
		wait, grow := jitter(backoff), true
		var away *goaway
		switch {
		case errors.As(err, &away):
			wait, grow, backoff = away.wait, false, minBackoff
		case errors.Is(err, errRefused):
			wait, grow = refusedBackoff, false
		case errors.Is(err, errAtOnce):
			wait, grow = 0, false
		}
		setStatus(Status{Error: errText(err), Refused: errors.Is(err, errRefused)})
		logx.Warn("gateway", "disconnected (%v); connecting again in %s", err, wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if grow {
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

// jitter spreads a wait over ±20%, so bridges that lost the gateway together
// don't all come back in the same instant.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.4-0.2)*float64(d))
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// noRedirects dials the gateway where it was asked to and nowhere else: a
// redirect would carry the bridge's credentials to another address.
var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type out struct {
	binary bool
	b      []byte
}

// conn is one connection: what the reader and the handlers send goes through
// its two queues to the writer.
type conn struct {
	ws   *websocket.Conn
	ctx  context.Context
	ctrl chan out
	data chan out
	dead chan struct{}
	once sync.Once
	err  error

	heard  atomic.Int64
	silent time.Duration

	waitMu  sync.Mutex
	waiting map[string]chan protocol.Message

	// The pairing it signed in as: what it is told is for that bridge alone.
	bridgeID, clientID string
}

func newConn(ctx context.Context, ws *websocket.Conn, cfg config.Config) *conn {
	c := &conn{
		ws: ws, ctx: ctx, ctrl: make(chan out, 64), data: make(chan out, 16), dead: make(chan struct{}),
		waiting: map[string]chan protocol.Message{}, bridgeID: cfg.BridgeID, clientID: cfg.ClientID,
		silent: silentFor,
	}
	c.heard.Store(time.Now().UnixNano())
	return c
}

// fail ends the connection once, remembering why.
func (c *conn) fail(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.dead)
	})
}

func (c *conn) enqueue(ctx context.Context, o out, control bool) error {
	if len(o.b) > protocol.MaxFrame {
		return fmt.Errorf("%w (%d bytes)", ErrTooLarge, len(o.b))
	}
	q := c.data
	if control {
		q = c.ctrl
	}
	select {
	case q <- o:
		return nil
	case <-c.dead:
		return errGone
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *conn) message(ctx context.Context, m protocol.Message, control bool) error {
	b, err := protocol.Encode(m)
	if err != nil {
		return err
	}
	return c.enqueue(ctx, out{b: b}, control)
}

// Text sends a stream's text frame (streams.Sender).
func (c *conn) Text(ctx context.Context, typ, id string, data any, control bool) error {
	raw, err := protocol.Marshal(data)
	if err != nil {
		return err
	}
	return c.message(ctx, protocol.Message{Type: typ, ID: id, Data: raw}, control)
}

// Data sends a piece of a stream's bytes (streams.Sender).
func (c *conn) Data(ctx context.Context, id string, seq uint64, b []byte) error {
	u, ok := protocol.ParseUUID(id)
	if !ok {
		return fmt.Errorf("stream %q has no UUID", id)
	}
	return c.enqueue(ctx, out{binary: true, b: protocol.EncodeData(u, seq, b)}, false)
}

// report queues one of the outbox's frames.
func (c *conn) report(frame []byte) error {
	return c.enqueue(c.ctx, out{b: frame}, false)
}

// exchange sends m with data and a new id, and waits for the frame that
// answers it.
func (c *conn) exchange(ctx context.Context, m protocol.Message, data any, timeout time.Duration, control bool) (json.RawMessage, error) {
	raw, err := protocol.Marshal(data)
	if err != nil {
		return nil, err
	}
	m.ID, m.Data = protocol.NewUUIDv7(time.Now()).String(), raw
	answer := make(chan protocol.Message, 1)
	c.waitMu.Lock()
	c.waiting[m.ID] = answer
	c.waitMu.Unlock()
	defer func() {
		c.waitMu.Lock()
		delete(c.waiting, m.ID)
		c.waitMu.Unlock()
	}()
	if err := c.message(ctx, m, control); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	what := m.Event
	if what == "" {
		what = m.Type
	}
	select {
	case got := <-answer:
		if got.Error != nil {
			return nil, got.Error.AsAnswerError()
		}
		return got.Data, nil
	case <-timer.C:
		return nil, fmt.Errorf("%s: no answer in %s", what, timeout)
	case <-c.dead:
		return nil, errGone
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// answered hands an answer to what waits on its id.
func (c *conn) answered(m protocol.Message) {
	c.waitMu.Lock()
	ch := c.waiting[m.ID]
	c.waitMu.Unlock()
	if ch != nil {
		select {
		case ch <- m:
		default:
		}
	}
}

// write runs until the connection fails or ctx ends, control frames first.
func (c *conn) write(ctx context.Context) {
	for {
		var o out
		select {
		case o = <-c.ctrl:
		default:
			select {
			case o = <-c.ctrl:
			case o = <-c.data:
			case <-ctx.Done():
				return
			case <-c.dead:
				return
			}
		}
		typ := websocket.MessageText
		if o.binary {
			typ = websocket.MessageBinary
		}
		wctx, cancel := context.WithTimeout(ctx, writeTimeout)
		err := c.ws.Write(wctx, typ, o.b)
		cancel()
		if err != nil {
			c.fail(fmt.Errorf("write: %w", err))
			return
		}
	}
}

// dial opens the WebSocket, or says why it couldn't.
func dial(ctx context.Context, cfg config.Config, heard *atomic.Int64) (*websocket.Conn, error) {
	hdr := http.Header{}
	hdr.Set("Authorization", cfg.ClientID+":"+cfg.ClientSecret)
	gw, _ := config.CleanGatewayURL(cfg.GatewayURL)
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	ws, res, err := websocket.Dial(dctx, gw+protocol.ConnectPath, &websocket.DialOptions{
		HTTPHeader:   hdr,
		HTTPClient:   noRedirects,
		Subprotocols: []string{protocol.Subprotocol},
		OnPingReceived: func(context.Context, []byte) bool {
			heard.Store(time.Now().UnixNano())
			return true
		},
	})
	if err == nil {
		return ws, nil
	}
	if res == nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	var body struct {
		Code string `json:"code"`
	}
	if res.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		_ = json.Unmarshal(raw, &body)
	}
	if res.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w (HTTP 401)", errRefused)
	}
	code := utils.Printable(body.Code, false)
	if len(code) > 64 {
		code = code[:64]
	}
	if code != "" {
		return nil, fmt.Errorf("the gateway answered HTTP %d (%s)", res.StatusCode, code)
	}
	return nil, fmt.Errorf("the gateway answered HTTP %d", res.StatusCode)
}

// closed is why the gateway closed the connection, read from the error a read ended with.
func closed(err error) error {
	var ce websocket.CloseError
	if !errors.As(err, &ce) {
		return fmt.Errorf("read: %w", err)
	}
	reason := utils.Printable(ce.Reason, false)
	if len(reason) > 200 {
		reason = reason[:200]
	}
	switch int(ce.Code) {
	case protocol.CloseUnauthorized:
		return fmt.Errorf("%w (%s)", errRefused, reason)
	case int(websocket.StatusGoingAway):
		return errAtOnce
	case protocol.CloseProtocol:
		return fmt.Errorf("the gateway refused what the bridge sent: %s", reason)
	case protocol.CloseReplaced:
		return errors.New("a newer connection of this bridge took over")
	}
	if reason != "" {
		return fmt.Errorf("the gateway closed the connection (%d: %s)", ce.Code, reason)
	}
	return fmt.Errorf("the gateway closed the connection (%d)", ce.Code)
}

// serveConn opens one connection, says hello, waits for the welcome, then
// serves it until it drops or ctx ends.
func serveConn(ctx context.Context, live *config.Live, cfg config.Config) error {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var heard atomic.Int64
	ws, err := dial(connCtx, cfg, &heard)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != protocol.Subprotocol {
		_ = ws.Close(websocket.StatusNormalClosure, "")
		return fmt.Errorf("the gateway doesn't speak %s", protocol.Subprotocol)
	}
	ws.SetReadLimit(protocol.MaxFrame)

	hello, _ := protocol.Marshal(protocol.Hello{
		Protocol: config.Protocol, Version: config.DefaultVersion, OS: runtime.GOOS,
		Arch: config.ReleaseArch(), Capabilities: config.Capabilities(),
	})
	frame, _ := protocol.Encode(protocol.Message{Type: protocol.TypeHello, Data: hello})
	wctx, wcancel := context.WithTimeout(connCtx, writeTimeout)
	err = ws.Write(wctx, websocket.MessageText, frame)
	wcancel()
	if err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	welcome, err := readWelcome(connCtx, ws)
	if err != nil {
		return err
	}
	keepGatewayURL(cfg, welcome.GatewayURL)
	every := heartbeat.Interval
	if s := welcome.HeartbeatSeconds; s >= 5 && s <= 300 {
		every = time.Duration(s) * time.Second
	}

	logx.Ok("gateway", "connected (connection %s)", short(welcome.ConnID))
	setStatus(Status{Connected: true, Since: time.Now().UTC().Format(time.RFC3339)})
	connects.Add(1)

	c := newConn(connCtx, ws, cfg)
	go c.write(connCtx)
	streams.Default.Attach(connCtx, c)
	defer streams.Default.Detach()
	statusMu.Lock()
	current = c
	statusMu.Unlock()
	defer func() {
		statusMu.Lock()
		if current == c {
			current = nil
		}
		statusMu.Unlock()
	}()

	hooksMu.Lock()
	hooks := append([]func(context.Context){}, onConn...)
	box := reports
	hooksMu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.heartbeats(connCtx, live, every)
	}()
	if box != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			box.Run(connCtx, c.report)
		}()
	}
	for _, fn := range hooks {
		go fn(connCtx)
	}
	go c.read(connCtx, box)
	go c.watch(connCtx, &heard)

	select {
	case <-connCtx.Done():
		c.fail(connCtx.Err())
	case <-c.dead:
	}
	var away *goaway
	if errors.As(c.err, &away) {
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
	cancel()
	wg.Wait()
	return c.err
}

// readWelcome reads the gateway's answer to hello.
func readWelcome(ctx context.Context, ws *websocket.Conn) (protocol.Welcome, error) {
	var w protocol.Welcome
	rctx, cancel := context.WithTimeout(ctx, welcomeWait)
	defer cancel()
	typ, frame, err := ws.Read(rctx)
	if err != nil {
		return w, closed(err)
	}
	m, err := protocol.Decode(frame)
	if typ != websocket.MessageText || err != nil || m.Type != protocol.TypeWelcome {
		return w, errors.New("the gateway's first frame isn't its welcome")
	}
	if json.Unmarshal(m.Data, &w) != nil || w.Protocol != protocol.Version {
		return w, fmt.Errorf("the gateway speaks protocol %d, not %d", w.Protocol, protocol.Version)
	}
	return w, nil
}

// keepGatewayURL writes the gateway_url a welcome named to the config, for the
// pairing it connected as. It never moves a bridge off wss://.
func keepGatewayURL(cfg config.Config, raw string) {
	if raw == "" {
		return
	}
	gw, ok := config.CleanGatewayURL(raw)
	if !ok || (strings.HasPrefix(cfg.GatewayURL, "wss://") && !strings.HasPrefix(gw, "wss://")) {
		logx.Warn("gateway", "the gateway named an address the bridge doesn't take; it keeps the one it has")
		return
	}
	if gw == cfg.GatewayURL {
		return
	}
	if _, err := config.Update(func(c *config.Config) error {
		if c.BridgeID != cfg.BridgeID || c.ClientID != cfg.ClientID || c.GatewayURL == gw {
			return config.ErrUnchanged
		}
		c.GatewayURL = gw
		return nil
	}); err != nil {
		logx.Warn("gateway", "could not keep the gateway's address: %v", err)
		return
	}
	logx.Info("gateway", "connects to %s from now on", gw)
}

// watch takes the connection for dead once nothing came for c.silent.
func (c *conn) watch(ctx context.Context, heard *atomic.Int64) {
	tick := time.NewTicker(min(c.silent/4, 5*time.Second))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.dead:
			return
		case <-tick.C:
			last := max(heard.Load(), c.heard.Load())
			if time.Since(time.Unix(0, last)) > c.silent {
				c.fail(fmt.Errorf("nothing heard from the gateway for %s", c.silent))
				return
			}
		}
	}
}

// heartbeats sends the heartbeat at once, then every every, or sooner when
// nudged, as heartbeat.Pace allows.
func (c *conn) heartbeats(ctx context.Context, live *config.Live, every time.Duration) {
	for {
		cfg := live.Get()
		sent := time.Now()
		a := c.beat(ctx, cfg)
		if a.OK {
			hooksMu.Lock()
			fn := onBeat
			hooksMu.Unlock()
			if fn != nil {
				fn(a)
			}
		}
		if !heartbeat.Pace(ctx, sent, a, every) {
			return
		}
	}
}

func (c *conn) beat(ctx context.Context, cfg config.Config) heartbeat.Answer {
	data, err := c.exchange(ctx, protocol.Message{Type: protocol.TypeHeartbeat}, heartbeat.Body(cfg), heartbeatWait, true)
	var refused *protocol.AnswerError
	switch {
	case errors.As(err, &refused) && refused.Retry():
		logx.Warn("heartbeat", "ViaVeritas asked to wait: next heartbeat in %s", refused.After)
		return heartbeat.Answer{RetryAfter: refused.After}
	case err != nil && ctx.Err() == nil:
		logx.Warn("heartbeat", "not taken: %v", err)
		return heartbeat.Answer{}
	case err != nil:
		return heartbeat.Answer{}
	}
	logx.Debug("heartbeat", "ok")
	return heartbeat.Apply(cfg, data)
}

// read is the only caller of ws.Read once the welcome came: it hands frames
// on and notices the connection end.
func (c *conn) read(ctx context.Context, box Reports) {
	for {
		typ, frame, err := c.ws.Read(ctx)
		if err != nil {
			c.fail(closed(err))
			return
		}
		c.heard.Store(time.Now().UnixNano())
		if typ == websocket.MessageBinary {
			d, err := protocol.DecodeData(frame)
			if err != nil {
				logx.Debug("gateway", "a binary frame was left aside: %v", err)
				continue
			}
			streams.Default.Data(d.Stream.String(), d.Seq, d.Payload)
			continue
		}
		m, err := protocol.Decode(frame)
		if err != nil {
			logx.Debug("gateway", "a text frame was left aside: %v", err)
			continue
		}
		c.dispatch(ctx, box, m)
	}
}

// streamID is a stream frame's id in its canonical form, or "".
func streamID(m protocol.Message) string {
	u, ok := protocol.ParseUUID(m.ID)
	if !ok {
		return ""
	}
	return u.String()
}

// dispatch runs in the reader: stream frames go to the registry at once and in
// order (it never blocks); asks and sends get a goroutine of their own.
func (c *conn) dispatch(ctx context.Context, box Reports, m protocol.Message) {
	switch m.Type {
	case protocol.TypeHeartbeatAnswer, protocol.TypeAnswer:
		c.answered(m)
	case protocol.TypeReportAck:
		if box != nil {
			box.Ack(m.ID, m.Data)
		}
	case protocol.TypeAsk:
		go c.ask(ctx, m)
	case protocol.TypeSend:
		go c.send(ctx, m)
	case protocol.TypeStreamOpen:
		c.open(ctx, m)
	case protocol.TypeStreamAck:
		if id := streamID(m); id != "" {
			streams.Default.Ack(id, m.Data)
		}
	case protocol.TypeStreamClose:
		if id := streamID(m); id != "" {
			streams.Default.Close(id, m.Data)
		}
	case protocol.TypeStreamResize:
		if id := streamID(m); id != "" {
			streams.Default.Resize(id, m.Data)
		}
	case protocol.TypeGoaway:
		var g protocol.Goaway
		_ = json.Unmarshal(m.Data, &g)
		wait := min(max(time.Duration(g.ReconnectInMS)*time.Millisecond, 0), goawayAtMost)
		c.fail(&goaway{wait: wait})
	}
}

// open answers a stream_open.
func (c *conn) open(ctx context.Context, m protocol.Message) {
	answer := streams.OpenAnswer{Code: streams.CodeInvalid, Message: "unreadable stream_open"}
	id := streamID(m)
	var o streams.Open
	switch {
	case id == "":
		answer.Message = "the stream's id isn't a UUID"
	case json.Unmarshal(m.Data, &o) != nil:
	case o.ID != "" && !strings.EqualFold(o.ID, id):
		answer.Message = "the stream's ids differ"
	default:
		o.ID = id
		answer = streams.Default.Open(o)
	}
	if id == "" {
		id = m.ID
	}
	_ = c.Text(ctx, protocol.TypeStreamOpened, id, answer, true)
}

// reply answers the ask id with data, or with an error.
func (c *conn) reply(ctx context.Context, id string, data any, e *protocol.Error) {
	m := protocol.Message{Type: protocol.TypeAnswer, ID: id, Error: e}
	if e == nil {
		raw, err := protocol.Marshal(data)
		if err != nil {
			m.Error = &protocol.Error{Code: protocol.ErrInvalid, Message: "the answer couldn't be written"}
		} else {
			m.Data = raw
		}
	}
	err := c.message(ctx, m, true)
	if errors.Is(err, ErrTooLarge) {
		err = c.message(ctx, protocol.Message{Type: protocol.TypeAnswer, ID: id, Error: &protocol.Error{Code: protocol.ErrInvalid, Message: "the answer is over the gateway's limit"}}, true)
	}
	if err != nil && ctx.Err() == nil {
		logx.Warn("gateway", "could not answer: %v", err)
	}
}

func (c *conn) ask(ctx context.Context, m protocol.Message) {
	if m.Event == "command" {
		var cmd commands.Command
		if err := json.Unmarshal(m.Data, &cmd); err != nil {
			c.reply(ctx, m.ID, nil, &protocol.Error{Code: protocol.ErrInvalid, Message: "unreadable command"})
			return
		}
		// The folders as they are now: one added since the connection opened counts.
		c.reply(ctx, m.ID, commands.Run(config.LoadOrDefaults(), cmd), nil)
		return
	}
	hooksMu.Lock()
	h, th := handlers[m.Event], thenHandlers[m.Event]
	hooksMu.Unlock()
	switch {
	case th != nil:
		answer, then := th(ctx, m.Data)
		c.reply(ctx, m.ID, answer, nil)
		if then != nil {
			then()
		}
	case h != nil:
		c.reply(ctx, m.ID, h(ctx, m.Data), nil)
	default:
		c.reply(ctx, m.ID, nil, &protocol.Error{Code: protocol.ErrUnknown, Message: "this bridge has no handler for " + utils.Printable(m.Event, false)})
	}
}

func (c *conn) send(ctx context.Context, m protocol.Message) {
	if m.Event == "features" {
		var f struct {
			Portal map[config.Feature]bool `json:"portal"`
		}
		if err := json.Unmarshal(m.Data, &f); err == nil && f.Portal != nil {
			ApplyPortalFeatures(f.Portal, c.bridgeID, c.clientID)
		}
		return
	}
	hooksMu.Lock()
	h := handlers[m.Event]
	hooksMu.Unlock()
	if h != nil {
		h(ctx, m.Data)
	}
}

// ApplyPortalFeatures keeps ViaVeritas's switches as it said them to the
// bridge paired as bridgeID and clientID, under the config's lock so nothing
// else on disk is undone, and never once the bridge was paired again. The
// running service sees the change within config.LiveInterval and closes what
// may no longer run.
func ApplyPortalFeatures(portal map[config.Feature]bool, bridgeID, clientID string) {
	var changed bool
	next, err := config.Update(func(c *config.Config) error {
		if c.BridgeID != bridgeID || c.ClientID != clientID {
			return config.ErrUnchanged
		}
		var n config.Config
		if n, changed = c.WithPortalFeatures(portal); !changed {
			return config.ErrUnchanged
		}
		*c = n
		return nil
	})
	if err != nil {
		logx.Warn("gateway", "could not keep ViaVeritas's switches: %v", err)
		return
	}
	if !changed {
		return
	}
	var off []string
	for _, f := range config.Features {
		if !next.PortalAllows(f) {
			off = append(off, string(f))
		}
	}
	if len(off) == 0 {
		logx.Info("gateway", "ViaVeritas allows every feature")
	} else {
		logx.Info("gateway", "ViaVeritas switched off: %s", strings.Join(off, ", "))
	}
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
