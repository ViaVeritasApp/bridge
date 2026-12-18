package fileops

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/streams"
	"bridge/internal/terminal"
	"bridge/internal/utils"
)

const (
	// SessionIdle: a file browser no operation or transfer touched for this long ends.
	SessionIdle = 15 * time.Minute
	// SessionMaxTime is the longest a file browser stays open.
	SessionMaxTime = 4 * time.Hour
	// MaxSessions file browsers are open at once on this bridge, and
	// MaxSessionTransfers files are read or written over each one's channel.
	MaxSessions         = 3
	MaxSessionTransfers = 2
	// ChannelWait is how long a file read or written waits for its channel.
	ChannelWait = 15 * time.Second
)

// Tests shorten these.
var (
	sessionIdle    = SessionIdle
	sessionLongest = SessionMaxTime
	checkEvery     = 30 * time.Second
	channelWait    = ChannelWait
	// drainWait is how long a file read waits for the browser to ack its last
	// bytes before it says it is done, so the close doesn't overtake them.
	drainWait = 10 * time.Second
)

// session is a member's file browser: a files stream that carries no data.
// Its operations run as the account it opened as, and keep it from idling.
type session struct {
	stream  *streams.Stream
	user    string
	account string
	last    atomic.Int64
	// busy counts the transfers through storage running for it.
	busy atomic.Int32

	mu       sync.Mutex
	children map[string]bool
}

func (x *session) touch() { x.last.Store(time.Now().UnixNano()) }

// RegisterStreams offers the file browser's session (streams.KindFiles) and
// the files read or written over its channel (KindFileGet, KindFilePut) on reg.
func (s *Service) RegisterStreams(reg *streams.Registry) {
	reg.HandleChecked(streams.KindFiles, config.FeatureFilesRemote, MaxSessions, s.checkSession, s.serveSession)
	reg.HandleChecked(streams.KindFileGet, config.FeatureFilesRemote, 0, s.checkTransfer, s.serveGet)
	reg.HandleChecked(streams.KindFilePut, config.FeatureFilesRemote, 0, s.checkTransfer, s.servePut)
}

func (s *Service) session(id string) *session {
	if id == "" {
		return nil
	}
	s.smu.Lock()
	defer s.smu.Unlock()
	x := s.sessions[id]
	if x == nil || x.stream.Context().Err() != nil {
		return nil
	}
	return x
}

// checkSession refuses a file browser before it opens when there is nobody to run it as.
func (s *Service) checkSession(streams.Open) error {
	acct, err := s.resolve(s.config().SessionsRunAs())
	if err != nil {
		return err
	}
	acct.Release()
	return nil
}

// serveSession holds a member's file browser open: it says who it runs as,
// tells the person at the computer, and ends after SessionIdle without an
// operation or a transfer moving bytes (CodeIdle), or after SessionMaxTime
// (CodeTooLong).
func (s *Service) serveSession(st *streams.Stream) error {
	cfg := s.config()
	acct, err := s.resolve(cfg.SessionsRunAs())
	if err != nil {
		return err
	}
	label, system := acct.Label(), acct.System
	acct.Release()
	st.Info(map[string]any{"run_as": label, "system": system})

	x := &session{stream: st, user: st.User.ID, account: label, children: map[string]bool{}}
	x.touch()
	s.smu.Lock()
	s.sessions[st.ID] = x
	s.smu.Unlock()
	defer func() {
		s.smu.Lock()
		if s.sessions[st.ID] == x {
			delete(s.sessions, st.ID)
		}
		s.smu.Unlock()
	}()
	who := terminal.Who(st.User)
	terminal.Tell(cfg, fmt.Sprintf("%s is browsing the files on this computer, as %s.", who, label),
		fmt.Sprintf("%s opened a file browser on this computer, as %s (stream %s).", who, label, st.ID))

	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	longest := time.NewTimer(sessionLongest)
	defer longest.Stop()
	for {
		select {
		case <-st.Context().Done():
			return nil
		case <-longest.C:
			st.Close(streams.CodeTooLong, "it was open four hours, the longest a file browser stays")
			return nil
		case <-tick.C:
			if x.busy.Load() == 0 && time.Since(time.Unix(0, x.last.Load())) >= sessionIdle {
				st.Close(streams.CodeIdle, "nothing was done in it for fifteen minutes")
				return nil
			}
		}
	}
}

// transferParams are what file_get and file_put share.
type transferParams struct {
	Path   string `json:"path"`
	Parent string `json:"parent"`
}

// checkTransfer refuses a file read or written over the channel unless its
// parent is a file browser open on this bridge by the same member, with room
// for one more.
func (s *Service) checkTransfer(o streams.Open) error {
	var p transferParams
	if err := json.Unmarshal(o.Params, &p); err != nil || p.Path == "" || p.Parent == "" {
		return &streams.Refusal{Code: streams.CodeInvalid, Message: "the file's params couldn't be read"}
	}
	if o.Kind == streams.KindFilePut {
		var put protocol.FilePutParams
		_ = json.Unmarshal(o.Params, &put)
		if err := checkPut(put); err != nil {
			return &streams.Refusal{Code: streams.CodeInvalid, Message: err.Error()}
		}
	}
	x := s.session(p.Parent)
	if x == nil || x.user == "" || x.user != o.User.ID {
		return &streams.Refusal{Code: codeUnavailable, Message: "no file browser of yours is open with that id on this bridge"}
	}
	x.mu.Lock()
	n := len(x.children)
	x.mu.Unlock()
	if n >= MaxSessionTransfers {
		return &streams.Refusal{Code: codeLimit, Message: fmt.Sprintf("%d files are moving in this file browser already", MaxSessionTransfers)}
	}
	return nil
}

