// Package fileops answers the file operations and transfers ViaVeritas asks
// for on the bridge's socket (protocol.EventFiles, protocol.EventTransfer),
// behind the remote feature files_remote, and runs a member's file browser:
// its session (a files stream) and the files read or written over its direct
// channel (file_get, file_put streams). Each runs in a helper process of the
// bridge's own program (HelperCommand) started as the account the computer
// chose for its sessions, as a terminal is, so it reaches no more than that
// account may; the helper carries it out with internal/remotefiles and does a
// transfer's HTTP itself.
package fileops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"bridge/internal/apisocket"
	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/streams"
	"bridge/internal/terminal"
	"bridge/internal/utils"
)

// Codes the answers share with streams, which ViaVeritas already maps.
const (
	codeFeatureOff  = streams.CodeFeatureOff
	codePaused      = streams.CodePaused
	codeLimit       = streams.CodeLimit
	codeInvalid     = streams.CodeInvalid
	codeError       = streams.CodeError
	codeTimeout     = streams.CodeTimeout
	codeEnded       = streams.CodeEnded
	codeUnavailable = streams.CodeUnavailable
)

const (
	// MaxOps and MaxTransfers run at once on this bridge.
	MaxOps       = 4
	MaxTransfers = 2
	// MaxArgs is the most an operation's arguments weigh as JSON: an edit's two
	// texts of up to protocol.WriteMaxInlineBytes each, escaped.
	MaxArgs = 256 << 10

	opTimeout     = 30 * time.Second
	searchTimeout = 20 * time.Second
	// A transfer has a minute, and a second more for every transferRate bytes,
	// up to maxTransferTime; one whose size isn't known has the most.
	transferRate    = 512 << 10
	maxTransferTime = 30 * time.Minute
)

// Service answers the files and transfer events.
type Service struct {
	config func() config.Config
	// run carries out one request in the helper, answering its JSON.
	run func(ctx context.Context, req helperRequest, timeout time.Duration) json.RawMessage

	resolve func(config.RunAs) (*terminal.Account, error)
	program func() (string, []string, error)

	// aiWork says whether work of an AI session may run now (terminal.AIWork).
	aiWork func(id string) (code, message string)

	ops, transfers chan struct{}

	mu      sync.Mutex
	running map[*struct{}]runningWork

	// pipe carries out a file_get or a file_put in the helper: in follows the
	// request on its standard input, out takes its standard output.
	pipe func(ctx context.Context, req helperRequest, in io.Reader, out io.Writer) error

	smu      sync.Mutex
	sessions map[string]*session
}

// New is a Service reading this computer's switches and run_as from cfg.
func New(cfg func() config.Config) *Service {
	s := &Service{
		config: cfg, resolve: terminal.Resolve, program: helperProgram, aiWork: terminal.AIWork,
		ops: make(chan struct{}, MaxOps), transfers: make(chan struct{}, MaxTransfers),
		running: map[*struct{}]runningWork{}, sessions: map[string]*session{},
	}
	s.run, s.pipe = s.spawn, s.spawnPipe
	return s
}

// Register answers files and transfer on the socket, offers the file
// browser's streams on reg, and stops what runs once files_remote stops or
// the account sessions run as changes.
func Register(live *config.Live, reg *streams.Registry) *Service {
	s := New(live.Get)
	live.OnChange(s.Enforce)
	terminal.OnAISessionEnded(s.EndAISession)
	apisocket.Handle(protocol.EventFiles, s.Files)
	apisocket.Handle(protocol.EventTransfer, s.Transfer)
	s.RegisterStreams(reg)
	return s
}

// refusal is an answer refusing a request: FilesAnswer and TransferAnswer
// carry it the same.
type refusal struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *refusal) Error() string { return r.Message }

func refuse(code, message string) json.RawMessage {
	b, _ := json.Marshal(refusal{Code: code, Message: message})
	return b
}

