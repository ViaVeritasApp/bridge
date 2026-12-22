package terminal

import (
	"os"
	"os/user"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"

	"bridge/internal/platform"
)

// Resolve is the account sessions run as: the bridge's own (SYSTEM for the
// service), so a session gets exactly the rights the bridge has.
func Resolve() (*Account, error) {
	a := &Account{Shell: powershell(), System: platform.Current().IsAdmin()}
	if u, err := user.Current(); err == nil {
		a.Name, a.Home = u.Username, u.HomeDir
	}
	if tu, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && tu.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		a.Name, a.Home = "SYSTEM", os.Getenv("SystemRoot")
	}
	if a.Name == "" {
		a.Name = "the bridge's account"
	}
	if a.Home == "" {
		a.Home = os.Getenv("SystemRoot")
	}
	return a, nil
}

// env: nil gives the command the bridge's own environment.
func (a *Account) env() []string { return nil }

// sysProcAttr: no window of its own.
func (a *Account) sysProcAttr(_ bool) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

func (a *Account) shellArgs() []string { return []string{"-NoLogo"} }

func (a *Account) commandArgs(command string) (string, []string) {
	return a.Shell, []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", command}
}

func powershell() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, `System32\WindowsPowerShell\v1.0\powershell.exe`)
}
