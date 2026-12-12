//go:build !windows

package files

import "syscall"

// readFlags opens without waiting: a pipe put where a file was answers at once
// and is refused as no file, rather than holding the request.
const readFlags = syscall.O_NONBLOCK
