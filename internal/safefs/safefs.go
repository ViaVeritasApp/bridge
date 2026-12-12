// Package safefs opens, locks and secures the bridge's own files and folders:
// its logs, its settings and the folder its service runs from. Nothing here
// follows a link to somewhere else, and nothing trusts a file or a folder that
// someone other than an administrator (or the account running the bridge) owns.
package safefs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// RefusedError is a file or folder the bridge won't use: a link, something
// other than a file, or someone else's.
type RefusedError struct {
	Path   string
	Reason string
}

func (e *RefusedError) Error() string { return fmt.Sprintf("%s %s", e.Path, e.Reason) }

func refused(path, reason string) error { return &RefusedError{Path: path, Reason: reason} }

// OpenAppend opens path to add to its end, creating it with mode when it isn't
// there. It refuses a link, anything that isn't a plain file, and a file that
// another account owns; the file it opens is the one it checked.
func OpenAppend(path string, mode os.FileMode) (*os.File, error) {
	before, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND|openFlags, mode)
		if err != nil {
			return nil, err
		}
		_ = f.Chmod(mode)
		return f, nil
	case err != nil:
		return nil, err
	case !before.Mode().IsRegular():
		return nil, refused(path, "isn't a plain file")
	case !ownedByUs(before):
		return nil, refused(path, "belongs to another account")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|openFlags, 0)
	if err != nil {
		return nil, err
	}
	if err := same(f, before); err != nil {
		f.Close()
		return nil, err
	}
	_ = f.Chmod(mode)
	return f, nil
}

// OpenRead opens a plain file to read it, refusing a link or anything else
// (a pipe, a device), and answers what it opened.
func OpenRead(path string) (*os.File, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, refused(path, "isn't a plain file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := same(f, before); err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, before, nil
}

func same(f *os.File, before os.FileInfo) error {
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return refused(f.Name(), "changed while it was opened")
	}
	return nil
}

// Lock holds an exclusive lock on the file at path (made when missing) until
// the function it answers is called, across processes.
func Lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|openFlags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, nil
}

// ancestors is dir and every folder above it, dir first.
func ancestors(dir string) []string {
	var out []string
	for p := filepath.Clean(dir); ; {
		out = append(out, p)
		parent := filepath.Dir(p)
		if parent == p {
			return out
		}
		p = parent
	}
}
