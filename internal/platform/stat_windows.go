//go:build windows

package platform

import (
	"fmt"
	"io/fs"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StatAt reads the entry e of the open folder dir. Its type, size and time
// come from the folder's listing; withID opens the entry, relative to dir and
// without following a reparse point, for its identity and its names, asking
// only for its attributes so an antivirus has no content to scan.
func StatAt(dir *os.File, e fs.DirEntry, withID bool) (EntryStat, error) {
	info, err := e.Info()
	if err != nil {
		return EntryStat{}, err
	}
	st := EntryStat{Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime()}
	if !withID {
		return st, nil
	}
	name, err := windows.NewNTUnicodeString(e.Name())
	if err != nil {
		return st, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: name}
	oa.Length = uint32(unsafe.Sizeof(*oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtCreateFile(&h, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, oa, &iosb, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		return st, ntError(e.Name(), err)
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return st, err
	}
	var tag fileAttributeTagInfo
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag))); err != nil {
			return st, err
		}
	}
	switch {
	// Only a name surrogate (a symbolic link, a junction, a mount point) leads
	// elsewhere; deduplicated files and cloud placeholders hold their own data.
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 && tag.ReparseTag&reparseTagNameSurrogate != 0:
		st.Mode = fs.ModeSymlink
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		st.Mode = fs.ModeDir
	default:
		st.Mode = 0
	}
	st.Size = int64(fi.FileSizeHigh)<<32 | int64(fi.FileSizeLow)
	st.ModTime = time.Unix(0, fi.LastWriteTime.Nanoseconds())
	st.ID = fmt.Sprintf("%x:%x", uint64(fi.VolumeSerialNumber), uint64(fi.FileIndexHigh)<<32|uint64(fi.FileIndexLow))
	st.Links = uint64(fi.NumberOfLinks)
	return st, nil
}

const reparseTagNameSurrogate = 0x20000000

type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

// ntError is err from NtCreateFile as the error os gives for the same cause,
// so a file gone since its folder was listed is fs.ErrNotExist.
func ntError(name string, err error) error {
	if s, ok := err.(windows.NTStatus); ok {
		switch s {
		case windows.STATUS_OBJECT_NAME_NOT_FOUND, windows.STATUS_OBJECT_PATH_NOT_FOUND, windows.STATUS_DELETE_PENDING:
			err = windows.ERROR_FILE_NOT_FOUND
		default:
			err = s.Errno()
		}
	}
	return &fs.PathError{Op: "open", Path: name, Err: err}
}

// IDOf is the identity of an open file, as StatAt gives it.
func IDOf(f *os.File) (string, error) {
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &fi); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x", uint64(fi.VolumeSerialNumber), uint64(fi.FileIndexHigh)<<32|uint64(fi.FileIndexLow)), nil
}

// Links is how many names the open file has.
func Links(f *os.File) (uint64, error) {
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &fi); err != nil {
		return 0, err
	}
	return uint64(fi.NumberOfLinks), nil
}
