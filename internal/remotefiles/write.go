package remotefiles

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"bridge/internal/protocol"
)

const newFileMode fs.FileMode = 0o644

var errBusy = errors.New("the file is a mount point")

// renameClosed: Windows won't rename a file that is open.
const renameClosed = runtime.GOOS == "windows"

// finfo is what a file in a held folder is, as the system reports it.
type finfo struct {
	mode     fs.FileMode
	size     int64
	nlink    uint64
	dev, ino uint64
	// uid and gid are -1 on Windows.
	uid, gid int
	mtime    time.Time
}

// target is a file about to be written, its folder held open.
type target struct {
	path string
	name string
	dir  *dirHandle
	old  *finfo // nil when nothing is there yet
}

func openTarget(path string, createDirs bool) (*target, error) {
	name := filepath.Base(path)
	if isTop(path) || name == "" {
		return nil, Refuse(protocol.CodeFileDenied, "The path is a folder, not a file.")
	}
	d, err := openDirPath(filepath.Dir(path), createDirs)
	if err != nil {
		return nil, err
	}
	t := &target{path: path, name: name, dir: d}
	fi, err := d.lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return t, nil
	case err != nil:
		d.close()
		return nil, err
	}
	switch typeOf(fi.mode) {
	case protocol.TypeFile:
		t.old = fi
		return t, nil
	case protocol.TypeSymlink:
		d.close()
		return nil, Refuse(protocol.CodeFileSymlink, "The path is a symbolic link, which is never followed.")
	case protocol.TypeDir:
		d.close()
		return nil, Refuse(protocol.CodeFileDenied, "The path is a folder, not a file.")
	}
	d.close()
	return nil, Refuse(protocol.CodeFileDenied, "The path isn't a regular file.")
}

func (t *target) close() { t.dir.close() }

