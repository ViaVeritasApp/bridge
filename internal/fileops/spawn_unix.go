//go:build darwin || linux

package fileops

import (
	"os"
	"syscall"

	"bridge/internal/terminal"
)

// helperEnv is all the helper is given of an environment: who it is, and
// where the system's programs are.
func helperEnv(a *terminal.Account) []string {
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "en_US.UTF-8"
	}
	return []string{
		"HOME=" + a.Home, "USER=" + a.Name, "LOGNAME=" + a.Name,
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=" + lang,
	}
}

// helperDir: every path it is given is absolute.
func helperDir(*terminal.Account) string { return "/" }

// stop tells the helper and anything it started (its process group) to stop.
func stop(p *os.Process) {
	if p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
	}
}
