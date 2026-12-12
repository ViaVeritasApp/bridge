//go:build !windows

package commands

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// removeFile unlinks the file at (inside root): never a folder, whatever was
// put in its place since it was checked.
func removeFile(root *os.Root, at string) error {
	return unlinkIn(root, at, 0)
}

// removeEmptyDir removes the folder at (inside root) if it is empty: never a
// file, whatever was put in its place since it was listed.
func removeEmptyDir(root *os.Root, at string) error {
	return unlinkIn(root, at, unix.AT_REMOVEDIR)
}

func unlinkIn(root *os.Root, at string, flags int) error {
	parent, err := root.Open(filepath.Dir(at))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := unix.Unlinkat(int(parent.Fd()), filepath.Base(at), flags); err != nil {
		return &os.PathError{Op: "remove", Path: at, Err: err}
	}
	return nil
}
