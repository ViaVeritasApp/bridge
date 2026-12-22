package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"strings"
	"sync/atomic"
	"time"

	pty "github.com/aymanbagabas/go-pty"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/platform"
	"bridge/internal/streams"
	"bridge/internal/utils"
)

const (
	// Idle: a terminal nothing is typed in or written to for this long ends.
	Idle = 15 * time.Minute
	// MaxTime is the longest a terminal stays open.
	MaxTime = 4 * time.Hour
	// MaxTerminals and MaxCommands open at once on this bridge.
	MaxTerminals = 3
	MaxCommands  = 4
	// DefaultTimeout and MaxTimeout of a command.
	DefaultTimeout = 5 * time.Minute
	MaxTimeout     = time.Hour
	// MaxCommand is the longest command line taken.
	MaxCommand = 4096
)

// configSource is where sessions read the config: set by Register while
// sessions an earlier registry opened may still be reading it.
var configSource atomic.Pointer[func() config.Config]

// resolve is Resolve, swapped in tests for an account whose shell can't start.
var resolve = Resolve

func configOf() config.Config {
	if fn := configSource.Load(); fn != nil {
		return (*fn)()
	}
	return config.LoadOrDefaults()
}

// Register offers terminals ("terminal") and commands ("exec"), and an AI
// session's shell and commands (streams.KindAIShell, KindAIExec), on reg; cfg
// is where it reads who they run as and whether the screen says so.
func Register(reg *streams.Registry, cfg func() config.Config) {
	configSource.Store(&cfg)
	reg.HandleChecked("terminal", config.FeatureTerminal, MaxTerminals, checkTerminal, Terminal)
	reg.HandleChecked("exec", config.FeatureTerminal, MaxCommands, checkCommand, Exec)
	reg.HandleChecked(streams.KindAIShell, config.FeatureAISessions, MaxAIShells, checkAIShell, AIShell)
	reg.HandleChecked(streams.KindAIExec, config.FeatureAISessions, MaxAICommands, checkAICommand, AIExec)
}

type terminalParams struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

type commandParams struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// checkAccount refuses a session before it opens when there is nobody to run it as.
func checkAccount(streams.Open) error {
	a, err := Resolve(configOf().SessionsRunAs())
	if err != nil {
		return err
	}
	a.Release()
	return nil
}

func checkTerminal(o streams.Open) error {
	if err := ptyAvailable(); err != nil {
		return err
	}
	return checkAccount(o)
}

func checkCommand(o streams.Open) error {
	var p commandParams
	if err := json.Unmarshal(o.Params, &p); err != nil || strings.TrimSpace(p.Command) == "" {
		return errors.New("no command to run")
	}
	if len(p.Command) > MaxCommand {
		return fmt.Errorf("a command is %d characters at most", MaxCommand)
	}
	return checkAccount(o)
}

// Terminal runs a login shell in a pseudo-terminal: what ViaVeritas sends is
// typed into it, what it writes goes back, and a resize resizes it. It ends
// when the shell exits (with its exit code), when ViaVeritas closes it, after
// Idle without input or output, or after MaxTime.
func Terminal(s *streams.Stream) error {
	var p terminalParams
	_ = json.Unmarshal(s.Params, &p)
	return runShell(s, shell{
		cols: p.Cols, rows: p.Rows,
		idle: Idle, idleMessage: "nothing happened in it for fifteen minutes", outputIsActivity: true,
		longest: MaxTime, longestCode: streams.CodeTooLong, longestMessage: "it was open four hours, the longest a terminal stays",
		opened: func(cfg config.Config, acct *Account) {
			tell(cfg, fmt.Sprintf("%s opened a terminal on this computer, as %s.", who(s.User), acct.Label()),
				fmt.Sprintf("%s opened a terminal on this computer, as %s (stream %s).", who(s.User), acct.Label(), s.ID))
		},
	})
}

// checkEvery is how often an open shell looks at its idle clock and at who
// sessions run as.
var checkEvery = 30 * time.Second

// shell is how one shell session runs: a member's terminal, or an AI session's.
type shell struct {
	cols, rows int
	// idle ends it after this long without input, or output too when outputIsActivity.
	idle             time.Duration
	idleMessage      string
	outputIsActivity bool
	// last is when it was last active, in Unix nanoseconds: shared with what
	// else counts as activity (ai_touch). nil: its own.
	last *atomic.Int64
	// longest ends it with longestCode; extend moves that end to the duration it
	// receives from now (an AI session extended). nil for a terminal.
	longest                     time.Duration
	extend                      <-chan time.Duration
	longestCode, longestMessage string
	// budget is the most it sends ViaVeritas before it ends with CodeBudget; 0 for no limit.
	budget        int64
	budgetMessage string
	// opened says it opened, once the shell started.
	opened func(cfg config.Config, acct *Account)
}

