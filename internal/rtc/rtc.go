// Package rtc lets a terminal, a command or a log opened with p2p go direct
// to the member's browser: the browser offers a WebRTC data channel through
// ViaVeritas (rtc_offer, rtc_candidate), the bridge answers, and once the
// channel opens the stream's data and acks move onto it (streams.Channel),
// back to the gateway connection when it closes or fails. A file read or written for the
// file browser (file_get, file_put) goes on its channel only, and ends when
// the channel does. One peer connection per stream,
// its data channel labelled with the stream's id; it ends with the stream.
// UDP only, no TURN: host candidates, the browser's mDNS ones, and
// server-reflexive ones through the STUN servers ViaVeritas names.
package rtc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"

	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/streams"
)

const (
	// MaxPeers is how many peer connections the bridge holds at once: one per stream at most.
	MaxPeers = streams.MaxStreams
	// ConnectTimeout is how long an answered offer has to open its data channel.
	ConnectTimeout = 10 * time.Second

	maxSDP         = 64 << 10
	maxEarly       = 32
	maxCandidate   = 1024
	earlyKeptFor   = 30 * time.Second
	disconnectedAt = 5 * time.Second
	failedAt       = 10 * time.Second
	keepAlive      = 2 * time.Second
)

// Emit sends an event to ViaVeritas with no answer (gateway.Send).
type Emit func(event string, data any) error

// Manager holds the peer connections of the streams that went direct.
type Manager struct {
	reg        *streams.Registry
	emit       Emit
	iceServers func() []string
	api        *webrtc.API
	connectIn  time.Duration

	mu    sync.Mutex
	peers map[string]*peer
	early map[string]*early
}

// early holds candidates that came before their offer was answered.
type early struct {
	at    time.Time
	cands []webrtc.ICECandidateInit
}

// New is a manager for reg's streams; iceServers are the STUN servers to try
// (heartbeat.ICEServers), emit how it signals.
func New(reg *streams.Registry, iceServers func() []string, emit Emit) *Manager {
	return newManager(reg, iceServers, emit, nil)
}

func newManager(reg *streams.Registry, iceServers func() []string, emit Emit, tune func(*webrtc.SettingEngine)) *Manager {
	se := webrtc.SettingEngine{LoggerFactory: quiet{}}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICETimeouts(disconnectedAt, failedAt, keepAlive)
	if tune != nil {
		tune(&se)
	}
	return &Manager{
		reg: reg, emit: emit, iceServers: iceServers, connectIn: ConnectTimeout,
		api:   webrtc.NewAPI(webrtc.WithSettingEngine(se)),
		peers: map[string]*peer{}, early: map[string]*early{},
	}
}

// peer is one stream's peer connection.
type peer struct {
	m      *Manager
	id     string
	pc     *webrtc.PeerConnection
	stream *streams.Stream

	mu      sync.Mutex
	ready   bool
	queued  []webrtc.ICECandidateInit
	holding bool
	held    []*protocol.ICECandidate
	dc      *webrtc.DataChannel
	ch      *channel

	opened  sync.Once
	closing sync.Once
	done    chan struct{}
}

// What an offer that fails answers. pion's own errors quote the SDP, so
// neither they nor an address from one leave the bridge (no log, no answer).
var (
	errOfferNotTaken = errors.New("the offer couldn't be taken")
	errNoAnswer      = errors.New("the bridge couldn't answer the offer")
)

func refuse(code, message string) protocol.RTCOfferAnswer {
	return protocol.RTCOfferAnswer{Code: code, Message: message}
}

