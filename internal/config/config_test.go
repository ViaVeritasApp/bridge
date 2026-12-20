package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"bridge/internal/safefs"
)

// An upgrade replaces the binary and keeps config.json: the version is the build's.
func TestLoadReportsTheRunningBuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	SetPath(path)
	t.Cleanup(func() { SetPath("") })
	if err := os.WriteFile(path, []byte(`{"version":"v0.0.1","data_root":"/srv/files"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	before := DefaultVersion
	DefaultVersion = "v0.2.0"
	t.Cleanup(func() { DefaultVersion = before })

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != "v0.2.0" {
		t.Errorf("version %q, want the running build's v0.2.0", cfg.Version)
	}
	// A bridge from before folders: its one folder becomes the first.
	if len(cfg.Folders) != 1 || cfg.Folders[0].Path != "/srv/files" || cfg.Folders[0].Name != "files" {
		t.Errorf("data root not carried into folders: %+v", cfg.Folders)
	}
}

// Whichever copy of the program runs, the installation's state is the bridge's.
// Only a service still running from the folder it was set up in, before
// installs copied themselves, reads the state beside it, and only while no
// other account could have changed it.
func TestStateLivesInTheInstallation(t *testing.T) {
	install := t.TempDir()
	SetInstallDir(install)
	t.Cleanup(func() { SetInstallDir("") })

	if Dir() != install {
		t.Fatalf("fresh: state in %q, want the installation %q", Dir(), install)
	}

	beside := filepath.Join(ExeDir(), "config.json")
	if err := os.WriteFile(beside, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(beside) })
	if Dir() != install {
		t.Errorf("a copy run from elsewhere: state in %q, want the installation %q", Dir(), install)
	}
	if safefs.Trusted(ExeDir()) && LegacyState() != ExeDir() {
		t.Errorf("a bridge set up beside its program isn't told: %q", LegacyState())
	}

	serviceProcess = true
	t.Cleanup(func() { serviceProcess = false })
	if safefs.Trusted(ExeDir()) && Dir() != ExeDir() {
		t.Errorf("a service set up beside its program: state in %q, want %q", Dir(), ExeDir())
	}
	if err := os.Chmod(beside, 0o666); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && (Dir() != install || LegacyState() != "") {
		t.Errorf("settings others could change were taken: state in %q", Dir())
	}
	serviceProcess = false

	if got := (Config{}).LogDir(); got != filepath.Join(install, "logs") {
		t.Errorf("logs in %q", got)
	}
}

func TestGatewayURL(t *testing.T) {
	for raw, want := range map[string]string{
		"wss://bridges-dev.viaveritas.app":       "wss://bridges-dev.viaveritas.app",
		" wss://bridges.viaveritas.app/ ":        "wss://bridges.viaveritas.app",
		"ws://localhost:8080":                    "ws://localhost:8080",
		"https://bridges.viaveritas.app":         "",
		"wss://":                                 "",
		"wss://user:pass@bridges.viaveritas.app": "",
		"wss://bridges.viaveritas.app/?a=b":      "",
		"":                                       "",
	} {
		got, ok := CleanGatewayURL(raw)
		if got != want || ok != (want != "") {
			t.Errorf("CleanGatewayURL(%q) = %q, %v", raw, got, ok)
		}
	}
	if got := GatewayHTTPS("wss://bridges-dev.viaveritas.app"); got != "https://bridges-dev.viaveritas.app" {
		t.Errorf("https form %q", got)
	}
	if got := GatewayHTTPS("ws://localhost:8080"); got != "http://localhost:8080" {
		t.Errorf("http form %q", got)
	}
	if got := GatewayHTTPS("ftp://x"); got != "" {
		t.Errorf("ftp form %q", got)
	}
}
