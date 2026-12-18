//go:build !windows

package remotefiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openDirPath opens the folder at path (absolute and cleaned), each part
// reached from the folder above it and never through a link: a link anywhere
// on the way is CodeFileSymlink. A folder that is missing is made (0755) when
// create says so.
func openDirPath(path string, create bool) (*dirHandle, error) {
	if !create {
		if fd, ok := openDirFast(path); ok {
			return newDirHandle(fd, path)
		}
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	at := "/"
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		last := i == len(parts)-1
		next, err := openDirAt(fd, at, part, last)
		if create && errors.Is(err, fs.ErrNotExist) {
			if merr := unix.Mkdirat(fd, part, 0o755); merr != nil && !errors.Is(merr, unix.EEXIST) {
				unix.Close(fd)
				return nil, &os.PathError{Op: "mkdir", Path: filepath.Join(at, part), Err: merr}
			}
			next, err = openDirAt(fd, at, part, last)
		}
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd, at = next, filepath.Join(at, part)
	}
	return newDirHandle(fd, path)
}

// openDirAt opens the folder name in the folder fd (at its path at), never
// through a link. The last folder is opened to be read when this account may;
// the ones on the way only to be passed through where the system allows it,
// so a folder this account may enter but not list doesn't stop it.
func openDirAt(fd int, at, name string, last bool) (int, error) {
	flags := unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	how := passFlag
	if last {
		how = unix.O_RDONLY
	}
	next, err := unix.Openat(fd, name, flags|how, 0)
	if errors.Is(err, unix.EACCES) && searchFlag != how {
		next, err = unix.Openat(fd, name, flags|searchFlag, 0)
	}
	if err == nil {
		return next, nil
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EMLINK) {
		var st unix.Stat_t
		if unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
			switch uint32(st.Mode) & unix.S_IFMT {
			case unix.S_IFLNK:
				return -1, linkRefusal(last)
			case unix.S_IFDIR:
			default:
				if last {
					return -1, errNotFolder
				}
			}
		}
	}
	return -1, &os.PathError{Op: "open", Path: filepath.Join(at, name), Err: err}
}

func newDirHandle(fd int, path string) (*dirHandle, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return &dirHandle{fd: fd, path: path, dev: uint64(st.Dev), uid: int(st.Uid)}, nil
}

// openDir opens the folder name in d, never through a link.
func (d *dirHandle) openDir(name string) (*dirHandle, error) {
	fd, err := openDirAt(d.fd, d.path, name, true)
	if err != nil {
		return nil, err
	}
	return newDirHandle(fd, filepath.Join(d.path, name))
}

// entries is the folder opened again to list it; the caller closes it.
func (d *dirHandle) entries() (*os.File, error) {
	fd, err := unix.FcntlInt(uintptr(d.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: d.path, Err: err}
	}
	return os.NewFile(uintptr(fd), d.path), nil
}

// entryInfo is what an entry of d is, as the system reports it now.
func (d *dirHandle) entryInfo(e fs.DirEntry) (*finfo, error) { return d.lstat(e.Name()) }

func (d *dirHandle) self() (*finfo, error) {
	var st unix.Stat_t
	if err := unix.Fstat(d.fd, &st); err != nil {
		return nil, &os.PathError{Op: "stat", Path: d.path, Err: err}
	}
	return fromStat(&st), nil
}

func (d *dirHandle) readlink(name string) (string, error) {
	for size := 256; size <= 1<<16; size *= 4 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(d.fd, name, buf)
		if err != nil {
			return "", &os.PathError{Op: "readlink", Path: filepath.Join(d.path, name), Err: err}
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
	return "", &os.PathError{Op: "readlink", Path: filepath.Join(d.path, name), Err: unix.ENAMETOOLONG}
}

// keepTemp: a temporary file needs nothing before it is placed.
func (d *dirHandle) keepTemp(*os.File) error { return nil }