// Files answers a protocol.FilesRequest.
func (s *Service) Files(ctx context.Context, data json.RawMessage) any {
	var req protocol.FilesRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return refuse(codeInvalid, "the file operation couldn't be read")
	}
	if code, msg := streams.Refuses(s.config(), config.FeatureFilesRemote); code != "" {
		return refuse(code, msg)
	}
	if !opAllowed(req.Op) {
		return refuse(codeInvalid, fmt.Sprintf("there is no file operation %q", req.Op))
	}
	// Listing a folder is the members' file browser's; an AI finds what it looks for.
	if req.AsAI && req.Op == protocol.FileList {
		return refuse(codeInvalid, "an AI session can't list a folder: use find")
	}
	switch {
	case req.AsAI && memberOnly(req.Op):
		return refuse(protocol.CodeFileDenied, fmt.Sprintf("an AI session can't %s", req.Op))
	case !req.AsAI && !memberOp(req.Op):
		return refuse(protocol.CodeFileDenied, fmt.Sprintf("the file browser doesn't %s", req.Op))
	}
	if len(req.Args) > MaxArgs {
		return refuse(codeInvalid, fmt.Sprintf("its arguments are over %d KiB", MaxArgs>>10))
	}
	var sess *session
	switch {
	case req.AsAI && req.SessionID == "":
		return refuse(codeInvalid, "an AI session's file operation names no session")
	case req.AsAI:
		if code, msg := s.aiWork(req.SessionID); code != "" {
			return refuse(codeUnavailable, msg)
		}
	default:
		if sess = s.session(req.SessionID); sess == nil {
			return refuse(codeUnavailable, "no file browser session is open with that id on this bridge")
		}
		sess.touch()
		defer sess.touch()
	}
	if !take(s.ops) {
		return refuse(codeLimit, fmt.Sprintf("%d file operations are running on this bridge already", MaxOps))
	}
	defer func() { <-s.ops }()

	logx.Info("files", "files %s %s", req.Op, utils.Printable(argPaths(req.Args), false))
	timeout := opTimeout
	if req.Op == protocol.FileFind || req.Op == protocol.FileGrep {
		timeout = searchTimeout
	}
	return s.track(ctx, sess, aiOf(req.AsAI, req.SessionID), func(ctx context.Context) json.RawMessage {
		return s.run(ctx, helperRequest{Op: req.Op, Args: req.Args, session: sess}, timeout)
	})
}

// Transfer answers a protocol.Transfer.
func (s *Service) Transfer(ctx context.Context, data json.RawMessage) any {
	var t protocol.Transfer
	if err := json.Unmarshal(data, &t); err != nil {
		return refuse(codeInvalid, "the transfer couldn't be read")
	}
	if code, msg := streams.Refuses(s.config(), config.FeatureFilesRemote); code != "" {
		return refuse(code, msg)
	}
	if t.Direction != protocol.TransferFromBridge && t.Direction != protocol.TransferToBridge {
		return refuse(codeInvalid, fmt.Sprintf("there is no transfer direction %q", t.Direction))
	}
	if t.SessionID == "" {
		return refuse(codeInvalid, "the transfer names no session")
	}
	// A member's file browser, else an AI session: their ids never meet.
	sess := s.session(t.SessionID)
	if sess != nil {
		// A transfer may outlast the idle time: its session doesn't idle while it runs.
		sess.busy.Add(1)
		defer func() {
			sess.touch()
			sess.busy.Add(-1)
		}()
	} else if code, msg := s.aiWork(t.SessionID); code != "" {
		if code != codeEnded {
			msg = "no file browser or AI session is open with that id on this bridge"
		}
		return refuse(codeUnavailable, msg)
	}
	if !take(s.transfers) {
		return refuse(codeLimit, fmt.Sprintf("%d transfers are running on this bridge already", MaxTransfers))
	}
	defer func() { <-s.transfers }()

	logx.Info("files", "transfer %s %s %s %d", utils.Printable(t.ID, false), t.Direction, utils.Printable(t.Path, false), t.Size)
	return s.track(ctx, sess, aiOf(sess == nil, t.SessionID), func(ctx context.Context) json.RawMessage {
		return s.run(ctx, helperRequest{Transfer: &t, session: sess}, transferTimeout(t))
	})
}

