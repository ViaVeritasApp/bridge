package fileops

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"bridge/internal/protocol"
	"bridge/internal/remotefiles"
)

// HelperCommand is the bridge's hidden subcommand that is the helper.
const HelperCommand = "remote-files"

// maxHelperRequest bounds what the helper reads from its standard input.
const maxHelperRequest = 1 << 20

// helperRequest is what the bridge writes to the helper's standard input, as
// its first line: a file operation, a transfer, or a file_get's or file_put's
// file. A file_put's bytes follow the line; a file_get's come back in frames
// (writeFrame) before the answer.
type helperRequest struct {
	Op       protocol.FileOp         `json:"op,omitempty"`
	Args     json.RawMessage         `json:"args,omitempty"`
	Transfer *protocol.Transfer      `json:"transfer,omitempty"`
	Get      *protocol.FileGetParams `json:"get,omitempty"`
	Put      *protocol.FilePutParams `json:"put,omitempty"`
	// Env holds the bridge's proxy and certificate settings: the helper starts
	// with a clean environment, and reaches storage as the bridge would.
	Env map[string]string `json:"env,omitempty"`
	// Deadline is when the helper stops what it does, takes its temporary
	// file away and answers CodeTimeout: a little before the bridge would
	// stop it.
	Deadline time.Time `json:"deadline,omitzero"`
	// session is the member's file browser the request belongs to: the
	// helper starts as its account or not at all.
	session *session
}

// passedEnv is what of the bridge's environment the helper is given, through
// its request rather than its environment, so Windows can still build the
// signed-in person's own.
var passedEnv = []string{
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

func bridgeEnv() map[string]string {
	out := map[string]string{}
	for _, k := range passedEnv {
		if v, ok := os.LookupEnv(k); ok {
			out[k] = v
		}
	}
	return out
}

// RunHelper is the helper on the process's standard input and output. SIGINT
// or SIGTERM (how the bridge stops it) stops what it does, its temporary file
// taken away, before it answers and exits.
func RunHelper() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return ServeHelper(ctx, os.Stdin, os.Stdout)
}

// ServeHelper is the helper: one request from in, carried out with
// remotefiles as the account the helper runs as, its answer written to out as
// one line of JSON (a protocol.FilesAnswer, or a protocol.TransferAnswer).
func ServeHelper(ctx context.Context, in io.Reader, out io.Writer) error {
	var req helperRequest
	br := bufio.NewReaderSize(in, 64<<10)
	raw, err := readRequest(br)
	if err == nil {
		err = json.Unmarshal(raw, &req)
	}
	if err != nil {
		_ = writeAnswer(out, protocol.FilesAnswer{Code: codeInvalid, Message: "the request couldn't be read"})
		return fmt.Errorf("read the request: %w", err)
	}
	for _, k := range passedEnv {
		if v, ok := req.Env[k]; ok {
			_ = os.Setenv(k, v)
		}
	}
	if !req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline)
		defer cancel()
	}
	switch {
	case req.Transfer != nil:
		return writeAnswer(out, runTransfer(ctx, *req.Transfer))
	case req.Get != nil:
		return serveGet(ctx, *req.Get, out)
	case req.Put != nil:
		return writeAnswer(out, servePut(ctx, *req.Put, br))
	}
	return writeAnswer(out, runOp(ctx, req.Op, req.Args))
}

// readRequest is the request's line: up to its newline, or all there is.
func readRequest(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxHelperRequest {
			return nil, errors.New("the request is too large")
		}
		switch {
		case err == nil, errors.Is(err, io.EOF):
			return line, nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return nil, err
		}
	}
}

// GetResult is a file_get's answer once its bytes went.
type GetResult struct {
	Size int64 `json:"size"`
}

// serveGet sends the file's bytes in frames, then its answer.
func serveGet(ctx context.Context, p protocol.FileGetParams, out io.Writer) error {
	fw := &frameWriter{w: out}
	n, err := remotefiles.Send(ctx, p.Path, fw)
	if fw.err != nil {
		return fw.err
	}
	if werr := writeFrame(out, nil); werr != nil {
		return werr
	}
	if err != nil {
		code, msg := refusalOf(err)
		return writeAnswer(out, protocol.FilesAnswer{Code: code, Message: msg})
	}
	return writeAnswer(out, protocol.FilesAnswer{OK: true, Result: GetResult{Size: n}})
}

// servePut takes exactly p.Size bytes from in into the file at p.Path, once
// they are the SHA-256 p names.
func servePut(ctx context.Context, p protocol.FilePutParams, in io.Reader) protocol.FilesAnswer {
	res, err := remotefiles.Receive(ctx, remotefiles.Target{
		Path: p.Path, Size: p.Size, SHA256: strings.ToLower(p.SHA256), ExpectSHA256: p.ExpectSHA256,
	}, io.LimitReader(in, p.Size))
	if err != nil {
		code, msg := refusalOf(err)
		return protocol.FilesAnswer{Code: code, Message: msg}
	}
	return protocol.FilesAnswer{OK: true, Result: res}
}

func runOp(ctx context.Context, op protocol.FileOp, args json.RawMessage) protocol.FilesAnswer {
	if !opAllowed(op) {
		return protocol.FilesAnswer{Code: codeInvalid, Message: fmt.Sprintf("there is no file operation %q", op)}
	}
	result, err := remotefiles.Do(ctx, op, args)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return protocol.FilesAnswer{Code: codeTimeout, Message: "it took too long, so it was stopped"}
	}
	if err != nil {
		code, msg := refusalOf(err)
		return protocol.FilesAnswer{Code: code, Message: msg}
	}
	return protocol.FilesAnswer{OK: true, Result: result}
}

func writeAnswer(out io.Writer, answer any) error {
	b, err := json.Marshal(answer)
	if err != nil {
		b, _ = json.Marshal(protocol.FilesAnswer{Code: codeError, Message: "the answer couldn't be written"})
	}
	_, werr := out.Write(append(b, '\n'))
	return errors.Join(err, werr)
}

// refusalOf is err's protocol code and its message without the code.
func refusalOf(err error) (code, message string) {
	var e *remotefiles.Error
	if errors.As(err, &e) {
		return e.Code, e.Message
	}
	return remotefiles.CodeOf(err), err.Error()
}
