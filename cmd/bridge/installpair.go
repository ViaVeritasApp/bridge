package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"bridge/internal/config"
	"bridge/internal/pair"
)

// Exit codes of `install --pair`, which the one-line install script passes on
// to whoever ran it.
const (
	exitFailed        = 1
	exitUsage         = 2
	exitPairedAlready = 3
	exitCodeRefused   = 5
	exitQuotaFull     = 8
)

// exitError ends the program with code, where any other error ends it with 1.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func usageError(format string, a ...any) error {
	return &exitError{exitUsage, fmt.Errorf(format, a...)}
}

// pairingCodeFormat is a code as the API makes it (BRIDGE_PAIRING_CODE in the
// API's install-bridge.dto.ts).
var pairingCodeFormat = regexp.MustCompile(`^[A-Z1-9]{8}$`)

func newInstallCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install the bridge in " + config.InstallDir() + " and run it as a system service",
		RunE:  runInstall,
	}
	cmd.Flags().Bool("force", false, "replace an installed bridge even when it is newer")
	cmd.Flags().String("migrate-from", "", "bring in the pairing and synced folders of a bridge set up in this folder; its remote features, run_as, log sources and notices start from their defaults")
	cmd.Flags().String("pair", "", "then claim this pairing code, unless the installed bridge is paired already (exit 3)")
	cmd.Flags().String("api-url", "", "with --pair: API base URL (default "+config.Defaults().APIBaseURL+")")
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &exitError{exitUsage, err} })
	return cmd
}

// pairFlags is the code `install --pair` claims ("" without --pair) and the
// API it claims it with.
func pairFlags(cmd *cobra.Command) (code, apiURL string, err error) {
	f := cmd.Flags()
	code, _ = f.GetString("pair")
	apiURL, _ = f.GetString("api-url")
	if !f.Changed("pair") {
		if f.Changed("api-url") {
			return "", "", usageError("--api-url goes with --pair")
		}
		return "", "", nil
	}
	code = strings.TrimSpace(code)
	if !pairingCodeFormat.MatchString(code) {
		return "", "", usageError("--pair %q isn't a pairing code: ViaVeritas shows one of 8 capital letters and digits", code)
	}
	if from, _ := f.GetString("migrate-from"); from != "" {
		return "", "", usageError("--pair and --migrate-from don't go together: --migrate-from brings in a pairing already")
	}
	if f.Changed("config") {
		return "", "", usageError("--pair saves the pairing in %s, which the service reads: leave out --config",
			filepath.Join(config.InstallDir(), "config.json"))
	}
	if apiURL = strings.TrimSpace(apiURL); apiURL != "" {
		u, perr := url.Parse(apiURL)
		if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "", "", usageError("--api-url %q isn't an http(s) address", apiURL)
		}
	}
	return code, apiURL, nil
}

// pairedIn is the bridge id in dir's config.json, "" when it holds none.
func pairedIn(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var c config.Config
	if err := json.Unmarshal(b, &c); err != nil {
		return "", fmt.Errorf("%s can't be read: %w", filepath.Join(dir, "config.json"), err)
	}
	return c.BridgeID, nil
}

// claimExitCode is the exit code for a claim that failed with err.
func claimExitCode(err error) int {
	var refused *pair.RefusedError
	switch {
	case errors.Is(err, pair.ErrCodeInvalid):
		return exitCodeRefused
	case errors.As(err, &refused) && refused.MessageCode == pair.MessageQuotaFull:
		return exitQuotaFull
	}
	return exitFailed
}

// installedCommand is how to run the installed program with args, as root or
// an administrator.
func installedCommand(args string) string {
	if runtime.GOOS == "windows" {
		return config.InstalledBinary() + " " + args + ", from a prompt run as administrator"
	}
	return "sudo " + config.InstalledBinary() + " " + args
}

// pairInstalled claims code for the bridge just installed and says it is
// running.
func pairInstalled(apiURL, code string) error {
	claimed, err := claimAndSave(apiURL, code)
	if err != nil {
		exit := claimExitCode(err)
		switch exit {
		case exitCodeRefused:
			err = errors.New("this pairing code is wrong, expired or used already")
		case exitQuotaFull:
			err = errors.New("the organization has as many bridges as its plan allows")
		}
		return &exitError{exit, fmt.Errorf("%w. The bridge is installed and waits to be paired: once it can be, "+
			"get a new code in ViaVeritas (Bridges, Pair a bridge) and run %s", err, installedCommand("pair <code>"))}
	}
	name := claimed.name
	if name == "" {
		name = claimed.cfg.BridgeID
	}
	if !waitForRunning(10 * time.Second) {
		return fmt.Errorf("paired as %s, but its service isn't running: see `%s` and start it with %s",
			name, installedCommand("logs"), installedCommand("restart"))
	}
	fmt.Printf("Paired as %s and running: it shows in ViaVeritas's Bridges now.\n", name)
	return nil
}

// waitForRunning reports whether the service runs, giving a service manager
// that starts it in the background up to d.
func waitForRunning(d time.Duration) bool {
	for end := time.Now().Add(d); ; time.Sleep(500 * time.Millisecond) {
		if serviceState() == "running" {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}
