//go:build !windows

package platform

import (
	"fmt"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// StatAt reads the entry e of the open folder dir (fstatat, the entry itself
// even when it is a link). withID is unused: the identity comes with it.
func StatAt(dir *os.File, e fs.DirEntry, _ bool) (EntryStat, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), e.Name(), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return EntryStat{}, err
	}
	var mode fs.FileMode
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		mode = fs.ModeDir
	case unix.S_IFLNK:
		mode = fs.ModeSymlink
	default:
		mode = fs.ModeIrregular
	}
	sec, nsec := st.Mtim.Unix()
	return EntryStat{
		Mode:    mode | fs.FileMode(st.Mode&0o777),
		Size:    st.Size,
		ModTime: time.Unix(sec, nsec),
		ID:      fmt.Sprintf("%x:%x", uint64(st.Dev), uint64(st.Ino)),
		Links:   uint64(st.Nlink),
		Dev:     uint64(st.Dev),
		DevOK:   true,
	}, nil
}

// IDOf is the identity of an open file, as StatAt gives it.
func IDOf(f *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x", uint64(st.Dev), uint64(st.Ino)), nil
}

// Links is how many names the open file has.
func Links(f *os.File) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	return uint64(st.Nlink), nil
}
