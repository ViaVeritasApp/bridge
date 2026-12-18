//go:build windows

package remotefiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"bridge/internal/protocol"
)

// dirHandle is a folder held open without letting anyone delete or rename it,
// with every folder above it (held), so the names written in it stay in it.
type dirHandle struct {
	f     *os.File
	held  []*os.File
	path  string
	final string
	dev   uint64
	uid   int
}

func (d *dirHandle) close() {
	d.f.Close()
	for _, h := range d.held {
		h.Close()
	}
}

func (d *dirHandle) sync() {}

func infoOf(fi *windows.ByHandleFileInformation) *finfo {
	var m fs.FileMode = 0o666
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		m = 0o444
	}
	switch {
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		m |= fs.ModeSymlink
	case fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		m |= fs.ModeDir
	}
	return &finfo{
		mode:  m,
		size:  int64(fi.FileSizeHigh)<<32 | int64(fi.FileSizeLow),
		nlink: uint64(fi.NumberOfLinks),
		dev:   uint64(fi.VolumeSerialNumber),
		ino:   uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow),
		uid:   -1,
		gid:   -1,
		mtime: time.Unix(0, fi.LastWriteTime.Nanoseconds()),
	}
}

func (d *dirHandle) lstat(name string) (*finfo, error) {
	path := filepath.Join(d.path, name)
	h, err := openHandle(path, windows.FILE_READ_ATTRIBUTES, false)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if err := d.holds(h); err != nil {
		return nil, err
	}
	return infoOf(&fi), nil
}

// holds refuses what was opened in d's name somewhere else: d, empty, made
// a junction since it was opened.
func (d *dirHandle) holds(h windows.Handle) error {
	final, err := finalPath(h)
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Dir(final), d.final) {
		return Refuse(protocol.CodeFileSymlink, "A folder on the path became a link or a junction, which is never followed.")
	}
	return nil
}

func (d *dirHandle) open(name string, access uint32, want *finfo) (*os.File, error) {
	path := filepath.Join(d.path, name)
	h, err := openHandle(path, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, false)
	if err != nil {
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if got := infoOf(&fi); !got.mode.IsRegular() || got.dev != want.dev || got.ino != want.ino {
		windows.CloseHandle(h)
		return nil, Refuse(protocol.CodeFileChanged, "The file changed while it was opened.")
	}
	if err := d.holds(h); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func (d *dirHandle) openRead(name string, want *finfo) (*os.File, error) {
	return d.open(name, windows.GENERIC_READ, want)
}

func (d *dirHandle) openWrite(name string, want *finfo) (*os.File, error) {
	return d.open(name, windows.GENERIC_WRITE, want)
}

// createTemp makes the temporary file marked to be deleted: should the
// helper be killed before keepTemp, Windows takes it away with its handle.
func (d *dirHandle) createTemp(name string) (*os.File, string, error) {
	for range 8 {
		tmp := tempName(name)
		path := filepath.Join(d.path, tmp)
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return nil, "", err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			continue
		}
		if err != nil {
			return nil, "", &os.PathError{Op: "create", Path: path, Err: err}
		}
		if err := d.holds(h); err != nil {
			_ = deletePending(h, true)
			windows.CloseHandle(h)
			return nil, "", Refuse(protocol.CodeFileChanged, "The file's folder changed while it was written.")
		}
		if err := deletePending(h, true); err != nil {
			windows.CloseHandle(h)
			_ = os.Remove(path)
			return nil, "", &os.PathError{Op: "create", Path: path, Err: err}
		}
		return os.NewFile(uintptr(h), path), tmp, nil
	}
	return nil, "", Refuse(protocol.CodeFileDenied, "A temporary file couldn't be made beside the file.")
}

// keepTemp unmarks the temporary file, which is about to be named or closed.
func (d *dirHandle) keepTemp(tmp *os.File) error {
	if err := deletePending(windows.Handle(tmp.Fd()), false); err != nil {
		return &os.PathError{Op: "create", Path: tmp.Name(), Err: err}
	}
	return nil
}

func deletePending(h windows.Handle, on bool) error {
	var b byte
	if on {
		b = 1
	}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &b, 1)
}

func (d *dirHandle) remove(name string) {
	path := filepath.Join(d.path, name)
	if p, err := windows.UTF16PtrFromString(path); err == nil {
		_ = windows.SetFileAttributes(p, windows.FILE_ATTRIBUTE_NORMAL)
	}
	_ = os.Remove(path)
}

