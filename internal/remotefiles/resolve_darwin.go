package remotefiles

import "golang.org/x/sys/unix"

// passFlag opens a folder on the way; searchFlag (O_SEARCH, macOS 13) one
// this account may enter but not list. An older system refuses it, which
// leaves the error opening it to read.
const (
	passFlag   = unix.O_RDONLY
	searchFlag = 0x40000000 | unix.O_DIRECTORY
)

func openDirFast(string) (int, bool) { return -1, false }
