package terminal

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// fullDiskPane is the Full Disk Access list in System Settings (Privacy &
// Security), the only place macOS lets a person give a program that access: no
// program can ask for it with a question of its own.
const fullDiskPane = "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles"

// OpenFullDiskAccess opens that list for the person signed in at the Mac, and a
// Finder window with the bridge's program chosen in it, to drag into the list:
// the list's + button opens a file chooser that hides /opt.
func OpenFullDiskAccess() error {
	uid := consoleUID()
	name, err := consoleUser()
	if uid == "" || err != nil {
		return ErrNobody
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	open := func(args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "launchctl", append([]string{"asuser", uid, "sudo", "-u", name, "open"}, args...)...).Run()
	}
	if err := open("-R", exe); err != nil {
		return err
	}
	return open(fullDiskPane)
}
