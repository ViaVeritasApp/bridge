package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/safefs"
)

// A command run from the folder of a bridge whose service runs the program
// there says that it reads the installation's settings, and how to bring them in.
func TestCommandsWarnOfAServiceRunningBesideItsProgram(t *testing.T) {
	config.SetInstallDir(t.TempDir())
	t.Cleanup(func() { config.SetInstallDir("") })
	beside := filepath.Join(config.ExeDir(), "config.json")
	if err := os.WriteFile(beside, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(beside) })
	if !safefs.Trusted(config.ExeDir()) {
		t.Skip("the test program's folder isn't one a bridge's state could be kept in")
	}

	var mu sync.Mutex
	var lines []string
	logx.SetSink(func(s string) { mu.Lock(); lines = append(lines, s); mu.Unlock() })
	t.Cleanup(func() { logx.SetSink(nil) })
	said := func(cmd *cobra.Command) bool {
		mu.Lock()
		lines = nil
		mu.Unlock()
		warnLegacyState(cmd)
		mu.Lock()
		defer mu.Unlock()
		return len(lines) == 1 && strings.Contains(lines[0], "install --migrate-from") && strings.Contains(lines[0], config.ExeDir())
	}

	if !said(&cobra.Command{Use: "status"}) {
		t.Errorf("status: no warning, got %q", lines)
	}
	install := &cobra.Command{Use: "install"}
	install.Flags().String("migrate-from", "", "")
	if !said(install) {
		t.Errorf("install without --migrate-from: no warning")
	}
	_ = install.Flags().Set("migrate-from", config.ExeDir())
	if said(install) || said(&cobra.Command{Use: "version"}) {
		t.Errorf("warned where it doesn't apply: %q", lines)
	}
}