// runShell runs the account's login shell in a pseudo-terminal as sh says,
// until the shell exits (CodeDone with its exit code), ViaVeritas closes it, or
// one of sh's limits ends it.
func runShell(s *streams.Stream, sh shell) error {
	cfg := configOf()
	acct, err := resolve(cfg.SessionsRunAs())
	if err != nil {
		return err
	}
	defer acct.Release()
	Inform(s, acct.Label(), acct.System)

	pt, err := pty.New()
	if err != nil {
		return fmt.Errorf("a terminal couldn't be made on this computer: %w", err)
	}
	defer pt.Close()
	_ = pt.Resize(clamp(sh.cols, 20, 500, 80), clamp(sh.rows, 5, 200, 24))
	prepareTTY(pt, acct)
	cmd := pt.Command(acct.Shell, acct.shellArgs()...)
	cmd.Env, cmd.Dir, cmd.SysProcAttr = acct.env(), acct.Home, acct.sysProcAttr(false)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("the shell didn't start: %w", err)
	}
	if sh.opened != nil {
		sh.opened(cfg, acct)
	}

	last := sh.last
	if last == nil {
		last = new(atomic.Int64)
	}
	touch := func() { last.Store(time.Now().UnixNano()) }
	touch()
	output, spent := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(output)
		buf := make([]byte, streams.ChunkSize)
		var sent int64
		for {
			n, err := pt.Read(buf)
			if n > 0 {
				chunk, over := buf[:n], false
				if sh.budget > 0 && sent+int64(n) > sh.budget {
					chunk, over = chunk[:sh.budget-sent], true
				}
				if sh.outputIsActivity {
					touch()
				}
				if len(chunk) > 0 {
					if _, werr := s.Write(chunk); werr != nil {
						return
					}
					sent += int64(len(chunk))
				}
				if over {
					close(spent)
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, streams.ChunkSize)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				touch()
				if _, werr := pt.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	// A resize never reaches the terminal once it is closed.
	stopResizing, resized := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stopResizing)
		<-resized
	}()
	go func() {
		defer close(resized)
		for {
			select {
			case size := <-s.Resizes():
				_ = pt.Resize(clamp(size.Cols, 20, 500, 80), clamp(size.Rows, 5, 200, 24))
			case <-stopResizing:
				return
			}
		}
	}()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	longest := time.NewTimer(sh.longest)
	defer longest.Stop()
	for {
		select {
		case <-exited:
			// What the shell wrote last still goes out before the stream closes.
			select {
			case <-output:
			case <-time.After(2 * time.Second):
			}
			code := 0
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			s.Exit(code)
			return nil
		case <-s.Context().Done():
			stopProcess(cmd.Process)
			return nil
		case <-spent:
			stopProcess(cmd.Process)
			s.Close(streams.CodeBudget, sh.budgetMessage)
			return nil
		case <-longest.C:
			stopProcess(cmd.Process)
			s.Close(sh.longestCode, sh.longestMessage)
			return nil
		case d := <-sh.extend:
			longest.Reset(d)
		case <-tick.C:
			if configOf().SessionsRunAs() != cfg.SessionsRunAs() {
				stopProcess(cmd.Process)
				s.Close(streams.CodeEnded, "this computer changed the account sessions run as")
				return nil
			}
			if time.Since(time.Unix(0, last.Load())) >= sh.idle {
				stopProcess(cmd.Process)
				s.Close(streams.CodeIdle, sh.idleMessage)
				return nil
			}
		}
	}
}

// Exec runs one command line in the account's shell, its output (and errors)
// streamed back as it comes, then its exit code. It ends early when ViaVeritas
// closes it, or past its timeout (5 minutes unless asked, an hour at most).
func Exec(s *streams.Stream) error {
	var p commandParams
	_ = json.Unmarshal(s.Params, &p)
	timeout := DefaultTimeout
	if p.TimeoutSeconds > 0 {
		timeout = min(time.Duration(p.TimeoutSeconds)*time.Second, MaxTimeout)
	}
	return runCommand(s, p.Command, timeout, func(cfg config.Config, acct *Account) {
		tell(cfg, fmt.Sprintf("%s ran a command on this computer, as %s: %s", who(s.User), acct.Label(), firstLine(p.Command)),
			fmt.Sprintf("%s ran %q on this computer, as %s (stream %s).", who(s.User), program(p.Command), acct.Label(), s.ID))
	})
}

