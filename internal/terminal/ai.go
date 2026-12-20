package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bridge/internal/config"
	"bridge/internal/protocol"
	"bridge/internal/streams"
	"bridge/internal/utils"
)

const (
	// MaxAIShells and MaxAICommands open at once on this bridge.
	MaxAIShells   = 3
	MaxAICommands = 4
	// aiShellCols and aiShellRows until ViaVeritas resizes it.
	aiShellCols, aiShellRows = 120, 40
	// aiSessionKept is how long past its window a session is remembered: a
	// shell opened again for it late, its clock a little off, still finds it.
	aiSessionKept = 10 * time.Minute
)

// aiSecond is what one of the params' seconds lasts; tests shorten it.
var aiSecond = time.Second

// AISession is an AI session's shell as the dashboard and the CLI list it.
// OpenedAt is when its first shell opened on this computer: one opened again
// for the same session keeps it.
type AISession struct {
	SessionID string    `json:"session_id"`
	ArmedBy   string    `json:"armed_by"`
	Reason    string    `json:"reason"`
	OpenedAt  time.Time `json:"opened_at"`
	EndsAt    time.Time `json:"ends_at"`
}

// aiSession is a session this bridge has opened a shell for.
type aiSession struct {
	openedAt  time.Time
	keepUntil time.Time
	// until is when its window ends, by this computer's clock.
	until time.Time
	// ended: ended on this computer (End, pausing, the account changing), so
	// no shell opens for it again. over: its shell closed for good (its
	// window, budget or idle time, or the shell exited).
	ended, over bool
}

var ai = struct {
	mu       sync.Mutex
	sessions map[string]*aiSession
	// shells is each open ai_shell, by stream id, for ai_touch and ai_extend.
	shells map[string]*aiShell
	// execs is each running ai_exec and its session's id.
	execs map[*streams.Stream]string
	// onEnded is told the id of each session ended on this computer.
	onEnded []func(id string)
}{sessions: map[string]*aiSession{}, shells: map[string]*aiShell{}, execs: map[*streams.Stream]string{}}

// aiShell is an open ai_shell: its activity clock, where an extension goes,
// and what the dashboard shows of it.
type aiShell struct {
	last    *atomic.Int64
	extend  chan time.Duration
	stream  *streams.Stream
	details AISession
}

// seenAISession records that a shell opened for session id, kept for window
// at least; first is true for its first shell on this bridge.
func seenAISession(id string, window time.Duration) (openedAt time.Time, first bool) {
	now := time.Now()
	ai.mu.Lock()
	defer ai.mu.Unlock()
	for k, s := range ai.sessions {
		if now.After(s.keepUntil) {
			delete(ai.sessions, k)
		}
	}
	s := ai.sessions[id]
	if s == nil {
		s = &aiSession{openedAt: now}
		ai.sessions[id] = s
		first = true
	}
	s.keepUntil = later(s.keepUntil, now.Add(window+aiSessionKept))
	s.until = later(s.until, now.Add(window))
	return s.openedAt, first
}

func endedAISession(id string) bool {
	ai.mu.Lock()
	defer ai.mu.Unlock()
	s := ai.sessions[id]
	return s != nil && s.ended && time.Now().Before(s.keepUntil)
}

// endAISession: session id was ended on this computer, and what runs for it
// stops.
func endAISession(id string, window time.Duration) {
	now := time.Now()
	ai.mu.Lock()
	s := ai.sessions[id]
	if s == nil {
		s = &aiSession{openedAt: now}
		ai.sessions[id] = s
	}
	s.ended = true
	s.keepUntil = later(s.keepUntil, now.Add(window+aiSessionKept))
	var execs []*streams.Stream
	for st, sid := range ai.execs {
		if sid == id {
			execs = append(execs, st)
		}
	}
	hooks := append([]func(string){}, ai.onEnded...)
	ai.mu.Unlock()
	for _, st := range execs {
		st.Close(streams.CodeEnded, "this session was ended on this computer")
	}
	for _, f := range hooks {
		f(id)
	}
}

// closedAISession: session id's shell closed for good.
func closedAISession(id string) {
	ai.mu.Lock()
	defer ai.mu.Unlock()
	if s := ai.sessions[id]; s != nil {
		s.over = true
	}
}

// OnAISessionEnded has f told the id of each AI session ended on this
// computer (End on its dashboard, pausing, the account changing).
func OnAISessionEnded(f func(id string)) {
	ai.mu.Lock()
	defer ai.mu.Unlock()
	ai.onEnded = append(ai.onEnded, f)
}

