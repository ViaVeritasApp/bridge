package protocol

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"bridge/internal/utils"
)

// Limits of an AI session's shell and commands, checked on the bridge whatever
// the API sent.
const (
	AIWindowMaxSeconds = 4 * 60 * 60
	AIIdleMinSeconds   = 60
	AIIdleMaxSeconds   = AIWindowMaxSeconds
	AIOutputMaxBytes   = 32 << 20
	AISessionIDMax     = 128
	AIArmedByMax       = 255
	AIReasonMax        = 500
	AIExecTimeoutMax   = 30
	// AICommandMax is the longest command line ai_exec takes, as exec's.
	AICommandMax = 4096
)

// AIShellParams are an ai_shell stream's params. WindowSeconds and
// MaxOutputBytes are what remains of the session's: a shell opened again (the
// API re-hosting it) carries less. EndsAt is the API's clock, shown to the
// person at the computer; the bridge times the window by WindowSeconds, which
// no clock skew moves.
type AIShellParams struct {
	SessionID      string    `json:"session_id"`
	ArmedBy        string    `json:"armed_by"`
	Reason         string    `json:"reason"`
	EndsAt         time.Time `json:"ends_at"`
	WindowSeconds  int       `json:"window_seconds"`
	IdleSeconds    int       `json:"idle_seconds"`
	MaxOutputBytes int64     `json:"max_output_bytes"`
}

// Check trims ArmedBy and Reason and refuses what the bridge won't run. Both
// may be empty; neither may hold a control character, since they reach the
// computer's screen and its dashboard.
func (p *AIShellParams) Check() error {
	p.SessionID = strings.TrimSpace(p.SessionID)
	p.ArmedBy = strings.TrimSpace(p.ArmedBy)
	p.Reason = strings.TrimSpace(p.Reason)
	switch {
	case p.SessionID == "":
		return errors.New("the session has no id")
	case !plainText(p.SessionID, AISessionIDMax):
		return fmt.Errorf("a session id is %d characters at most, with no control characters", AISessionIDMax)
	case !plainText(p.ArmedBy, AIArmedByMax):
		return fmt.Errorf("who armed it is %d characters at most, with no control characters", AIArmedByMax)
	case !plainText(p.Reason, AIReasonMax):
		return fmt.Errorf("the reason is %d characters at most, with no control characters", AIReasonMax)
	case p.EndsAt.IsZero():
		return errors.New("the session has no end")
	case p.WindowSeconds <= 0 || p.WindowSeconds > AIWindowMaxSeconds:
		return fmt.Errorf("the window is 1 to %d seconds", AIWindowMaxSeconds)
	case p.IdleSeconds < AIIdleMinSeconds || p.IdleSeconds > AIIdleMaxSeconds:
		return fmt.Errorf("the idle time is %d to %d seconds", AIIdleMinSeconds, AIIdleMaxSeconds)
	case p.MaxOutputBytes <= 0 || p.MaxOutputBytes > AIOutputMaxBytes:
		return fmt.Errorf("the output budget is 1 to %d bytes", AIOutputMaxBytes)
	}
	return nil
}

// AIExecParams are an ai_exec stream's params, as exec's but for the timeout,
// which is required, and the AI session's id (SessionID, its ai_shell's
// session_id) it runs for.
type AIExecParams struct {
	SessionID      string `json:"session_id"`
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// Check refuses what the bridge won't run.
func (p AIExecParams) Check() error {
	switch {
	case p.SessionID == "" || !plainText(p.SessionID, AISessionIDMax):
		return errors.New("the command names no AI session")
	case strings.TrimSpace(p.Command) == "":
		return errors.New("no command to run")
	case len(p.Command) > AICommandMax:
		return fmt.Errorf("a command is %d characters at most", AICommandMax)
	case p.TimeoutSeconds < 1 || p.TimeoutSeconds > AIExecTimeoutMax:
		return fmt.Errorf("the timeout is 1 to %d seconds", AIExecTimeoutMax)
	}
	return nil
}

// AITouch is ai_touch's message: ID is the ai_shell stream's.
type AITouch struct {
	ID string `json:"id"`
}

// AIExtend is ai_extend's message: the ai_shell stream ID's window now ends
// WindowSeconds from now (EndsAt, as ViaVeritas reckons it, only shown).
type AIExtend struct {
	ID            string    `json:"id"`
	EndsAt        time.Time `json:"ends_at"`
	WindowSeconds int       `json:"window_seconds"`
}

// plainText reports whether s is valid UTF-8 of at most max characters with no
// control character or line break.
func plainText(s string, max int) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if utils.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}
