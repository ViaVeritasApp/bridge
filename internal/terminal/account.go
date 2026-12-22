// Package terminal runs what ViaVeritas opens on this computer from its
// portal: a terminal (a shell in a pseudo-terminal: PTY on Unix, ConPTY on
// Windows) and a command, its output streamed back with its exit code. Both
// run as the account the bridge itself runs as: root or SYSTEM when it was
// installed as the administrator, else the account that runs it. Nobody has
// to be signed in at the computer.
package terminal

import (
	"errors"
	"syscall"

	"bridge/internal/config"
	"bridge/internal/platform"
)

// ErrNobody: what needs a person at the screen (System Settings opened for
// them) finds nobody signed in.
var ErrNobody = errors.New("nobody is signed in at this computer")

// RunsAs says whether sessions run as the computer's administrator (the
// bridge runs as root, or with administrator rights on Windows) or as an
// ordinary account.
func RunsAs() config.RunAs {
	if platform.Current().IsAdmin() {
		return config.RunAsSystem
	}
	return config.RunAsUser
}

// Account is who a terminal or a command runs as.
type Account struct {
	Name  string
	Home  string
	Shell string
	// System: the computer's administrator (root, or an account with
	// administrator rights on Windows).
	System bool

	UID, GID uint32
	Groups   []uint32
}

// Label names the account to ViaVeritas and in the log.
func (a *Account) Label() string { return a.Name }

// ProcAttr starts a program of the bridge's own (its file helper) as the
// account, leading a process group of its own on Unix so ending it ends all of it.
func (a *Account) ProcAttr() *syscall.SysProcAttr { return a.sysProcAttr(true) }
