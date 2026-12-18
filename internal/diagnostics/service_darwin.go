package diagnostics

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"bridge/internal/protocol"
)

func serviceStatus(ctx context.Context, label string) (protocol.ServiceStatus, error) {
	out, err := exec.CommandContext(ctx, "launchctl", "print", "system/"+label).CombinedOutput()
	if ctx.Err() != nil {
		return protocol.ServiceStatus{}, ctx.Err()
	}
	var st protocol.ServiceStatus
	var exit *exec.ExitError
	switch {
	case err == nil || bytes.Contains(out, []byte(launchdNotFound)):
		st = parseLaunchctlPrint(out, label)
	case errors.As(err, &exit) && !strings.HasPrefix(label, "-"):
		listed, lerr := exec.CommandContext(ctx, "launchctl", "list", label).Output()
		if lerr != nil && !errors.As(lerr, &exit) {
			return st, lerr
		}
		st = parseLaunchctlList(listed, label)
	default:
		return st, err
	}

	if disabledOut, err := exec.CommandContext(ctx, "launchctl", "print-disabled", "system").Output(); err == nil {
		if listed, disabled := launchdDisabled(disabledOut, label); listed && disabled {
			st.Installed, st.Enabled = true, false
		}
	}
	// A job that isn't loaded is still installed while its property list is where launchd reads them at start.
	if !st.Installed && !strings.ContainsAny(label, `/\`) {
		for _, dir := range []string{"/Library/LaunchDaemons", "/System/Library/LaunchDaemons"} {
			if _, err := os.Stat(filepath.Join(dir, label+".plist")); err == nil {
				st.Installed = true
				break
			}
		}
	}
	return st, ctx.Err()
}