// Offer answers rtc_offer: the browser's offer for a stream that goes direct.
// Its candidates go out once the answer has (then).
func (m *Manager) Offer(_ context.Context, raw json.RawMessage) (any, func()) {
	var o protocol.RTCOffer
	if json.Unmarshal(raw, &o) != nil || o.SessionID == "" || o.SDP == "" || len(o.SDP) > maxSDP {
		return refuse(protocol.CodeRTCInvalid, "the offer couldn't be read"), nil
	}
	s := m.reg.Direct(o.SessionID)
	if s == nil {
		return refuse(protocol.CodeRTCUnavailable, "no session that may go direct is open with that id on this bridge"), nil
	}

	m.mu.Lock()
	old := m.peers[o.SessionID]
	if old == nil && len(m.peers) >= MaxPeers {
		m.mu.Unlock()
		return refuse(protocol.CodeRTCLimit, "this bridge holds as many direct connections as it may"), nil
	}
	m.mu.Unlock()
	if old != nil {
		// Replaced by the browser's new offer: the session's state is the new one's to tell.
		old.close("")
	}

	pc, err := m.api.NewPeerConnection(webrtc.Configuration{ICEServers: m.servers()})
	if err != nil {
		logx.Warn("rtc", "no peer connection for %s: %v", short(o.SessionID), err)
		return refuse(protocol.CodeRTCInvalid, "the bridge couldn't make a peer connection"), nil
	}
	p := &peer{m: m, id: o.SessionID, pc: pc, stream: s, holding: true, done: make(chan struct{})}

	m.mu.Lock()
	if len(m.peers) >= MaxPeers || m.reg.Direct(o.SessionID) == nil {
		m.mu.Unlock()
		_ = pc.Close()
		return refuse(protocol.CodeRTCLimit, "this bridge holds as many direct connections as it may"), nil
	}
	m.peers[o.SessionID] = p
	m.mu.Unlock()

	pc.OnICECandidate(p.candidate)
	pc.OnDataChannel(p.dataChannel)
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed:
			p.close(protocol.RTCFailed)
		case webrtc.PeerConnectionStateClosed:
			p.close(protocol.RTCClosed)
		}
	})

	answer, err := p.answer(o.SDP)
	if err != nil {
		p.close("")
		return refuse(protocol.CodeRTCInvalid, err.Error()), nil
	}
	go p.watch()
	return protocol.RTCOfferAnswer{OK: true, SDP: answer}, p.release
}

func (p *peer) answer(sdp string) (string, error) {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return "", errOfferNotTaken
	}
	ans, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return "", errNoAnswer
	}
	if err := p.pc.SetLocalDescription(ans); err != nil {
		return "", errNoAnswer
	}
	p.m.mu.Lock()
	var got []webrtc.ICECandidateInit
	if e := p.m.early[p.id]; e != nil {
		got = e.cands
		delete(p.m.early, p.id)
	}
	p.m.mu.Unlock()
	p.mu.Lock()
	p.ready = true
	got = append(got, p.queued...)
	p.queued = nil
	p.mu.Unlock()
	for _, c := range got {
		p.add(c)
	}
	return p.pc.LocalDescription().SDP, nil
}

// watch closes the peer connection when its stream ends, or when its channel
// hasn't opened in time.
func (p *peer) watch() {
	timer := time.NewTimer(p.m.connectIn)
	defer timer.Stop()
	select {
	case <-p.stream.Context().Done():
		p.close(protocol.RTCClosed)
	case <-timer.C:
		p.mu.Lock()
		open := p.ch != nil
		p.mu.Unlock()
		if !open {
			p.close(protocol.RTCFailed)
			return
		}
		select {
		case <-p.stream.Context().Done():
			p.close(protocol.RTCClosed)
		case <-p.done:
		}
	case <-p.done:
	}
}

// release sends the candidates gathered while the answer was on its way.
func (p *peer) release() {
	p.mu.Lock()
	held := p.held
	p.held, p.holding = nil, false
	p.mu.Unlock()
	for _, c := range held {
		p.sendCandidate(c)
	}
}

