//go:build windows

package commands

import (
	"errors"
	"os"
)

func removeFile(root *os.Root, at string) error {
	return root.Remove(at)
}

func removeEmptyDir(root *os.Root, at string) error {
	if info, err := root.Lstat(at); err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("no longer a folder")
	}
	return root.Remove(at)
}
