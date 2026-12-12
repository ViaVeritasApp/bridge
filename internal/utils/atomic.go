package utils

import (
	"io/fs"
	"os"
	"path/filepath"

	"bridge/internal/safefs"
)

// AtomicWrite writes data to a new temp file of a random name in path's
// directory, chmods it to mode, then atomically renames it over path — so a
// crash mid-write never leaves a half-written file. A file only its owner may
// read (0600) is kept to administrators on Windows too, before data is
// written. The caller must create the directory first.
func AtomicWrite(path string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds
	if mode.Perm()&0o077 == 0 {
		if err := safefs.Restrict(tmp); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
