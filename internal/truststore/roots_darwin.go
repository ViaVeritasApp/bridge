package truststore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"bridge/internal/logx"
)

const fallback = true

const (
	// trustFor is how long what was read is used before it is read again: a
	// root the administrator stops trusting stops counting within it. Recent
	// macOS keeps no file of the administrator's trust settings to watch for
	// a change: only the security tool reads them.
	trustFor = time.Minute
	// securityTimeout bounds each run of the security tool.
	securityTimeout = 5 * time.Second
	securityTool    = "/usr/bin/security"
	systemKeychain  = "/Library/Keychains/System.keychain"
)

var cached struct {
	mu    sync.Mutex
	trust trust
	at    time.Time
}

// computerTrust is what the administrator's trust settings say: the
// certificates of the System keychain they trust as roots for SSL, and the
// certificates they deny, read again after trustFor. A request waits for it
// at most as long as the security tool takes, within securityTimeout per run.
func computerTrust() trust {
	cached.mu.Lock()
	defer cached.mu.Unlock()
	if !cached.at.IsZero() && time.Since(cached.at) < trustFor {
		return cached.trust
	}
	t, err := readTrust()
	if err != nil {
		logx.Warn("proxy", "the roots this Mac's administrator trusts couldn't be read: %v", err)
	}
	cached.trust, cached.at = t, time.Now()
	return t
}

func readTrust() (trust, error) {
	dir, err := os.MkdirTemp("", "bridge-trust-")
	if err != nil {
		return trust{}, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "admin.plist")
	if err := security("trust-settings-export", "-d", file); err != nil {
		// Without any setting of the administrator's the tool writes nothing.
		if _, statErr := os.Stat(file); errors.Is(statErr, os.ErrNotExist) {
			return trust{}, nil
		}
		return trust{}, err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return trust{}, err
	}
	trusted, denied, err := readTrustSettings(data)
	if err != nil {
		return trust{}, err
	}
	t := trust{denied: denied}
	if len(trusted) == 0 {
		return t, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), securityTimeout)
	defer cancel()
	pems, err := exec.CommandContext(ctx, securityTool, "find-certificate", "-a", "-p", systemKeychain).Output()
	if err != nil {
		return t, errors.New("the System keychain's certificates couldn't be listed: " + err.Error())
	}
	t.roots = pool(pems, trusted)
	return t, nil
}

func security(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), securityTimeout)
	defer cancel()
	if err := exec.CommandContext(ctx, securityTool, args...).Run(); err != nil {
		return errors.New("security " + args[0] + ": " + err.Error())
	}
	return nil
}
