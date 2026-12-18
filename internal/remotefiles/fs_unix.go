//go:build !windows

package remotefiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"bridge/internal/protocol"
)

// dirHandle is a folder held open: every name in it is reached through the
// handle, so the folder can't be swapped for another while a write is on.
type dirHandle struct {
	fd   int
	path string
	dev  uint64
	uid  int
}

func (d *dirHandle) close() { unix.Close(d.fd) }

func (d *dirHandle) sync() { _ = unix.Fsync(d.fd) }

func fromStat(st *unix.Stat_t) *finfo {
	m := fs.FileMode(st.Mode & 0o777)
	switch uint32(st.Mode) & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		m |= fs.ModeDir
	case unix.S_IFLNK:
		m |= fs.ModeSymlink
	default:
		m |= fs.ModeIrregular
	}
	if st.Mode&unix.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if st.Mode&unix.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if st.Mode&unix.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return &finfo{
		mode:  m,
		size:  st.Size,
		nlink: uint64(st.Nlink),
		dev:   uint64(st.Dev),
		ino:   uint64(st.Ino),
		uid:   int(st.Uid),
		gid:   int(st.Gid),
		mtime: time.Unix(st.Mtim.Unix()),
	}
}

func (d *dirHandle) lstat(name string) (*finfo, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, &os.PathError{Op: "stat", Path: filepath.Join(d.path, name), Err: err}
	}
	return fromStat(&st), nil
}

// open opens name in the folder, never through a link, and checks it is the
// file want describes.
func (d *dirHandle) open(name string, flags int, want *finfo) (*os.File, error) {
	path := filepath.Join(d.path, name)
	fd, err := unix.Openat(d.fd, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if got := fromStat(&st); !got.mode.IsRegular() || got.dev != want.dev || got.ino != want.ino {
		unix.Close(fd)
		return nil, Refuse(protocol.CodeFileChanged, "The file changed while it was opened.")
	}
	return os.NewFile(uintptr(fd), path), nil
}

func (d *dirHandle) openRead(name string, want *finfo) (*os.File, error) {
	return d.open(name, unix.O_RDONLY, want)
}

func (d *dirHandle) openWrite(name string, want *finfo) (*os.File, error) {
	return d.open(name, unix.O_WRONLY, want)
}

func (d *dirHandle) createTemp(name string) (*os.File, string, error) {
	for range 8 {
		tmp := tempName(name)
		fd, err := unix.Openat(d.fd, tmp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", &os.PathError{Op: "create", Path: filepath.Join(d.path, tmp), Err: err}
		}
		return os.NewFile(uintptr(fd), filepath.Join(d.path, tmp)), tmp, nil
	}
	return nil, "", Refuse(protocol.CodeFileDenied, "A temporary file couldn't be made beside the file.")
}

func (d *dirHandle) remove(name string) { _ = unix.Unlinkat(d.fd, name, 0) }

// placeNew gives tmp the name, refusing when a file took the name meanwhile.
func (d *dirHandle) placeNew(tmp, name string) error {
	err := unix.Linkat(d.fd, tmp, d.fd, name, 0)
	switch {
	case err == nil:
		d.remove(tmp)
		return nil
	case errors.Is(err, unix.EEXIST):
		return Refuse(protocol.CodeFileExists, "A file is already at the path: give its SHA-256 to replace it.")
	}
	// A disk with no hard links (FAT, some network shares).
	var st unix.Stat_t
	if unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
		return Refuse(protocol.CodeFileExists, "A file is already at the path: give its SHA-256 to replace it.")
	}
	return d.rename(tmp, name)
}

func (d *dirHandle) replace(tmp, name string, _ *finfo) error { return d.rename(tmp, name) }

func (d *dirHandle) rename(tmp, name string) error {
	err := unix.Renameat(d.fd, tmp, d.fd, name)
	if errors.Is(err, unix.EBUSY) {
		return errBusy
	}
	if err != nil {
		return &os.PathError{Op: "rename", Path: filepath.Join(d.path, name), Err: err}
	}
	return nil
}

// keepOwner gives tmp the owner and group of the file it replaces, false
// when this account may not.
func (d *dirHandle) keepOwner(tmp *os.File, _ string, old *finfo) bool {
	var st unix.Stat_t
	if err := unix.Fstat(int(tmp.Fd()), &st); err != nil {
		return false
	}
	if int(st.Uid) == old.uid && int(st.Gid) == old.gid {
		return true
	}
	return tmp.Chown(old.uid, old.gid) == nil
}

func systemRoots() []string { return []string{"/"} }

func (d *dirHandle) mkdir(name string) error {
	if err := unix.Mkdirat(d.fd, name, 0o755); err != nil {
		return &os.PathError{Op: "mkdir", Path: filepath.Join(d.path, name), Err: err}
	}
	return nil
}

// removeEntry deletes a file, a link as itself, or an empty folder.
func (d *dirHandle) removeEntry(name string) error {
	fi, err := d.lstat(name)
	if err != nil {
		return err
	}
	flags := 0
	if fi.mode.IsDir() {
		flags = unix.AT_REMOVEDIR
	}
	err = unix.Unlinkat(d.fd, name, flags)
	switch {
	case err == nil:
		return nil
	case flags != 0 && (errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST)):
		return errNotEmpty
	}
	return &os.PathError{Op: "remove", Path: filepath.Join(d.path, name), Err: err}
}

// moveEntry renames, never over what is there: where the system can't
// promise that, the name was checked free just before.
func moveEntry(from *dirHandle, fromName string, to *dirHandle, toName string) error {
	err := renameNoReplace(from.fd, fromName, to.fd, toName)
	if errors.Is(err, errNoReplaceUnsupported) {
		err = unix.Renameat(from.fd, fromName, to.fd, toName)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTEMPTY):
		return errTaken
	case errors.Is(err, unix.EXDEV):
		return errCrossDevice
	}
	return &os.PathError{Op: "rename", Path: filepath.Join(to.path, toName), Err: err}
}

var errNoReplaceUnsupported = errors.New("the disk can't refuse to rename over a file")
