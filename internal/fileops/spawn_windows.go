package fileops

import (
	"os"

	"bridge/internal/terminal"
)

// helperEnv: nil has Windows build the signed-in person's own environment
// from their token, or gives SYSTEM the service's.
func helperEnv(*terminal.Account) []string { return nil }

func helperDir(a *terminal.Account) string {
	if a.Home != "" {
		return a.Home
	}
	return os.Getenv("SystemRoot")
}

// stop ends the helper: Windows can't ask it to. Its temporary file is
// marked to be deleted until it is placed, so Windows takes it away.
func stop(p *os.Process) {
	if p != nil {
		_ = p.Kill()
	}
}
