package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"bridge/internal/pair"
)

func parseInstall(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	root := &cobra.Command{Use: "bridge"}
	root.PersistentFlags().String("config", "", "")
	cmd := newInstallCmd()
	root.AddCommand(cmd)
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags(%v) = %v", args, err)
	}
	return cmd
}

func exitCodeOf(err error) int {
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	if err != nil {
		return exitFailed
	}
	return 0
}

func TestPairFlags(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		wantCode string
		wantAPI  string
		wantExit int
	}{
		{nil, "", "", 0},
		{[]string{"--force"}, "", "", 0},
		{[]string{"--pair", "ABCD1234"}, "ABCD1234", "", 0},
		{[]string{"--pair", " ABCD1234 ", "--api-url", "https://api-dev.viaveritas.app"}, "ABCD1234", "https://api-dev.viaveritas.app", 0},
		{[]string{"--api-url", "https://api-dev.viaveritas.app"}, "", "", exitUsage},
		{[]string{"--pair", ""}, "", "", exitUsage},
		{[]string{"--pair", "abcd1234"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD0234"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD12345"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD1234", "--migrate-from", "/srv/bridge"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD1234", "--config", "/tmp/config.json"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD1234", "--api-url", "api.viaveritas.app"}, "", "", exitUsage},
		{[]string{"--pair", "ABCD1234", "--api-url", "ftp://api.viaveritas.app"}, "", "", exitUsage},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) {
			code, api, err := pairFlags(parseInstall(t, tc.args...))
			if got := exitCodeOf(err); got != tc.wantExit {
				t.Fatalf("exit = %d (%v), want %d", got, err, tc.wantExit)
			}
			if code != tc.wantCode || api != tc.wantAPI {
				t.Errorf("pairFlags = %q, %q; want %q, %q", code, api, tc.wantCode, tc.wantAPI)
			}
		})
	}
}

func TestInstallFlagErrorsAreUsage(t *testing.T) {
	root := &cobra.Command{Use: "bridge"}
	cmd := newInstallCmd()
	root.AddCommand(cmd)
	err := cmd.ParseFlags([]string{"--pair"})
	if err == nil {
		t.Fatal("ParseFlags(--pair) = nil, want an error")
	}
	if got := exitCodeOf(cmd.FlagErrorFunc()(cmd, err)); got != exitUsage {
		t.Errorf("exit = %d, want %d", got, exitUsage)
	}
}

func TestClaimExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"code refused", pair.ErrCodeInvalid, exitCodeRefused},
		{"code refused, wrapped", fmt.Errorf("claim: %w", pair.ErrCodeInvalid), exitCodeRefused},
		{"quota full", &pair.RefusedError{Status: 403, MessageCode: pair.MessageQuotaFull}, exitQuotaFull},
		{"other refusal", &pair.RefusedError{Status: 500, MessageCode: "general.internal"}, exitFailed},
		{"throttled", pair.ErrTooManyAttempts, exitFailed},
		{"unreachable", errors.New("claim request failed: dial tcp: connection refused"), exitFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := claimExitCode(tc.err); got != tc.want {
				t.Errorf("claimExitCode(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestPairedIn(t *testing.T) {
	write := func(t *testing.T, body string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	t.Run("no config", func(t *testing.T) {
		if id, err := pairedIn(t.TempDir()); id != "" || err != nil {
			t.Errorf("pairedIn = %q, %v; want unpaired", id, err)
		}
	})
	t.Run("installed, not paired", func(t *testing.T) {
		if id, err := pairedIn(write(t, `{"api_base_url":"https://api.viaveritas.app","bridge_port":6600}`)); id != "" || err != nil {
			t.Errorf("pairedIn = %q, %v; want unpaired", id, err)
		}
	})
	t.Run("paired", func(t *testing.T) {
		if id, err := pairedIn(write(t, `{"api_base_url":"https://api.viaveritas.app","bridge_id":"b1"}`)); id != "b1" || err != nil {
			t.Errorf("pairedIn = %q, %v; want b1", id, err)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		if _, err := pairedIn(write(t, `{"bridge_id":`)); err == nil {
			t.Error("pairedIn = nil error, want one for a broken config")
		}
	})
}
