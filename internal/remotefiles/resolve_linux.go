package remotefiles

import (
	"errors"

	"golang.org/x/sys/unix"
)

// passFlag opens a folder on the way only to reach what is in it, which takes
// no right to list it; searchFlag is what the last one falls back to.
const (
	passFlag   = unix.O_PATH
	searchFlag = unix.O_PATH
)

// openDirFast opens the folder in one call where the kernel refuses every
// link on the way itself (openat2, Linux 5.6). false sends the caller through
// the folders one by one, which also names what went wrong.
func openDirFast(path string) (int, bool) {
	how := &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, how)
	if errors.Is(err, unix.EACCES) {
		how.Flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
		fd, err = unix.Openat2(unix.AT_FDCWD, path, how)
	}
	return fd, err == nil
}
