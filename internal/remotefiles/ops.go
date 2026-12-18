package remotefiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"bridge/internal/protocol"
)

const (
	maxPathBytes = 4096
	// textMaxBytes caps a file that grep searches and edit or write reads whole.
	textMaxBytes = 16 << 20
	// sniffBytes is how much of a file tells text from binary.
	sniffBytes = 8 << 10
	// answerBudget is the most a list, find or grep answer weighs as JSON, well
	// under what one message on the socket may.
	answerBudget = 700 << 10
)

func do(ctx context.Context, op protocol.FileOp, args json.RawMessage) (any, error) {
	switch op {
	case protocol.FileStat:
		return run(ctx, args, stat)
	case protocol.FileList:
		return run(ctx, args, list)
	case protocol.FileRead:
		return run(ctx, args, read)
	case protocol.FileFind:
		return run(ctx, args, find)
	case protocol.FileGrep:
		return run(ctx, args, grep)
	case protocol.FileAnalyse:
		return run(ctx, args, analyse)
	case protocol.FileEdit:
		return run(ctx, args, edit)
	case protocol.FileWrite:
		return run(ctx, args, write)
	case protocol.FileRoots:
		return run(ctx, args, roots)
	case protocol.FileMkdir:
		return run(ctx, args, mkdir)
	case protocol.FileMove:
		return run(ctx, args, move)
	case protocol.FileDelete:
		return run(ctx, args, remove)
	}
	return nil, Refuse(protocol.CodeFileDenied, "This file operation isn't one the bridge carries out.")
}

func run[A, R any](ctx context.Context, raw json.RawMessage, f func(context.Context, A) (R, error)) (any, error) {
	var a A
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, Refuse(protocol.CodeFileDenied, "The operation's arguments aren't valid.")
	}
	r, err := f(ctx, a)
	if err != nil {
		return nil, fileErr(err)
	}
	return r, nil
}

// cleanPath accepts an absolute path with no "." or ".." part and no control
// character, and answers it cleaned (doubled or trailing separators gone). A
// path that starts with two separators (a network share, or Windows' \\?\
// and \\.\ forms) is refused.
func cleanPath(p string) (string, error) {
	bad := Refuse(protocol.CodeFileDenied, "The path must be absolute, with no . or .. part.")
	if p == "" || len(p) > maxPathBytes || !utf8.ValidString(p) {
		return "", bad
	}
	if len(p) >= 2 && os.IsPathSeparator(p[0]) && os.IsPathSeparator(p[1]) {
		return "", Refuse(protocol.CodeFileDenied, "Network shares and device paths aren't reached: the path must start at a disk.")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", bad
		}
	}
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(uint8(r)) }) {
		if part == "." || part == ".." {
			return "", bad
		}
	}
	if !filepath.IsAbs(p) {
		return "", bad
	}
	return filepath.Clean(p), nil
}

// fileErr turns what the system answered into a refusal with a short message.
func fileErr(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Refuse(protocol.CodeFileDenied, "The operation took too long and was stopped.")
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Refuse(protocol.CodeFileNotFound, "No such file or folder.")
	case errors.Is(err, fs.ErrPermission):
		return Refuse(protocol.CodeFileDenied, "Permission denied.")
	case errors.Is(err, syscall.ELOOP):
		return Refuse(protocol.CodeFileSymlink, "The path is a symbolic link, which is never followed.")
	case errors.Is(err, syscall.ENOTDIR):
		return Refuse(protocol.CodeFileNotFound, "A part of the path isn't a folder.")
	case errors.Is(err, syscall.EISDIR):
		return Refuse(protocol.CodeFileDenied, "The path is a folder.")
	case errors.Is(err, syscall.ENOSPC):
		return Refuse(protocol.CodeFileDenied, "No space is left on the disk.")
	case errors.Is(err, syscall.EROFS):
		return Refuse(protocol.CodeFileDenied, "The disk is read-only.")
	case errors.Is(err, syscall.ENAMETOOLONG):
		return Refuse(protocol.CodeFileDenied, "The name is too long.")
	}
	return Refuse(protocol.CodeFileDenied, "The file couldn't be used.")
}

