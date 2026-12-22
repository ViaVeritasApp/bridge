//go:build darwin || linux

package terminal

import (
	"os"
	"syscall"
	"time"

	pty "github.com/aymanbagabas/go-pty"
)

// prepareTTY keeps every other account from writing into the terminal.
func prepareTTY(pt pty.Pty, _ *Account) {
	_ = os.Chmod(pt.Name(), 0o600)
}

// stopProcess ends a process and what it started (its process group): a
// hangup first, as closing a terminal does, then a kill.
func stopProcess(p *os.Process) {
	if p == nil {
		return
	}
	_ = syscall.Kill(-p.Pid, syscall.SIGHUP)
	go func() {
		time.Sleep(2 * time.Second)
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}()
}
