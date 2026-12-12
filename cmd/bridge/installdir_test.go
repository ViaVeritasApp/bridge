package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"bridge/internal/config"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.2.0", "v0.1.9", 1},
		{"v0.1.0", "0.1.0", 0},
		{"v0.9.12", "v0.10.0", -1},
		{"0.0.0-dev+abc1234", "v0.1.0", 0},
		{"v0.0.1-3-gabc123-dirty", "v9.0.0", 0},
	}
	for _, c := range cases {
		if got := config.CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// A bridge paired from Downloads keeps its pairing, folders, index and
// certificate once brought in, and nothing of what it let ViaVeritas do.
func TestMigrateStateKeepsOnlyThePairingAndFolders(t *testing.T) {
	from, install, data := t.TempDir(), t.TempDir(), t.TempDir()
	config.SetInstallDir(install)
	t.Cleanup(func() { config.SetInstallDir("") })
	old := map[string]any{
		"api_base_url": "https://api.example.test", "bridge_id": "b1", "organization_id": "o1",
		"client_id": "c1", "client_secret": "s1", "signing_key": "k1", "bridge_port": 6600,
		"folders":  []map[string]string{{"id": "f1", "name": "Scans", "path": data}},
		"features": map[string]bool{"terminal": true}, "run_as": "system", "hide_session_notices": true,
		"log_sources": []map[string]string{{"kind": "file", "path": "/etc/*"}},
	}
	body, _ := json.Marshal(old)
	for name, b := range map[string]string{"config.json": string(body), "index.txt": "bridge index v3\n", "tls/cert.pem": "cert"} {
		p := filepath.Join(from, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := migrateState(from); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIBaseURL != "https://api.example.test" || cfg.BridgeID != "b1" || cfg.ClientSecret != "s1" || cfg.SigningKey != "k1" || cfg.BridgePort != 6600 {
		t.Errorf("pairing not brought: %+v", cfg)
	}
	if len(cfg.Folders) != 1 || cfg.Folders[0].Name != "Scans" || cfg.Folders[0].Real == "" {
		t.Errorf("folders %+v", cfg.Folders)
	}
	if cfg.Features != nil || cfg.RunAs != "" || cfg.HideSessionNotices || cfg.LogSources != nil {
		t.Errorf("what it let ViaVeritas do came along: %+v", cfg)
	}
	for _, name := range []string{"index.txt", "tls/cert.pem"} {
		if _, err := os.Stat(filepath.Join(install, filepath.FromSlash(name))); err != nil {
			t.Errorf("%s not brought: %v", name, err)
		}
	}

	// The installation's own pairing is never replaced.
	if err := migrateState(from); err == nil {
		t.Error("a paired installation took another bridge's settings")
	}
}

// Settings others could have written are never brought in.
func TestMigrateStateRefusesWhatOthersCouldChange(t *testing.T) {
	from, install := t.TempDir(), t.TempDir()
	config.SetInstallDir(install)
	t.Cleanup(func() { config.SetInstallDir("") })
	src := filepath.Join(from, "config.json")
	if err := os.WriteFile(src, []byte(`{"bridge_id":"b1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := migrateState(from); err == nil {
		t.Fatal("took a config.json anyone may change")
	}
	if _, err := os.Stat(filepath.Join(install, "config.json")); !os.IsNotExist(err) {
		t.Fatal("wrote settings anyway")
	}

	link := t.TempDir()
	if err := os.Chmod(src, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, filepath.Join(link, "config.json")); err != nil {
		t.Fatal(err)
	}
	if err := migrateState(link); err == nil {
		t.Fatal("took a config.json through a link")
	}
}