// AIWork says whether a command or a file operation of AI session id may run
// now: "" when it may; streams.CodeEnded when the session was ended on this
// computer; streams.CodeUnavailable when this bridge knows no open shell of
// it (none opened since the bridge started, its window over, or its shell
// closed for good).
func AIWork(id string) (code, message string) {
	ai.mu.Lock()
	defer ai.mu.Unlock()
	s := ai.sessions[id]
	switch {
	case s != nil && s.ended && time.Now().Before(s.keepUntil):
		return streams.CodeEnded, "this AI session was ended on this computer"
	case s == nil || s.ended || s.over || !time.Now().Before(s.until):
		return streams.CodeUnavailable, "this bridge has no open shell of that AI session"
	}
	return "", ""
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// HandleTouch takes an ai_touch: a tool call reached that AI session, so its
// shell's idle clock starts again. An id that isn't an open ai_shell is let be.
// It has gateway.Handler's shape and answers nothing: ai_touch is a send.
func HandleTouch(_ context.Context, raw json.RawMessage) any {
	var m protocol.AITouch
	if json.Unmarshal(raw, &m) == nil {
		Touch(m.ID)
	}
	return nil
}

// Touch restarts the idle clock of the ai_shell stream id.
func Touch(id string) {
	ai.mu.Lock()
	sh := ai.shells[id]
	ai.mu.Unlock()
	if sh != nil {
		sh.last.Store(time.Now().UnixNano())
	}
}

// HandleExtend takes an ai_extend: that AI session's window now ends later.
// An id that isn't an open ai_shell, or a window out of range, is let be.
func HandleExtend(_ context.Context, raw json.RawMessage) any {
	var m protocol.AIExtend
	if json.Unmarshal(raw, &m) != nil || m.WindowSeconds < 1 || m.WindowSeconds > protocol.AIWindowMaxSeconds {
		return nil
	}
	Extend(m.ID, time.Duration(m.WindowSeconds)*aiSecond, m.EndsAt)
	return nil
}

// Extend makes the ai_shell stream id's window end window from now.
func Extend(id string, window time.Duration, endsAt time.Time) {
	ai.mu.Lock()
	sh := ai.shells[id]
	if sh == nil {
		ai.mu.Unlock()
		return
	}
	if !endsAt.IsZero() {
		sh.details.EndsAt = endsAt
	}
	details := sh.details
	if s := ai.sessions[details.SessionID]; s != nil {
		s.keepUntil = later(s.keepUntil, time.Now().Add(window+aiSessionKept))
		s.until = time.Now().Add(window)
	}
	// One waiting is enough: a newer extension replaces an older one not yet
	// taken. Under ai.mu no other Extend sends, so the send never blocks.
	select {
	case <-sh.extend:
	default:
	}
	sh.extend <- window
	ai.mu.Unlock()
	sh.stream.Describe(details)
}

func aiShellParams(o json.RawMessage) (protocol.AIShellParams, error) {
	var p protocol.AIShellParams
	if err := json.Unmarshal(o, &p); err != nil {
		return p, &streams.Refusal{Code: streams.CodeInvalid, Message: "the session's params couldn't be read"}
	}
	if err := p.Check(); err != nil {
		return p, &streams.Refusal{Code: streams.CodeInvalid, Message: err.Error()}
	}
	return p, nil
}

func checkAIShell(o streams.Open) error {
	p, err := aiShellParams(o.Params)
	if err != nil {
		return err
	}
	if endedAISession(p.SessionID) {
		return &streams.Refusal{Code: streams.CodeEnded, Message: "this session was ended on this computer"}
	}
	if err := ptyAvailable(); err != nil {
		return err
	}
	return checkAccount(o)
}

func checkAICommand(o streams.Open) error {
	var p protocol.AIExecParams
	if err := json.Unmarshal(o.Params, &p); err != nil {
		return &streams.Refusal{Code: streams.CodeInvalid, Message: "the command's params couldn't be read"}
	}
	if err := p.Check(); err != nil {
		return &streams.Refusal{Code: streams.CodeInvalid, Message: err.Error()}
	}
	if code, msg := AIWork(p.SessionID); code != "" {
		return &streams.Refusal{Code: code, Message: msg}
	}
	return checkAccount(o)
}

// AIShell is an AI session's shell: a terminal as a member's, 120 by 40 until
// resized, that ends when the session's window does (CodeWindow), once it has
// sent its output budget (CodeBudget), after its idle time with neither input
// nor an ai_touch (CodeIdle), or when the shell exits. The person at the
// computer is told once per session, not again when ViaVeritas opens the
// session's shell anew.
func AIShell(s *streams.Stream) error {
	p, err := aiShellParams(s.Params)
	if err != nil {
		return err
	}
	if endedAISession(p.SessionID) {
		s.Close(streams.CodeEnded, "this session was ended on this computer")
		return nil
	}
	window := time.Duration(p.WindowSeconds) * aiSecond
	armedBy := utils.Printable(p.ArmedBy, false)
	if armedBy == "" {
		armedBy = who(s.User)
	}

	last := new(atomic.Int64)
	last.Store(time.Now().UnixNano())
	sh := &aiShell{last: last, extend: make(chan time.Duration, 1), stream: s,
		details: AISession{SessionID: p.SessionID, ArmedBy: p.ArmedBy, Reason: p.Reason, EndsAt: p.EndsAt}}
	ai.mu.Lock()
	ai.shells[s.ID] = sh
	ai.mu.Unlock()
	defer func() {
		ai.mu.Lock()
		delete(ai.shells, s.ID)
		ai.mu.Unlock()
		// What this computer decided holds even when the close didn't reach
		// ViaVeritas (the connection dropped with it) and it opens the shell again.
		switch s.EndedWith() {
		case streams.CodeEnded, streams.CodePaused:
			endAISession(p.SessionID, window)
		case streams.CodeWindow, streams.CodeBudget, streams.CodeIdle, streams.CodeDone, streams.CodeFeatureOff:
			closedAISession(p.SessionID)
		}
	}()

	return runShell(s, shell{
		cols: aiShellCols, rows: aiShellRows,
		idle: time.Duration(p.IdleSeconds) * aiSecond, idleMessage: fmt.Sprintf("no tool call reached it for %s", span(p.IdleSeconds)),
		last:    last,
		longest: window, longestCode: streams.CodeWindow, longestMessage: "the window it was armed for ended",
		extend: sh.extend,
		budget: p.MaxOutputBytes, budgetMessage: "it wrote all the output its session may",
		opened: func(cfg config.Config, acct *Account) {
			openedAt, first := seenAISession(p.SessionID, window)
			ai.mu.Lock()
			sh.details.OpenedAt = openedAt
			details := sh.details
			ai.mu.Unlock()
			s.Describe(details)
			// The log never holds the reason: every account on the computer reads it.
			logInfo(fmt.Sprintf("An AI assistant has a shell on this computer, as %s, armed by %s (session %s, stream %s).",
				acct.Label(), armedBy, utils.Printable(p.SessionID, false), s.ID))
			if first && cfg.SessionNotices() {
				announce(aiNotice(acct.Label(), armedBy, p.Reason, p.EndsAt, time.Now()))
			}
		},
	})
}

// aiNotice is what the screen says when an AI session's first shell opens.
func aiNotice(account, armedBy, reason string, endsAt, now time.Time) string {
	text := fmt.Sprintf("An AI assistant has a shell on this computer, as %s, armed by %s", account, armedBy)
	if reason = strings.TrimRight(utils.Printable(reason, false), ". "); reason != "" {
		text += ": " + reason
	}
	until := endsAt.Local()
	when := until.Format("15:04")
	if y, m, d := now.Local().Date(); until.Year() != y || until.Month() != m || until.Day() != d {
		when = until.Format("Mon 2 Jan 15:04")
	}
	return text + ". Until " + when + "."
}

// AIExec runs one command line for an AI session as Exec does, within its
// timeout (30 seconds at most). The screen says nothing of it: the session's
// shell said the session opened.
func AIExec(s *streams.Stream) error {
	var p protocol.AIExecParams
	_ = json.Unmarshal(s.Params, &p)
	ai.mu.Lock()
	ai.execs[s] = p.SessionID
	ai.mu.Unlock()
	defer func() {
		ai.mu.Lock()
		delete(ai.execs, s)
		ai.mu.Unlock()
	}()
	// Ended between the check at open and now: endAISession found nothing to stop.
	if code, msg := AIWork(p.SessionID); code != "" {
		s.Close(code, msg)
		return nil
	}
	return runCommand(s, p.Command, time.Duration(p.TimeoutSeconds)*time.Second, func(_ config.Config, acct *Account) {
		logInfo(fmt.Sprintf("An AI assistant armed by %s ran %q on this computer, as %s (stream %s).",
			who(s.User), program(p.Command), acct.Label(), s.ID))
	})
}

// span says a number of seconds in plain words.
func span(seconds int) string {
	switch {
	case seconds == 60:
		return "a minute"
	case seconds%60 == 0:
		return fmt.Sprintf("%d minutes", seconds/60)
	}
	return fmt.Sprintf("%d seconds", seconds)
}
