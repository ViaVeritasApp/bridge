//go:build !windows && !linux && !darwin

package remotefiles

import "golang.org/x/sys/unix"

const (
	passFlag   = unix.O_RDONLY
	searchFlag = unix.O_RDONLY
)

func openDirFast(string) (int, bool) { return -1, false }