func (p *peer) candidate(c *webrtc.ICECandidate) {
	var out *protocol.ICECandidate
	if c != nil {
		init := c.ToJSON()
		out = &protocol.ICECandidate{Candidate: init.Candidate, SDPMid: init.SDPMid, SDPMLineIndex: init.SDPMLineIndex, UsernameFragment: init.UsernameFragment}
	}
	p.mu.Lock()
	if p.holding {
		p.held = append(p.held, out)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	p.sendCandidate(out)
}

func (p *peer) sendCandidate(c *protocol.ICECandidate) {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.m.emit(protocol.EventRTCCandidate, protocol.RTCCandidate{SessionID: p.id, Candidate: c})
}

// dataChannel takes the browser's channel: one per peer, labelled with the
// stream's id, ordered and reliable.
func (p *peer) dataChannel(dc *webrtc.DataChannel) {
	p.mu.Lock()
	ok := p.dc == nil && dc.Label() == p.id && dc.Ordered() && dc.MaxRetransmits() == nil && dc.MaxPacketLifeTime() == nil
	if ok {
		p.dc = dc
	}
	p.mu.Unlock()
	if !ok {
		logx.Warn("rtc", "a data channel for %s that isn't the session's was refused", short(p.id))
		_ = dc.Close()
		return
	}
	ch := &channel{dc: dc}
	dc.OnOpen(func() {
		p.opened.Do(func() {
			p.mu.Lock()
			p.ch = ch
			p.mu.Unlock()
			p.stream.UseChannel(ch)
			logx.Info("rtc", "session %s went direct", short(p.id))
			p.state(protocol.RTCConnected)
		})
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		p.stream.FromChannel(!msg.IsString, msg.Data)
	})
	dc.OnClose(func() { p.close(protocol.RTCClosed) })
}

// close ends the peer connection once, its stream back on the connection, and
// tells ViaVeritas how it ended (unless state is "").
func (p *peer) close(state protocol.RTCStateName) {
	p.closing.Do(func() {
		close(p.done)
		p.mu.Lock()
		ch := p.ch
		p.mu.Unlock()
		if ch != nil {
			p.stream.LeaveChannel(ch)
		}
		p.m.mu.Lock()
		if p.m.peers[p.id] == p {
			delete(p.m.peers, p.id)
		}
		p.m.mu.Unlock()
		go func() { _ = p.pc.Close() }()
		if state != "" {
			p.state(state)
		}
	})
}

func (p *peer) state(st protocol.RTCStateName) {
	_ = p.m.emit(protocol.EventRTCState, protocol.RTCState{SessionID: p.id, State: st})
}

// add gives the peer connection one of the browser's candidates. pion's
// error quotes the candidate, so only the session is named.
func (p *peer) add(c webrtc.ICECandidateInit) {
	if err := p.pc.AddICECandidate(c); err != nil {
		logx.Debug("rtc", "a candidate for %s was left aside", short(p.id))
	}
}

// Candidate takes rtc_candidate: one of the browser's candidates, kept until
// its offer is answered when it comes first. A null one changes nothing: the
// bridge keeps checking what it has.
func (m *Manager) Candidate(_ context.Context, raw json.RawMessage) any {
	var c protocol.RTCCandidate
	if json.Unmarshal(raw, &c) != nil || c.SessionID == "" || c.Candidate == nil || c.Candidate.Candidate == "" || len(c.Candidate.Candidate) > maxCandidate {
		return nil
	}
	init := webrtc.ICECandidateInit{Candidate: c.Candidate.Candidate, SDPMid: c.Candidate.SDPMid, SDPMLineIndex: c.Candidate.SDPMLineIndex, UsernameFragment: c.Candidate.UsernameFragment}

	m.mu.Lock()
	if p := m.peers[c.SessionID]; p != nil {
		m.mu.Unlock()
		p.mu.Lock()
		if !p.ready {
			p.queued = append(p.queued, init)
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		p.add(init)
		return nil
	}
	defer m.mu.Unlock()
	for id, e := range m.early {
		if time.Since(e.at) > earlyKeptFor || m.reg.Direct(id) == nil {
			delete(m.early, id)
		}
	}
	if m.reg.Direct(c.SessionID) == nil {
		return nil
	}
	e := m.early[c.SessionID]
	if e == nil {
		if len(m.early) >= MaxPeers {
			return nil
		}
		e = &early{at: time.Now()}
		m.early[c.SessionID] = e
	}
	if len(e.cands) < maxEarly {
		e.cands = append(e.cands, init)
	}
	return nil
}

// Tail answers stream_tail: the newest output of a stream that goes direct.
func (m *Manager) Tail(_ context.Context, raw json.RawMessage) any {
	var t protocol.StreamTail
	if json.Unmarshal(raw, &t) != nil || t.ID == "" {
		return protocol.StreamTailAnswer{Code: protocol.CodeRTCInvalid, Message: "the request couldn't be read"}
	}
	next, data, ok := m.reg.Tail(t.ID)
	if !ok {
		return protocol.StreamTailAnswer{Code: protocol.CodeRTCUnavailable, Message: "no session that goes direct is open with that id on this bridge"}
	}
	return protocol.StreamTailAnswer{OK: true, Seq: next, D: base64.StdEncoding.EncodeToString(data)}
}

// Peers is how many peer connections are open.
func (m *Manager) Peers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.peers)
}