// runCommand runs command in the account's shell until it exits (CodeDone
// with its exit code), ViaVeritas closes it, or timeout (CodeTimeout).
func runCommand(s *streams.Stream, command string, timeout time.Duration, started func(cfg config.Config, acct *Account)) error {
	cfg := configOf()
	acct, err := resolve(cfg.SessionsRunAs())
	if err != nil {
		return err
	}
	defer acct.Release()
	Inform(s, acct.Label(), acct.System)

	ctx, cancel := context.WithTimeout(s.Context(), timeout)
	defer cancel()
	name, args := acct.commandArgs(command)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env, cmd.Dir, cmd.SysProcAttr = acct.env(), acct.Home, acct.sysProcAttr(true)
	cmd.Stdout, cmd.Stderr = s, s
	cmd.Cancel = func() error {
		stopProcess(cmd.Process)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	// The screen tells of a command only once it runs: one that never started
	// did nothing on this computer.
	if err = cmd.Start(); err == nil {
		started(cfg, acct)
		err = cmd.Wait()
	}
	switch {
	case s.Context().Err() != nil:
		return nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.Close(streams.CodeTimeout, fmt.Sprintf("it ran longer than %s, so it was stopped", timeout))
		return nil
	case cmd.ProcessState == nil:
		return fmt.Errorf("the command didn't start: %w", err)
	}
	s.Exit(cmd.ProcessState.ExitCode())
	return nil
}

// tell records what was opened in the log (who, as whom, the stream, never a
// command's text: everyone on the computer may read the log), and says it on
// the screen when the computer wants it said.
func tell(cfg config.Config, notice, record string) {
	logInfo(record)
	if cfg.SessionNotices() {
		announce(notice)
	}
}

// Tell logs record, and says notice on this computer's screen when it wants
// it said: for what other packages open (a member's file browser).
func Tell(cfg config.Config, notice, record string) { tell(cfg, notice, record) }

// Who names whoever opened a stream, as the notices do.
func Who(u streams.User) string { return who(u) }

// Inform sends ViaVeritas the stream's stream_info: who it runs as, and on a
// Mac without Full Disk Access `full_disk_access: false`, since macOS then
// keeps everything the session starts out of Desktop, Documents, Downloads,
// iCloud Drive and other disks, and the member sees "operation not permitted"
// with no reason given. The key is left out when the access is there or
// unknown.
func Inform(s *streams.Stream, runAs string, system bool) {
	info := map[string]any{"run_as": runAs, "system": system}
	if platform.MissingFullDiskAccess() {
		info["full_disk_access"] = false
		logx.Warn("remote", "stream %s: macOS keeps it out of Desktop, Documents, Downloads, iCloud Drive and other disks until %s has Full Disk Access (System Settings › Privacy & Security › Full Disk Access)", s.ID, config.InstalledBinary())
	}
	s.Info(info)
}

// EndSessions ends every terminal and command, an AI session's too, and every
// file browser with its transfers: each runs as the account it started as,
// and the computer changed who sessions run as.
func EndSessions(reg *streams.Registry) {
	for _, st := range reg.List() {
		switch st.Kind {
		case "terminal", "exec", streams.KindAIShell, streams.KindAIExec, streams.KindFiles, streams.KindFileGet, streams.KindFilePut:
			reg.End(st.ID, streams.CodeEnded, "this computer changed the account sessions run as")
		}
	}
}

func clamp(v, lo, hi, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return max(lo, min(hi, v))
}

// firstLine is what a notice shows of a command: its first line, cut on a
// character, and how many lines more it ran.
func firstLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	line := strings.TrimRight(lines[0], "\r")
	if r := []rune(line); len(r) > 120 {
		line = string(r[:120]) + "…"
	}
	line = utils.Printable(line, false)
	more := 0
	for _, l := range lines[1:] {
		if strings.TrimSpace(l) != "" {
			more++
		}
	}
	switch {
	case more == 1:
		line += " … (+1 line)"
	case more > 1:
		line += fmt.Sprintf(" … (+%d lines)", more)
	}
	return line
}

// program is the name of what a command runs: its first word but the
// variables set for it, never its arguments.
func program(command string) string {
	for _, f := range strings.Fields(command) {
		if strings.Contains(f, "=") {
			continue
		}
		f = path.Base(strings.ReplaceAll(strings.Trim(f, `"'`), `\`, "/"))
		if r := []rune(f); len(r) > 64 {
			f = string(r[:64]) + "…"
		}
		return utils.Printable(f, false)
	}
	return "a command"
}

func who(u streams.User) string {
	switch {
	case u.Name != "":
		return utils.Printable(u.Name, false)
	case u.Email != "":
		return utils.Printable(u.Email, false)
	}
	return "Someone in ViaVeritas"
}