// current hashes the file there now and, with keep, answers its content
// when it is text of up to textMaxBytes.
func (t *target) current(ctx context.Context, keep bool) (string, *string, error) {
	f, err := t.dir.openRead(t.name, t.old)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	h := sha256.New()
	var kept bytes.Buffer
	var w io.Writer = h
	if keep && t.old.size <= textMaxBytes {
		w = io.MultiWriter(h, &limitedBuffer{&kept, textMaxBytes})
	}
	n, err := io.Copy(w, ctxReader{ctx, f})
	if err != nil {
		return "", nil, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !keep || n > textMaxBytes || int64(kept.Len()) != n || looksBinary(kept.Bytes()[:min(kept.Len(), sniffBytes)]) {
		return sum, nil, nil
	}
	s := kept.String()
	return sum, &s, nil
}

// limitedBuffer keeps up to max bytes and takes the rest without keeping it.
type limitedBuffer struct {
	b   *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// commit writes what fill writes to the target: to a temporary file in the
// same folder renamed over it, or, for a file with other names (hard links),
// a mount point or one whose owner can't be kept, into the file itself so it
// stays the same file. mode, when given, is the file's from now on; otherwise
// a new file gets newFileMode and a replaced one keeps its own.
func (t *target) commit(mode *fs.FileMode, fill func(io.Writer) error) (created bool, err error) {
	if err := t.linkedElsewhere(); err != nil {
		return false, err
	}
	tmp, tmpName, err := t.dir.createTemp(t.name)
	if err != nil {
		return false, err
	}
	placed := false
	defer func() {
		tmp.Close()
		if !placed {
			t.dir.remove(tmpName)
		}
	}()
	if err := fill(tmp); err != nil {
		return false, err
	}
	perm := newFileMode
	switch {
	case mode != nil:
		perm = *mode
	case t.old != nil:
		perm = t.old.mode &^ fs.ModeType
	}
	inPlace := t.old != nil && (t.old.nlink > 1 || t.old.dev != t.dir.dev)
	if !inPlace {
		if err := t.dir.keepTemp(tmp); err != nil {
			return false, err
		}
		inPlace = t.old != nil && !t.dir.keepOwner(tmp, t.name, t.old)
	}
	if !inPlace {
		if err := tmp.Chmod(perm); err != nil {
			return false, err
		}
		if err := tmp.Sync(); err != nil {
			return false, err
		}
		if renameClosed {
			tmp.Close()
		}
		if t.old == nil {
			err = t.dir.placeNew(tmpName, t.name)
		} else {
			err = t.dir.replace(tmpName, t.name, t.old)
		}
		switch {
		case err == nil:
			placed = true
			t.dir.sync()
			return t.old == nil, nil
		case !errors.Is(err, errBusy):
			return false, err
		}
	}

	f, err := t.dir.openWrite(t.name, t.old)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	if err := f.Truncate(0); err != nil {
		return false, err
	}
	if _, err := io.Copy(f, tmp); err != nil {
		return false, err
	}
	if mode != nil {
		if err := f.Chmod(*mode); err != nil {
			return false, err
		}
	}
	return false, f.Sync()
}

// linkedElsewhere refuses to write into a file with other names (hard links)
// as root, or one whose owner isn't its folder's: another of its names may be
// a file anyone could link to, such as /etc/sudoers where the system lets
// anyone make a hard link to a file they can't write (macOS).
func (t *target) linkedElsewhere() error {
	if t.old == nil || t.old.nlink <= 1 || t.old.uid < 0 {
		return nil
	}
	if os.Geteuid() == 0 || t.old.uid != t.dir.uid {
		return Refuse(protocol.CodeFileDenied, "The file has other names (hard links), so it isn't written: another of them may be a system file.")
	}
	return nil
}

// tempName is ".<name>.vv-<random>", the name cut so the whole stays within
// what a folder entry may be.
func tempName(name string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	suffix := ".vv-" + hex.EncodeToString(b[:])
	if limit := 255 - 1 - len(suffix); len(name) > limit {
		name = cutText(name, limit)
	}
	return "." + name + suffix
}

func edit(ctx context.Context, a protocol.EditArgs) (*protocol.EditResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	if a.OldText == "" {
		return nil, Refuse(protocol.CodeFileNoMatch, "The text to replace is empty.")
	}
	t, err := openTarget(path, false)
	if err != nil {
		return nil, err
	}
	defer t.close()
	if t.old == nil {
		return nil, Refuse(protocol.CodeFileNotFound, "No such file.")
	}
	if t.old.size > textMaxBytes {
		return nil, Refuse(protocol.CodeFileTooLarge, "The file is too large to edit.")
	}
	sum, old, err := t.current(ctx, true)
	if err != nil {
		return nil, err
	}
	if !sameSHA(sum, a.ExpectSHA256) {
		return nil, Refuse(protocol.CodeFileChanged, "The file changed since its SHA-256 was read.")
	}
	if old == nil {
		return nil, Refuse(protocol.CodeFileBinary, "The file is binary, not text.")
	}
	switch n := strings.Count(*old, a.OldText); {
	case n == 0:
		return nil, Refuse(protocol.CodeFileNoMatch, "The text to replace isn't in the file.")
	case n > 1 && !a.ReplaceAll:
		return nil, Refuse(protocol.CodeFileAmbiguous, "The text to replace is in the file more than once.")
	}
	times := 1
	if a.ReplaceAll {
		times = -1
	}
	updated := strings.Replace(*old, a.OldText, a.NewText, times)
	if _, err := t.commit(nil, writeString(updated)); err != nil {
		return nil, err
	}
	return &protocol.EditResult{
		Path:   path,
		SHA256: sumHex([]byte(updated)),
		Size:   int64(len(updated)),
		Diff:   unifiedDiff(path, *old, updated),
	}, nil
}

func writeString(s string) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	}
}

func write(ctx context.Context, a protocol.WriteArgs) (*protocol.WriteResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	if len(a.Content) > protocol.WriteMaxInlineBytes {
		return nil, Refuse(protocol.CodeFileTooLarge, "The content is larger than 48 KiB.")
	}
	mode, err := parseMode(a.Mode)
	if err != nil {
		return nil, err
	}
	t, err := openTarget(path, a.CreateDirs)
	if err != nil {
		return nil, err
	}
	defer t.close()
	var old *string
	if t.old != nil {
		if old, err = t.checkExpected(ctx, a.ExpectSHA256, true); err != nil {
			return nil, err
		}
	}
	created, err := t.commit(mode, writeString(a.Content))
	if err != nil {
		return nil, err
	}
	res := &protocol.WriteResult{
		Path:    path,
		SHA256:  sumHex([]byte(a.Content)),
		Size:    int64(len(a.Content)),
		Created: created,
	}
	if old != nil && !looksBinary([]byte(a.Content[:min(len(a.Content), sniffBytes)])) {
		res.Diff = unifiedDiff(path, *old, a.Content)
	}
	return res, nil
}