// servers are the STUN servers to try now, as pion takes them.
func (m *Manager) servers() []webrtc.ICEServer {
	var urls []string
	if m.iceServers != nil {
		for _, u := range m.iceServers() {
			if strings.HasPrefix(strings.ToLower(u), "stun:") {
				urls = append(urls, u)
			}
		}
	}
	if len(urls) == 0 {
		return nil
	}
	return []webrtc.ICEServer{{URLs: urls}}
}

// channel is a data channel as a stream's direct path.
type channel struct{ dc *webrtc.DataChannel }

func (c *channel) Send(binary bool, b []byte) error {
	if c.dc.ReadyState() != webrtc.DataChannelStateOpen {
		return io.ErrClosedPipe
	}
	if binary {
		return c.dc.Send(b)
	}
	return c.dc.SendText(string(b))
}

// quiet keeps pion's own logging to its warnings and errors, in the bridge's
// log, each said once a minute at most: a peer connection closing repeats them.
// pion fills its messages with candidates and addresses, so a formatted one is
// said as its format alone, and any address left in a plain one is masked.
type quiet struct{}

func (quiet) NewLogger(scope string) logging.LeveledLogger { return quietLogger{scope} }

type quietLogger struct{ scope string }

var (
	saidMu sync.Mutex
	said   = map[string]time.Time{}
)

const sayEvery = time.Minute

func (l quietLogger) say(key, msg string) {
	key = l.scope + ":" + key
	now := time.Now()
	saidMu.Lock()
	if at, ok := said[key]; ok && now.Sub(at) < sayEvery {
		saidMu.Unlock()
		return
	}
	if len(said) >= 256 {
		for k, at := range said {
			if now.Sub(at) >= sayEvery {
				delete(said, k)
			}
		}
	}
	if len(said) < 256 {
		said[key] = now
	}
	saidMu.Unlock()
	logx.Warn("rtc", "%s: %s", l.scope, msg)
}

func (quietLogger) Trace(string)                     {}
func (quietLogger) Tracef(string, ...any)            {}
func (quietLogger) Debug(string)                     {}
func (quietLogger) Debugf(string, ...any)            {}
func (quietLogger) Info(string)                      {}
func (quietLogger) Infof(string, ...any)             {}
func (l quietLogger) Warn(msg string)                { l.say(msg, maskAddresses(msg)) }
func (l quietLogger) Warnf(format string, _ ...any)  { l.say(format, withoutArgs(format)) }
func (l quietLogger) Error(msg string)               { l.say(msg, maskAddresses(msg)) }
func (l quietLogger) Errorf(format string, _ ...any) { l.say(format, withoutArgs(format)) }

var (
	verb    = regexp.MustCompile(`%[-+# 0-9.*]*[a-zA-Z%]`)
	address = regexp.MustCompile(`(?i)` +
		`\b[0-9a-f-]{8,}\.local\b` + // an mDNS name
		`|\[?\b(?:[0-9a-f]{0,4}:){2,7}[0-9a-f]{0,4}\b\]?(?::\d+)?` + // IPv6
		`|\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`) // IPv4
)

func withoutArgs(format string) string { return verb.ReplaceAllString(format, "…") }

func maskAddresses(msg string) string { return address.ReplaceAllString(msg, "[address]") }

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
