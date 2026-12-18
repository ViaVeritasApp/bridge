package remotefiles

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"bridge/internal/protocol"
)

func roots(context.Context, protocol.RootsArgs) (*protocol.RootsResult, error) {
	res := &protocol.RootsResult{Roots: systemRoots()}
	// A home reached through a link (macOS's /var/root) isn't offered: nothing under it opens.
	if home, err := os.UserHomeDir(); err == nil {
		if home, err := cleanPath(home); err == nil {
			if d, err := openDirPath(home, false); err == nil {
				d.close()
				res.Home = &home
			}
		}
	}
	return res, nil
}

// entry is a path's folder, held open, and its name in it.
func entry(path string) (*dirHandle, string, error) {
	name := filepath.Base(path)
	if isTop(path) || name == "" {
		return nil, "", Refuse(protocol.CodeFileDenied, "The path is the top of a disk.")
	}
	d, err := openDirPath(filepath.Dir(path), false)
	if err != nil {
		return nil, "", err
	}
	return d, name, nil
}

func mkdir(_ context.Context, a protocol.MkdirArgs) (*protocol.MkdirResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	d, name, err := entry(path)
	if err != nil {
		return nil, err
	}
	defer d.close()
	if err := d.mkdir(name); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, Refuse(protocol.CodeFileExists, "Something is already at the path.")
		}
		return nil, err
	}
	d.sync()
	return &protocol.MkdirResult{Path: path}, nil
}

func move(_ context.Context, a protocol.MoveArgs) (*protocol.MoveResult, error) {
	from, err := cleanPath(a.From)
	if err != nil {
		return nil, err
	}
	to, err := cleanPath(a.To)
	if err != nil {
		return nil, err
	}
	if samePath(from, to) {
		return nil, Refuse(protocol.CodeFileExists, "Something is already at the path.")
	}
	if inside(to, from) {
		return nil, Refuse(protocol.CodeFileDenied, "A folder can't move into itself.")
	}
	src, fromName, err := entry(from)
	if err != nil {
		return nil, err
	}
	defer src.close()
	if _, err := src.lstat(fromName); err != nil {
		return nil, err
	}
	dst, toName := src, filepath.Base(to)
	if !samePath(filepath.Dir(from), filepath.Dir(to)) {
		if dst, toName, err = entry(to); err != nil {
			return nil, err
		}
		defer dst.close()
	}
	if _, err := dst.lstat(toName); err == nil {
		return nil, Refuse(protocol.CodeFileExists, "Something is already at the path.")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := moveEntry(src, fromName, dst, toName); err != nil {
		return nil, err
	}
	src.sync()
	if dst != src {
		dst.sync()
	}
	return &protocol.MoveResult{From: from, To: to}, nil
}

func remove(_ context.Context, a protocol.DeleteArgs) (*protocol.DeleteResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	d, name, err := entry(path)
	if err != nil {
		return nil, err
	}
	defer d.close()
	if err := d.removeEntry(name); err != nil {
		return nil, err
	}
	d.sync()
	return &protocol.DeleteResult{Path: path}, nil
}

var (
	errNotEmpty    = Refuse(protocol.CodeFileNotEmpty, "The folder isn't empty: only an empty folder is deleted.")
	errCrossDevice = Refuse(protocol.CodeFileCrossDevice, "The new path is on another disk or volume: a move stays on the same one.")
	errTaken       = Refuse(protocol.CodeFileExists, "Something is already at the path.")
)

// samePath compares cleaned paths as the system does: without case on Windows.
func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// inside: child is under parent (both cleaned).
func inside(child, parent string) bool {
	if !strings.HasSuffix(parent, string(filepath.Separator)) {
		parent += string(filepath.Separator)
	}
	return len(child) > len(parent) && samePath(child[:len(parent)], parent)
}

// Send writes the file at path to w: a regular file, never through a link.
// It answers how many bytes went, and CodeFileChanged when the file's size
// moved while it was read.
func Send(ctx context.Context, path string, w io.Writer) (int64, error) {
	n, err := send(ctx, path, w)
	var se sourceError
	if errors.As(err, &se) {
		return n, se.err
	}
	return n, fileErr(err)
}

func send(ctx context.Context, path string, w io.Writer) (int64, error) {
	p, err := cleanPath(path)
	if err != nil {
		return 0, err
	}
	f, fi, err := openRegular(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	size := fi.size
	n, err := io.Copy(sinkWriter{w}, io.LimitReader(ctxReader{ctx, f}, size+1))
	if err != nil {
		return n, err
	}
	if n != size {
		return n, Refuse(protocol.CodeFileChanged, "The file changed while it was sent.")
	}
	if after, err := f.Stat(); err != nil || after.Size() != size {
		return n, Refuse(protocol.CodeFileChanged, "The file changed while it was sent.")
	}
	return n, nil
}

// sinkWriter marks what fails writing to w as w's, not the file's.
type sinkWriter struct{ w io.Writer }

func (s sinkWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		err = sourceError{err}
	}
	return n, err
}
