package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"bridge/internal/safefs"
)

// openReal opens path and answers where it really is: every link, junction and
// mount point resolved, read from what was opened rather than worked out from
// the name.
func openReal(path string) (*os.File, string, error) {
	d, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	real, err := safefs.FinalPath(d)
	if err != nil {
		d.Close()
		return nil, "", fmt.Errorf("where %s leads can't be told: %w", path, err)
	}
	return d, real, nil
}

// RealPath is where path really is (see openReal); an error when it can't be told.
func RealPath(path string) (string, error) {
	d, real, err := openReal(path)
	if err != nil {
		return "", err
	}
	d.Close()
	return real, nil
}

// realOf is RealPath, or where the path's links lead by name when it can't
// be opened (a folder of the bridge's own that only an administrator reads).
func realOf(path string) (string, error) {
	real, err := RealPath(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return real, err
	}
	if real, lerr := filepath.EvalSymlinks(path); lerr == nil {
		return real, nil
	}
	return "", err
}

// realOrMissing is realOf, or for a path not made yet (or out of this
// process's reach), the real path of the nearest folder above it that it
// reaches, with the rest joined on.
func realOrMissing(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var rest []string
	for p := abs; ; {
		real, err := realOf(p)
		if err == nil {
			return filepath.Join(append([]string{real}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
}

// chain is the identity of path's every folder above it, nearest first.
func chain(real string) []os.FileInfo {
	var out []os.FileInfo
	for p := filepath.Dir(real); ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil {
			out = append(out, info)
		}
		if filepath.Dir(p) == p {
			return out
		}
	}
}

func among(info os.FileInfo, infos []os.FileInfo) bool {
	for _, it := range infos {
		if os.SameFile(info, it) {
			return true
		}
	}
	return false
}

// apartFromOwn is nil when the folder at real (info) neither is, holds, nor
// lies inside a folder of the bridge's own: its install, state and log
// folders. Compared by what each folder is on the disk, so one reached through
// a junction or a link counts as itself.
func (c Config) apartFromOwn(real string, info os.FileInfo) error {
	above := chain(real)
	for _, own := range []string{InstallDir(), Dir(), c.LogDir()} {
		ownInfo, err := os.Stat(own)
		if err != nil {
			// One this process can't reach holds nothing it reads; compared by
			// name, as one not made yet.
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("the bridge's own folder %s can't be checked: %w", own, err)
			}
			ownReal, err := realOrMissing(own)
			if err != nil {
				return fmt.Errorf("the bridge's own folder %s can't be checked: %w", own, err)
			}
			if within(real, ownReal) || within(ownReal, real) {
				return fmt.Errorf("%s holds the bridge's own files (%s): choose a folder apart from them", real, own)
			}
			continue
		}
		ownReal, err := realOf(own)
		if err != nil {
			return fmt.Errorf("the bridge's own folder %s can't be checked: %w", own, err)
		}
		if os.SameFile(info, ownInfo) || among(info, chain(ownReal)) || among(ownInfo, above) ||
			within(real, ownReal) || within(ownReal, real) {
			return fmt.Errorf("%s holds the bridge's own files (%s): choose a folder apart from them", real, own)
		}
	}
	return nil
}

// OpenRoot opens the synced folder f for what is done in it: every read,
// listing, move and delete inside it goes through the root it answers, which
// refuses a path that leads out of it by "..", a link or a junction. It
// refuses the folder itself when its path no longer leads where it led when
// it was added (a folder above it replaced by a link), or when it is, holds
// or lies inside the bridge's own folders.
func (c Config) OpenRoot(f Folder) (*os.Root, error) {
	d, real, err := openReal(f.Path)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	info, err := d.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s isn't a folder", f.Path)
	}
	if f.Real != "" && fold(filepath.Clean(real)) != fold(filepath.Clean(f.Real)) {
		return nil, fmt.Errorf("%s now leads to %s, not to the folder that was added (%s)", f.Path, real, f.Real)
	}
	if err := c.apartFromOwn(real, info); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, err
	}
	if rinfo, err := root.Stat("."); err != nil || !os.SameFile(rinfo, info) {
		root.Close()
		return nil, fmt.Errorf("%s changed while it was opened", f.Path)
	}
	return root, nil
}

// WithRealPaths records where each folder really is, for folders added before
// the bridge kept it; changed is false when none lacked it.
func (c Config) WithRealPaths() (Config, bool) {
	changed := false
	folders := append([]Folder{}, c.Folders...)
	for i := range folders {
		if folders[i].Real != "" {
			continue
		}
		if real, err := RealPath(folders[i].Path); err == nil {
			folders[i].Real = real
			changed = true
		}
	}
	if changed {
		c.Folders = folders
	}
	return c, changed
}