func checkPut(p protocol.FilePutParams) error {
	switch {
	case p.Size < 0 || p.Size > protocol.PutMaxBytes:
		return fmt.Errorf("a file sent is %d MiB at most", protocol.PutMaxBytes>>20)
	case !isSHA256(p.SHA256):
		return errors.New("the file's SHA-256 isn't 64 hexadecimal digits")
	case p.ExpectSHA256 != "" && !isSHA256(p.ExpectSHA256):
		return errors.New("the replaced file's SHA-256 isn't 64 hexadecimal digits")
	}
	return nil
}

func isSHA256(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

// child ties a file read or written to its file browser: it ends with it, and
// done lets it go. False when the stream was closed instead.
func (s *Service) child(st *streams.Stream, parent string) (*session, func(), bool) {
	x := s.session(parent)
	if x == nil || x.user != st.User.ID {
		st.Close(codeUnavailable, "no file browser of yours is open with that id on this bridge")
		return nil, nil, false
	}
	x.mu.Lock()
	x.children[st.ID] = true
	over := len(x.children) > MaxSessionTransfers
	x.mu.Unlock()
	stop := context.AfterFunc(x.stream.Context(), func() {
		code := x.stream.EndedWith()
		if code == "" || code == streams.CodeDone || code == streams.CodeError {
			code = codeEnded
		}
		st.Close(code, "its file browser session ended")
	})
	done := func() {
		stop()
		x.mu.Lock()
		delete(x.children, st.ID)
		x.mu.Unlock()
		x.touch()
	}
	if over {
		done()
		st.Close(codeLimit, fmt.Sprintf("%d files are moving in this file browser already", MaxSessionTransfers))
		return nil, nil, false
	}
	x.touch()
	return x, done, true
}

// waitChannel closes the stream when its channel doesn't open in time.
func waitChannel(st *streams.Stream) bool {
	if st.WaitChannel(channelWait) {
		return true
	}
	if st.Context().Err() == nil {
		st.Close(streams.CodeNoChannel, "its direct connection didn't open in time")
	}
	return false
}

// serveGet sends a file's bytes over the stream's channel, read by the helper
// as the file browser's account, then closes CodeDone; CodeFileChanged when
// its size moved while it was read, another file-* code when it can't be read.
func (s *Service) serveGet(st *streams.Stream) error {
	var p protocol.FileGetParams
	_ = json.Unmarshal(st.Params, &p)
	x, done, ok := s.child(st, p.Parent)
	if !ok {
		return nil
	}
	defer done()
	if !waitChannel(st) {
		return nil
	}
	logx.Info("files", "file_get %s (stream %s)", utils.Printable(p.Path, false), st.ID)

	ctx := st.Context()
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(s.pipe(ctx, helperRequest{Get: &protocol.FileGetParams{Path: p.Path}, session: x}, nil, pw))
	}()
	answer, err := readFrames(bufio.NewReader(pr), func(b []byte) error {
		if _, err := st.Write(b); err != nil {
			return err
		}
		x.touch()
		return nil
	})
	pr.CloseWithError(io.ErrClosedPipe)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return helperFailed(st, err)
	}
	var a protocol.FilesAnswer
	if json.Unmarshal(answer, &a) != nil {
		return errors.New("the bridge couldn't read the file")
	}
	if !a.OK {
		st.Close(a.Code, a.Message)
		return nil
	}
	st.Drained(drainWait)
	return nil
}

// servePut takes exactly the file's size from the stream's channel into a
// temporary file beside it, written by the helper as the file browser's
// account, and renames it into place once its SHA-256 matches, then closes
// CodeDone; else a file-* code or CodeTransferChecksum.
func (s *Service) servePut(st *streams.Stream) error {
	var p protocol.FilePutParams
	_ = json.Unmarshal(st.Params, &p)
	x, done, ok := s.child(st, p.Parent)
	if !ok {
		return nil
	}
	defer done()
	if !waitChannel(st) {
		return nil
	}
	logx.Info("files", "file_put %s %d (stream %s)", utils.Printable(p.Path, false), p.Size, st.ID)

	// The helper isn't killed the moment the stream ends: it sees its input
	// end first, and takes its temporary file away.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := context.AfterFunc(st.Context(), func() { time.AfterFunc(5*time.Second, cancel) })
	defer stop()

	put := protocol.FilePutParams{Path: p.Path, Size: p.Size, SHA256: p.SHA256, ExpectSHA256: p.ExpectSHA256}
	out := &capped{max: 64 << 10}
	err := s.pipe(ctx, helperRequest{Put: &put, session: x}, io.LimitReader(touching{st, x}, p.Size), out)
	if st.Context().Err() != nil {
		return nil
	}
	if err != nil {
		return helperFailed(st, err)
	}
	var a protocol.FilesAnswer
	if json.Unmarshal(lastLine(out.buf.Bytes()), &a) != nil {
		return errors.New("the bridge couldn't write the file")
	}
	if !a.OK {
		st.Close(a.Code, a.Message)
	}
	return nil
}

// touching reads the stream, each read keeping its file browser from idling.
type touching struct {
	st *streams.Stream
	x  *session
}

func (t touching) Read(p []byte) (int, error) {
	n, err := t.st.Read(p)
	if n > 0 {
		t.x.touch()
	}
	return n, err
}

// helperFailed closes the stream with the helper's refusal, or as an error.
func helperFailed(st *streams.Stream, err error) error {
	var why *refusal
	if errors.As(err, &why) {
		st.Close(why.Code, why.Message)
		return nil
	}
	logx.Warn("files", "a file moving over stream %s failed: %v", st.ID, err)
	return errors.New("the bridge couldn't carry it out")
}
