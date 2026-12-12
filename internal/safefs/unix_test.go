//go:build !windows

package safefs

import (
	"io/fs"
	"syscall"
	"testing"
	"time"
)

type dirInfo struct {
	mode     fs.FileMode
	uid, gid uint32
}

func (d dirInfo) Name() string       { return "d" }
func (d dirInfo) Size() int64        { return 0 }
func (d dirInfo) Mode() fs.FileMode  { return fs.ModeDir | d.mode }
func (d dirInfo) ModTime() time.Time { return time.Time{} }
func (d dirInfo) IsDir() bool        { return true }
func (d dirInfo) Sys() any           { return &syscall.Stat_t{Uid: d.uid, Gid: d.gid} }

func TestTheLogsPath(t *testing.T) {
	for _, c := range []struct {
		name string
		info dirInfo
		own  bool
		ok   bool
	}{
		{"root's", dirInfo{0o755, 0, 0}, false, true},
		{"Ubuntu's /var/log, root:syslog 0775", dirInfo{0o775, 0, 104}, false, true},
		{"/tmp", dirInfo{fs.ModeSticky | 0o777, 0, 0}, false, true},
		{"root's, writable by a group of people", dirInfo{0o775, 0, 1000}, false, false},
		{"root's, writable by everyone", dirInfo{0o777, 0, 0}, false, false},
		{"root's, a system group's and everyone's", dirInfo{0o777, 0, 104}, false, false},
		{"another account's", dirInfo{0o755, 4242, 0}, false, false},
		{"the log's own, a system group's", dirInfo{0o775, 0, 104}, true, false},
		{"the log's own", dirInfo{0o755, 0, 0}, true, true},
	} {
		if c.info.uid == 4242 && syscall.Geteuid() == 4242 {
			continue
		}
		if got := logDirRefusal(c.info, c.own) == ""; got != c.ok {
			t.Errorf("%s: taken %v, want %v", c.name, got, c.ok)
		}
	}
}