func typeOf(m fs.FileMode) protocol.FileType {
	switch {
	case m.IsRegular():
		return protocol.TypeFile
	case m.IsDir():
		return protocol.TypeDir
	case m&fs.ModeSymlink != 0:
		return protocol.TypeSymlink
	}
	return protocol.TypeOther
}

// modeBits is m as Unix permission bits, setuid, setgid and sticky included.
func modeBits(m fs.FileMode) uint32 {
	bits := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		bits |= 0o1000
	}
	return bits
}

func modeString(m fs.FileMode) string { return fmt.Sprintf("%04o", modeBits(m)) }

// parseMode reads an octal mode ("0644"); "" is no mode.
func parseMode(s string) (*fs.FileMode, error) {
	if s == "" {
		return nil, nil
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil || len(s) > 4 || n > 0o7777 {
		return nil, Refuse(protocol.CodeFileDenied, "The mode must be octal, such as 0644.")
	}
	m := fs.FileMode(n & 0o777)
	if n&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if n&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if n&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return &m, nil
}

var errNotFolder = Refuse(protocol.CodeFileDenied, "The path isn't a folder.")

// linkRefusal: a link at the path (last) or on the way to it.
func linkRefusal(last bool) error {
	if last {
		return Refuse(protocol.CodeFileSymlink, "The path is a symbolic link, which is never followed.")
	}
	return Refuse(protocol.CodeFileSymlink, "A folder on the path is a symbolic link, which is never followed.")
}

// isTop: path is the top of a disk ("/", "C:\\").
func isTop(path string) bool { return path == filepath.Dir(path) }

// openRegular opens path to read it: a regular file, reached without
// following a link anywhere on the way.
func openRegular(path string) (*os.File, *finfo, error) {
	d, name, err := entry(path)
	if err != nil {
		return nil, nil, err
	}
	defer d.close()
	fi, err := d.lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if err := wantRegular(fi.mode); err != nil {
		return nil, nil, err
	}
	f, err := d.openRead(name, fi)
	if err != nil {
		return nil, nil, err
	}
	return f, fi, nil
}

func wantRegular(m fs.FileMode) error {
	switch typeOf(m) {
	case protocol.TypeFile:
		return nil
	case protocol.TypeSymlink:
		return Refuse(protocol.CodeFileSymlink, "The path is a symbolic link, which is never followed.")
	case protocol.TypeDir:
		return Refuse(protocol.CodeFileDenied, "The path is a folder, not a file.")
	}
	return Refuse(protocol.CodeFileDenied, "The path isn't a regular file.")
}

// jsonLen is how many bytes s takes as a JSON string, its quotes included,
// escaped as encoding/json escapes it.
func jsonLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t':
				n += 2
			case c < 0x20 || c == '<' || c == '>' || c == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += len(string(utf8.RuneError))
		case r == '\u2028' || r == '\u2029':
			n += 6
		default:
			n += size
		}
		i += size
	}
	return n
}

// ctxReader stops reading once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func hashReader(ctx context.Context, r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, r})
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sameSHA(a, b string) bool { return strings.EqualFold(a, b) }

// looksBinary: a NUL byte, or more than a tenth of the bytes being control
// characters or not UTF-8. head may end inside a character.
func looksBinary(head []byte) bool {
	if len(head) == 0 {
		return false
	}
	odd := 0
	for i := 0; i < len(head); {
		c := head[i]
		if c == 0 {
			return true
		}
		if c < utf8.RuneSelf {
			if c < 0x20 && !strings.ContainsRune("\t\n\r\f\v\b\x1b", rune(c)) || c == 0x7f {
				odd++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(head[i:])
		if r == utf8.RuneError && size == 1 {
			if len(head)-i < utf8.UTFMax && !utf8.FullRune(head[i:]) {
				break
			}
			odd++
		}
		i += size
	}
	return odd*10 > len(head)
}

// sniff reads up to sniffBytes from the start of f and goes back there.
func sniff(f io.ReadSeeker) ([]byte, error) {
	buf := make([]byte, sniffBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// cutText cuts s to at most max bytes, never inside a character.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
