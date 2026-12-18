//go:build !windows

package remotefiles

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"bridge/internal/protocol"
)

func TestWriteKeepsTheOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing a file's owner takes root")
	}
	dir := tempDir(t)
	file := filepath.Join(dir, "owned")
	put(t, file, "old", 0o640)
	if err := os.Chown(file, 4242, 4343); err != nil {
		t.Fatal(err)
	}
	must[protocol.WriteResult](t, protocol.FileWrite, protocol.WriteArgs{Path: file, Content: "new", ExpectSHA256: sum("old")})
	info, _ := os.Stat(file)
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != 4242 || st.Gid != 4343 || info.Mode().Perm() != 0o640 {
		t.Fatalf("owner %d:%d mode %v", st.Uid, st.Gid, info.Mode())
	}
}

// TestMoveToAnotherDisk runs where a folder on another device is at hand: a
// RAM disk on Linux.
func TestMoveToAnotherDisk(t *testing.T) {
	other := os.Getenv("VV_OTHER_DEVICE_DIR")
	if other == "" && runtime.GOOS == "linux" {
		other = "/dev/shm"
	}
	dir := tempDir(t)
	var a, b syscall.Stat_t
	if other == "" || syscall.Stat(dir, &a) != nil || syscall.Stat(other, &b) != nil || a.Dev == b.Dev {
		t.Skip("no folder on another device")
	}
	dst, err := os.MkdirTemp(other, "vv-move")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(dst) })
	put(t, filepath.Join(dir, "f"), "x", 0o644)
	refused[protocol.MoveResult](t, protocol.FileMove, protocol.MoveArgs{From: filepath.Join(dir, "f"), To: filepath.Join(dst, "f")}, protocol.CodeFileCrossDevice)
}