func (d *dirHandle) move(tmp, name string, flags uint32) error {
	from, err := windows.UTF16PtrFromString(filepath.Join(d.path, tmp))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(filepath.Join(d.path, name))
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(from, to, flags|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.PathError{Op: "rename", Path: filepath.Join(d.path, name), Err: err}
	}
	return nil
}

// placeNew gives tmp the name, refusing when a file took the name meanwhile.
func (d *dirHandle) placeNew(tmp, name string) error {
	err := d.move(tmp, name, 0)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return Refuse(protocol.CodeFileExists, "A file is already at the path: give its SHA-256 to replace it.")
	}
	return err
}

// replace renames tmp over name. Windows won't replace a read-only file, so
// its read-only mark comes off first (tmp already carries it) and goes back
// when the rename fails.
func (d *dirHandle) replace(tmp, name string, old *finfo) error {
	readOnly := old.mode&0o200 == 0
	var p *uint16
	var attrs uint32
	if readOnly {
		var err error
		if p, err = windows.UTF16PtrFromString(filepath.Join(d.path, name)); err != nil {
			return err
		}
		if attrs, err = windows.GetFileAttributes(p); err != nil {
			return &os.PathError{Op: "stat", Path: filepath.Join(d.path, name), Err: err}
		}
		if err := windows.SetFileAttributes(p, attrs&^windows.FILE_ATTRIBUTE_READONLY); err != nil {
			return &os.PathError{Op: "chmod", Path: filepath.Join(d.path, name), Err: err}
		}
	}
	err := d.move(tmp, name, windows.MOVEFILE_REPLACE_EXISTING)
	if err != nil && readOnly {
		_ = windows.SetFileAttributes(p, attrs)
	}
	return err
}

// keepOwner gives tmp the permissions (DACL) of the file it replaces and,
// when they differ, its owner; false when the owner can't be set.
func (d *dirHandle) keepOwner(tmp *os.File, name string, _ *finfo) bool {
	h, err := openHandle(filepath.Join(d.path, name), windows.READ_CONTROL, false)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false
	}
	// tmp's own handle wasn't opened to change permissions: go by its name.
	tmpPath := tmp.Name()
	if dacl, _, err := sd.DACL(); err == nil && dacl != nil {
		info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
		if control, _, err := sd.Control(); err == nil && control&windows.SE_DACL_PROTECTED != 0 {
			info = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
		}
		_ = windows.SetNamedSecurityInfo(tmpPath, windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil)
	}
	tsd, err := windows.GetNamedSecurityInfo(tmpPath, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	if current, _, err := tsd.Owner(); err == nil && current.Equals(owner) {
		return true
	}
	return windows.SetNamedSecurityInfo(tmpPath, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil) == nil
}

// systemRoots are the drives that exist ("C:\").
func systemRoots() []string {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil
	}
	var out []string
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		if p, err := windows.UTF16PtrFromString(root); err == nil && windows.GetDriveType(p) == windows.DRIVE_NO_ROOT_DIR {
			continue
		}
		out = append(out, root)
	}
	return out
}

func (d *dirHandle) mkdir(name string) error {
	return os.Mkdir(filepath.Join(d.path, name), 0o755)
}

// removeEntry deletes a file, a link or a junction as itself, or an empty
// folder. The attributes are the entry's own: Windows doesn't follow a link
// to read them.
func (d *dirHandle) removeEntry(name string) error {
	path := filepath.Join(d.path, name)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		err = windows.RemoveDirectory(p)
		if errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
			return errNotEmpty
		}
	} else {
		err = windows.DeleteFile(p)
	}
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// moveEntry renames, never over what is there and never to another volume
// (no MOVEFILE_REPLACE_EXISTING, no MOVEFILE_COPY_ALLOWED); a link or a
// junction moves as itself.
func moveEntry(from *dirHandle, fromName string, to *dirHandle, toName string) error {
	src, dst := filepath.Join(from.path, fromName), filepath.Join(to.path, toName)
	f, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(f, t, windows.MOVEFILE_WRITE_THROUGH)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_ALREADY_EXISTS), errors.Is(err, windows.ERROR_FILE_EXISTS):
		return errTaken
	case errors.Is(err, windows.ERROR_NOT_SAME_DEVICE):
		return errCrossDevice
	}
	return &os.PathError{Op: "rename", Path: dst, Err: err}
}
