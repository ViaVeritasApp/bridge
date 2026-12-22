//go:build !windows

package safefs

import (
	"os"
	"path/filepath"
	"syscall"
)

const openFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC

func uid(info os.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

func gid(info os.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return -1
}

func ownedByUs(info os.FileInfo) bool { return uid(info) == os.Geteuid() }

// Trusted reports whether path is root's or this account's, isn't a link,
// and nobody else may write to it.
func Trusted(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	owner := uid(info)
	return (owner == 0 || owner == os.Geteuid()) && info.Mode().Perm()&0o022 == 0
}

// SecureInstallDir makes the folder the service runs from (created when
// missing) root's and writable by root alone. strict (an install) refuses one
// that is a link or another account's; otherwise it takes it back and says so.
func SecureInstallDir(dir string, _ []string, strict bool) ([]string, error) {
	var notes []string
	for _, p := range []string{filepath.Dir(dir), dir} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, refused(p, "is a link: remove it, then install again")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, refused(dir, "isn't a folder: remove it, then install again")
	}
	if os.Geteuid() == 0 && uid(info) != 0 {
		if strict {
			return nil, refused(dir, "belongs to another account: remove it, then install again")
		}
		if err := os.Lchown(dir, 0, 0); err != nil {
			return notes, err
		}
		notes = append(notes, dir+" belonged to another account: it is root's again")
	}
	if err := openToReaders(dir, info); err != nil {
		return notes, err
	}
	// The folder above (/opt/viaveritas) too, when it is root's: one an older bridge made 0700 keeps everyone else
	// from the program.
	if parent, err := os.Lstat(filepath.Dir(dir)); err == nil && os.Geteuid() == 0 && uid(parent) == 0 {
		if err := openToReaders(filepath.Dir(dir), parent); err != nil {
			return notes, err
		}
	}
	return notes, nil
}

// openToReaders lets every account read and enter dir and nobody but its owner change it: what a member opens on the
// computer (its files, a command's helper) runs this program as the person signed in, who must reach it. The
// settings and keys inside keep their own modes (0600).
func openToReaders(dir string, info os.FileInfo) error {
	perm := info.Mode().Perm()
	if want := (perm | 0o755) &^ 0o022; want != perm {
		return os.Chmod(dir, want)
	}
	return nil
}

// SecureStateFiles has nothing to do here: SecureStateDir keeps other accounts
// out of the state folder.
func SecureStateFiles(string) []string { return nil }

// SecureStateDir makes the folder that holds the bridge's settings and keys,
// refusing a link or another account's folder, and keeping others from
// changing it. install says it is the install folder, which everyone may look
// into for the program and the log; any other is its owner's alone.
func SecureStateDir(dir string, install bool) error {
	mode := os.FileMode(0o700)
	if install {
		mode = 0o755
	}
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return refused(dir, "is a link")
	}
	if !info.IsDir() {
		return refused(dir, "isn't a folder")
	}
	if owner := uid(info); owner != 0 && owner != os.Geteuid() {
		return refused(dir, "belongs to another account")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return os.Chmod(dir, info.Mode().Perm()&^0o022)
	}
	return nil
}

// SecureLogDir makes the folder the log is written to. Written by root, it
// and every folder above it must be root's (or this account's) and writable by
// nobody else, short of a shared folder like /tmp whose entries only their
// owners may move, and above the log's own folder, one of root's a system
// group may change (Ubuntu's /var/log, root:syslog 0775).
func SecureLogDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for i, p := range ancestors(real) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if why := logDirRefusal(info, i == 0); why != "" {
			return refused(p, why)
		}
	}
	return nil
}

// logDirRefusal is why a folder on the log's path won't do, "" when it will;
// own says it is the log's own folder.
func logDirRefusal(info os.FileInfo, own bool) string {
	owner, perm := uid(info), info.Mode().Perm()
	if owner != 0 && owner != os.Geteuid() {
		return "belongs to another account, who could put another file in the log's place"
	}
	shared := info.Mode()&os.ModeSticky != 0 || perm&0o002 == 0 && owner == 0 && gid(info) >= 0 && gid(info) < 1000
	if perm&0o022 != 0 && (own || !shared) {
		return "can be changed by other accounts, who could put another file in the log's place"
	}
	return ""
}

// Restrict keeps a file of secrets to administrators: on Unix its mode does.
func Restrict(*os.File) error { return nil }

func lockFile(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }

func unlockFile(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
