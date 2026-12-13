//go:build windows

package safefs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestStateFilesKeptToAdministrators(t *testing.T) {
	if !elevated() {
		t.Skip("needs an elevated run")
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	for _, f := range []string{config, outside} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(outside, filepath.Join(dir, "index.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "control.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "Data"), 0o755); err != nil {
		t.Fatal(err)
	}

	SecureStateFiles(dir)

	for _, gone := range []string{"index.txt", "control.json"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("what a link led to was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Data")); err != nil {
		t.Errorf("a folder was removed: %v", err)
	}
	sd, err := windows.GetNamedSecurityInfo(config, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := sd.Owner(); owner == nil || !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		t.Errorf("config.json owner is %v", owner)
	}
	if control, _, _ := sd.Control(); control&windows.SE_DACL_PROTECTED == 0 {
		t.Error("config.json still takes its folder's permissions")
	}
}
