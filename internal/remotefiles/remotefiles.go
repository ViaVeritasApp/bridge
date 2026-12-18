// Package remotefiles carries out the file operations ViaVeritas asks for
// (protocol.FilesRequest) and the file's side of a transfer. It runs inside the
// helper process the bridge starts as the account the computer chose for its
// sessions (config.RunAs), so it never reaches more than that account may.
//
// Paths are absolute and cleaned; no operation follows a symbolic link, and a
// write goes to a temporary file in the same folder renamed over the old one,
// keeping its owner and mode. A refusal is an *Error carrying one of the
// protocol's codes (protocol.CodeFileNotFound…).
package remotefiles

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"bridge/internal/protocol"
)

// Error is a refusal the API names by Code.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Refuse builds an *Error.
func Refuse(code, message string) *Error { return &Error{Code: code, Message: message} }

// CodeOf is err's protocol code, CodeFileDenied for an error that names none.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return protocol.CodeFileDenied
}

// Do carries out op with its arguments (protocol.StatArgs, ReadArgs…, as
// JSON) and answers its result (protocol.StatResult…). put and fetch aren't
// operations here: the API turns them into a write or a transfer.
func Do(ctx context.Context, op protocol.FileOp, args json.RawMessage) (any, error) {
	return do(ctx, op, args)
}

// Source is a file opened to be sent to storage: its bytes, size and SHA-256
// (worked out before it is sent, and checked again as it goes).
type Source struct {
	io.ReadCloser
	Size   int64
	SHA256 string
}

// OpenSource opens path to send it: a regular file, never through a link, at
// most protocol.PutMaxBytes.
func OpenSource(path string) (*Source, error) {
	return openSource(path)
}

// Target is where a transfer to the bridge lands.
type Target struct {
	Path string
	// Size and SHA256 the bytes must have; SHA256 empty when nobody knows it
	// (a URL someone gave), then only the size limit holds.
	Size   int64
	SHA256 string
	// ExpectSHA256 the file at Path must still have; required when it exists.
	ExpectSHA256 string
	// Mode ("0644") for a new file, or to change the replaced one's.
	Mode string
}

// Receive writes r to t.Path through a temporary file renamed over it once the
// bytes are checked, and answers the result.
func Receive(ctx context.Context, t Target, r io.Reader) (*protocol.PutResult, error) {
	return receive(ctx, t, r)
}
