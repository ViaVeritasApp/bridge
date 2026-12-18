package remotefiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"

	"bridge/internal/protocol"
)

// openDirPath opens the folder at path (absolute and cleaned), from its
// drive's top down: each folder on the way is opened as itself (never what a
// link or a junction there leads to), checked to be where the one above it
// is, and held open so none can be renamed or deleted, and none, holding the
// next, emptied and made a junction, while the folder is used. A link or a
// junction anywhere on the way is CodeFileSymlink. A folder that is missing is
// made when create says so.
func openDirPath(path string, create bool) (*dirHandle, error) {
	vol := filepath.VolumeName(path)
	if len(vol) != 2 || vol[1] != ':' {
		return nil, Refuse(protocol.CodeFileDenied, `The path must start with a drive, such as C:\.`)
	}
	cur, err := openDirHandle(vol+`\`, nil)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(path[len(vol):], `\`), `\`)
	for i, part := range parts {
		if part == "" {
			continue
		}
		last := i == len(parts)-1
		next, err := cur.child(part, last)
		if create && errors.Is(err, fs.ErrNotExist) {
			if merr := os.Mkdir(filepath.Join(cur.path, part), 0o755); merr != nil && !errors.Is(merr, fs.ErrExist) {
				cur.close()
				return nil, merr
			}
			next, err = cur.child(part, last)
		}
		if err != nil {
			cur.close()
			return nil, err
		}
		next.held = append(cur.held, cur.f)
		cur = next
	}
	return cur, nil
}

// openDirHandle opens the folder at path as itself, to list it where this
// account may, else only to hold it; parent, when given, must be where it is.
func openDirHandle(path string, parent *dirHandle) (*dirHandle, error) {
	const hold = windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	h, err := openHandle(path, hold|windows.FILE_LIST_DIRECTORY, true)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = openHandle(path, hold, true)
	}
	if err != nil {
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	switch {
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		windows.CloseHandle(h)
		return nil, errLinkHere
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0:
		windows.CloseHandle(h)
		return nil, errNotFolderHere
	}
	if parent != nil {
		if err := parent.holds(h); err != nil {
			windows.CloseHandle(h)
			return nil, err
		}
	}
	final, err := finalPath(h)
	if err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return &dirHandle{f: os.NewFile(uintptr(h), path), path: path, final: final, dev: uint64(fi.VolumeSerialNumber), uid: -1}, nil
}

// errLinkHere and errNotFolderHere are what openDirHandle found at the path
// itself; child says whether that path is the last on the way.
var (
	errLinkHere      = errors.New("a link or a junction")
	errNotFolderHere = errors.New("not a folder")
)

// child opens the folder name in d; last says it is the one asked for.
func (d *dirHandle) child(name string, last bool) (*dirHandle, error) {
	c, err := openDirHandle(filepath.Join(d.path, name), d)
	switch {
	case errors.Is(err, errLinkHere):
		return nil, linkRefusal(last)
	case errors.Is(err, errNotFolderHere) && last:
		return nil, errNotFolder
	case errors.Is(err, errNotFolderHere):
		return nil, &os.PathError{Op: "open", Path: filepath.Join(d.path, name), Err: syscall.ENOTDIR}
	}
	return c, err
}

// openDir opens the folder name in d, never through a link or a junction. d
// stays open while it is used.
func (d *dirHandle) openDir(name string) (*dirHandle, error) { return d.child(name, true) }

// entries is the folder opened again to list it; the caller closes it.
func (d *dirHandle) entries() (*os.File, error) {
	self, err := windows.GetCurrentProcess()
	if err != nil {
		return nil, err
	}
	var h windows.Handle
	if err := windows.DuplicateHandle(self, windows.Handle(d.f.Fd()), self, &h, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, &os.PathError{Op: "open", Path: d.path, Err: err}
	}
	return os.NewFile(uintptr(h), d.path), nil
}

// entryInfo is what the listing said of e: Windows reads it from the folder.
func (d *dirHandle) entryInfo(e fs.DirEntry) (*finfo, error) {
	info, err := e.Info()
	if err != nil {
		return nil, err
	}
	return &finfo{mode: info.Mode(), size: info.Size(), uid: -1, gid: -1, mtime: info.ModTime()}, nil
}

func (d *dirHandle) self() (*finfo, error) {
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(d.f.Fd()), &fi); err != nil {
		return nil, &os.PathError{Op: "stat", Path: d.path, Err: err}
	}
	return infoOf(&fi), nil
}

func (d *dirHandle) readlink(name string) (string, error) {
	return os.Readlink(filepath.Join(d.path, name))
}

// finalPath is where the open file or folder is, every link and junction
// resolved, without the \\?\ prefix.
func finalPath(h windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	if int(n) > len(buf) {
		return "", windows.ERROR_INSUFFICIENT_BUFFER
	}
	p := windows.UTF16ToString(buf[:n])
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		p = `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`):
		p = p[len(`\\?\`):]
	}
	return p, nil
}
