package fileops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"bridge/internal/apisocket"
	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/utils"
)

// The most of the helper's output kept: its answer, then what it said on its
// standard error, for the log.
const (
	maxHelperAnswer = apisocket.MaxMessage
	maxHelperStderr = 4 << 10
	// helperGrace is how long the helper has to stop by itself, at its
	// deadline or once told to stop, before it is killed.
	helperGrace = 3 * time.Second
)

func helperProgram() (string, []string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	return exe, []string{HelperCommand}, nil
}

// command is the helper for req, started as the account sessions run as now,
// and done lets go of that account once the helper ended. A request of a
// member's file browser (req.session) runs as that session's account or not
// at all: the session ends when that account is no longer the one. The
// helper is told to stop when ctx ends (stop), and killed helperGrace later.
func (s *Service) command(ctx context.Context, req *helperRequest) (cmd *exec.Cmd, done func(), why *refusal) {
	acct, err := s.resolve(s.config().SessionsRunAs())
	if err != nil {
		if req.session != nil {
			req.session.stream.Close(codeEnded, "nobody is signed in at this computer now")
			return nil, nil, &refusal{Code: codeUnavailable, Message: err.Error()}
		}
		return nil, nil, &refusal{Code: protocol.CodeFileDenied, Message: err.Error()}
	}
	if req.session != nil && acct.Label() != req.session.account {
		acct.Release()
		req.session.stream.Close(codeEnded, "someone else is signed in at this computer now")
		return nil, nil, &refusal{Code: codeUnavailable, Message: "the file browser's session ended: someone else is signed in at this computer now"}
	}
	exe, args, err := s.program()
	if err != nil {
		acct.Release()
		logx.Warn("files", "the file helper can't start: %v", err)
		return nil, nil, &refusal{Code: codeError, Message: "the bridge couldn't carry it out"}
	}
	req.Env = bridgeEnv()
	cmd = exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = acct.ProcAttr()
	cmd.Env, cmd.Dir = helperEnv(acct), helperDir(acct)
	cmd.Cancel = func() error {
		stop(cmd.Process)
		return nil
	}
	cmd.WaitDelay = helperGrace
	return cmd, acct.Release, nil
}

// spawn carries out req in the helper and answers what it wrote. The helper
// stops by itself past timeout, and is stopped past that or when ctx ends
// (the bridge stopping, or Enforce).
func (s *Service) spawn(ctx context.Context, req helperRequest, timeout time.Duration) json.RawMessage {
	req.Deadline = time.Now().Add(timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout+helperGrace)
	defer cancel()
	cmd, done, why := s.command(ctx, &req)
	if why != nil {
		return refuse(why.Code, why.Message)
	}
	defer done()
	in, err := json.Marshal(req)
	if err != nil {
		return refuse(codeInvalid, "the request couldn't be written")
	}
	cmd.Stdin = bytes.NewReader(in)
	out, stderr := &capped{max: maxHelperAnswer}, &capped{max: maxHelperStderr}
	cmd.Stdout, cmd.Stderr = out, stderr
	runErr := cmd.Run()

	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return refuse(codeTimeout, fmt.Sprintf("it took longer than %s, so it was stopped", timeout))
	case ctx.Err() != nil:
		return refuse(codeError, "it was stopped")
	case out.over:
		return refuse(protocol.CodeFileTooLarge, "the answer is too large to send")
	}
	if answer := lastLine(out.buf.Bytes()); len(answer) > 0 && answer[0] == '{' && json.Valid(answer) {
		return answer
	}
	logx.Warn("files", "the file helper failed (%v): %s", runErr, utils.Printable(stderr.buf.String(), false))
	return refuse(codeError, "the bridge couldn't carry it out")
}

// spawnPipe carries out req in the helper with in after the request on its
// standard input and its standard output written to out, until it exits or
// ctx ends. A refusal before it starts is a *refusal.
func (s *Service) spawnPipe(ctx context.Context, req helperRequest, in io.Reader, out io.Writer) error {
	cmd, done, why := s.command(ctx, &req)
	if why != nil {
		return why
	}
	defer done()
	head, err := json.Marshal(req)
	if err != nil {
		return &refusal{Code: codeInvalid, Message: "the request couldn't be written"}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stderr := &capped{max: maxHelperStderr}
	cmd.Stdout, cmd.Stderr = out, stderr
	if err := cmd.Start(); err != nil {
		logx.Warn("files", "the file helper didn't start: %v", err)
		return &refusal{Code: codeError, Message: "the bridge couldn't carry it out"}
	}
	// Wait closes the helper's standard input once it exits, which ends this copy.
	go func() {
		if _, err := stdin.Write(append(head, '\n')); err == nil && in != nil {
			_, _ = io.Copy(stdin, in)
		}
		_ = stdin.Close()
	}()
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		logx.Warn("files", "the file helper failed (%v): %s", err, utils.Printable(stderr.buf.String(), false))
		return err
	}
	return nil
}

// capped keeps the first max bytes written to it, and takes the rest without
// keeping it, so the helper never blocks on a full pipe.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	keep := p
	if room := c.max - c.buf.Len(); len(keep) > room {
		c.over, keep = true, keep[:max(room, 0)]
	}
	c.buf.Write(keep)
	return len(p), nil
}

// lastLine is the helper's answer: the last line it wrote, should anything
// it calls have written to its standard output before.
func lastLine(b []byte) []byte {
	b = bytes.TrimRight(b, "\r\n\t ")
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return bytes.TrimSpace(b)
}