// Enforce stops what runs once files_remote may no longer, or once the
// account sessions run as changes.
func (s *Service) Enforce(old, next config.Config) {
	var why *refusal
	if code, msg := streams.Refuses(next, config.FeatureFilesRemote); code != "" {
		why = &refusal{Code: code, Message: msg}
	} else if old.SessionsRunAs() != next.SessionsRunAs() {
		why = &refusal{Code: codeEnded, Message: "this computer changed the account sessions run as"}
	}
	if why == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.running {
		w.cancel(why)
	}
}

// EndAISession stops what runs for AI session id: it was ended on this computer.
func (s *Service) EndAISession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.running {
		if w.ai == id {
			w.cancel(&refusal{Code: codeUnavailable, Message: "its AI session was ended on this computer"})
		}
	}
}

// runningWork is an operation or a transfer running: how to stop it, and the
// AI session it runs for ("" for a member's).
type runningWork struct {
	cancel context.CancelCauseFunc
	ai     string
}

func aiOf(asAI bool, id string) string {
	if asAI {
		return id
	}
	return ""
}

// track runs fn with a context Enforce can end, the end of sess when it
// belongs to a file browser, and the end of AI session ai when it is one's,
// answering why it was ended.
func (s *Service) track(ctx context.Context, sess *session, ai string, fn func(context.Context) json.RawMessage) json.RawMessage {
	ctx, cancel := context.WithCancelCause(ctx)
	if sess != nil {
		stop := context.AfterFunc(sess.stream.Context(), func() {
			cancel(&refusal{Code: codeUnavailable, Message: "its file browser session ended"})
		})
		defer stop()
	}
	key := &struct{}{}
	s.mu.Lock()
	s.running[key] = runningWork{cancel: cancel, ai: ai}
	s.mu.Unlock()
	// Ended before it was listed, EndAISession didn't see it.
	if ai != "" {
		if code, msg := s.aiWork(ai); code != "" {
			cancel(&refusal{Code: codeUnavailable, Message: msg})
		}
	}
	defer func() {
		s.mu.Lock()
		delete(s.running, key)
		s.mu.Unlock()
		cancel(nil)
	}()
	answer := fn(ctx)
	var why *refusal
	if errors.As(context.Cause(ctx), &why) {
		return refuse(why.Code, why.Message)
	}
	if len(answer) > apisocket.MaxMessage-4<<10 {
		return refuse(protocol.CodeFileTooLarge, "the answer is too large to send")
	}
	return answer
}

func take(sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// opAllowed: put and fetch reach the bridge as a write or a transfer.
func opAllowed(op protocol.FileOp) bool {
	switch op {
	case protocol.FileStat, protocol.FileList, protocol.FileRead, protocol.FileFind, protocol.FileGrep,
		protocol.FileAnalyse, protocol.FileEdit, protocol.FileWrite,
		protocol.FileRoots, protocol.FileMkdir, protocol.FileMove, protocol.FileDelete:
		return true
	}
	return false
}

// memberOp: what a member's file browser does. It changes no file's content:
// it uploads one whole, over its channel or through storage.
func memberOp(op protocol.FileOp) bool {
	switch op {
	case protocol.FileStat, protocol.FileList, protocol.FileRead, protocol.FileFind,
		protocol.FileRoots, protocol.FileMkdir, protocol.FileMove, protocol.FileDelete:
		return true
	}
	return false
}

func memberOnly(op protocol.FileOp) bool {
	switch op {
	case protocol.FileRoots, protocol.FileMkdir, protocol.FileMove, protocol.FileDelete:
		return true
	}
	return false
}

// argPaths are the paths an operation names, for the log.
func argPaths(args json.RawMessage) string {
	var a struct {
		Path string `json:"path"`
		Root string `json:"root"`
		From string `json:"from"`
		To   string `json:"to"`
	}
	_ = json.Unmarshal(args, &a)
	switch {
	case a.Path != "":
		return a.Path
	case a.From != "":
		return a.From + " -> " + a.To
	}
	return a.Root
}

func transferTimeout(t protocol.Transfer) time.Duration {
	if t.Direction == protocol.TransferFromBridge || t.SHA256 == "" {
		return maxTransferTime
	}
	return min(time.Minute+time.Duration(t.Size/transferRate)*time.Second, maxTransferTime)
}