// checkExpected refuses to replace a file whose SHA-256 the caller didn't
// give, or that changed since; with keep it answers the file's text.
func (t *target) checkExpected(ctx context.Context, expect string, keep bool) (*string, error) {
	if expect == "" {
		return nil, Refuse(protocol.CodeFileExists, "A file is already at the path: give its SHA-256 to replace it.")
	}
	sum, old, err := t.current(ctx, keep)
	if err != nil {
		return nil, err
	}
	if !sameSHA(sum, expect) {
		return nil, Refuse(protocol.CodeFileChanged, "The file changed since its SHA-256 was read.")
	}
	return old, nil
}

// receive answers an error reading r as it is, for the caller to tell a
// failed download from a refusal.
func receive(ctx context.Context, tg Target, r io.Reader) (*protocol.PutResult, error) {
	res, err := receiveFile(ctx, tg, r)
	var se sourceError
	if errors.As(err, &se) {
		return nil, se.err
	}
	return res, fileErr(err)
}

type sourceError struct{ err error }

func (e sourceError) Error() string { return e.err.Error() }

type sourceReader struct{ r io.Reader }

func (s sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = sourceError{err}
	}
	return n, err
}

func receiveFile(ctx context.Context, tg Target, r io.Reader) (*protocol.PutResult, error) {
	path, err := cleanPath(tg.Path)
	if err != nil {
		return nil, err
	}
	if tg.Size > protocol.PutMaxBytes {
		return nil, Refuse(protocol.CodeFileTooLarge, "The file is larger than 500 MiB.")
	}
	mode, err := parseMode(tg.Mode)
	if err != nil {
		return nil, err
	}
	limit := int64(protocol.PutMaxBytes)
	if tg.Size > 0 {
		limit = tg.Size
	}
	t, err := openTarget(path, false)
	if err != nil {
		return nil, err
	}
	defer t.close()
	if t.old != nil {
		if _, err := t.checkExpected(ctx, tg.ExpectSHA256, false); err != nil {
			return nil, err
		}
	}
	var (
		sum string
		n   int64
	)
	created, err := t.commit(mode, func(w io.Writer) error {
		h := sha256.New()
		var err error
		n, err = io.Copy(io.MultiWriter(w, h), io.LimitReader(ctxReader{ctx, sourceReader{r}}, limit+1))
		if err != nil {
			return err
		}
		sum = hex.EncodeToString(h.Sum(nil))
		switch {
		case n > limit && tg.Size == 0:
			return Refuse(protocol.CodeFileTooLarge, "The file is larger than 500 MiB.")
		case tg.Size > 0 && n != tg.Size, tg.SHA256 != "" && !sameSHA(sum, tg.SHA256):
			return Refuse(protocol.CodeTransferChecksum, "The bytes received don't match the file's size and SHA-256.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &protocol.PutResult{Path: path, SHA256: sum, Size: n, Created: created}, nil
}

func openSource(path string) (*Source, error) {
	s, err := openSourceFile(path)
	return s, fileErr(err)
}

func openSourceFile(path string) (*Source, error) {
	p, err := cleanPath(path)
	if err != nil {
		return nil, err
	}
	f, fi, err := openRegular(p)
	if err != nil {
		return nil, err
	}
	if fi.size > protocol.PutMaxBytes {
		f.Close()
		return nil, Refuse(protocol.CodeFileTooLarge, "The file is larger than 500 MiB.")
	}
	sum, n, err := hashReader(context.Background(), io.LimitReader(f, protocol.PutMaxBytes+1))
	if err == nil && n > protocol.PutMaxBytes {
		err = Refuse(protocol.CodeFileTooLarge, "The file is larger than 500 MiB.")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Source{
		ReadCloser: &checkedReader{f: f, r: io.LimitReader(f, n+1), h: sha256.New(), size: n, sum: sum},
		Size:       n,
		SHA256:     sum,
	}, nil
}

// checkedReader answers a file's bytes and, at their end, CodeFileChanged
// when they aren't the ones hashed before.
type checkedReader struct {
	f    *os.File
	r    io.Reader
	h    hash.Hash
	size int64
	sum  string
	read int64
}

func (c *checkedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.read += int64(n)
	if c.read > c.size {
		return n, Refuse(protocol.CodeFileChanged, "The file changed while it was sent.")
	}
	if errors.Is(err, io.EOF) && (c.read != c.size || hex.EncodeToString(c.h.Sum(nil)) != c.sum) {
		return n, Refuse(protocol.CodeFileChanged, "The file changed while it was sent.")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fileErr(err)
	}
	return n, err
}

func (c *checkedReader) Close() error { return c.f.Close() }
