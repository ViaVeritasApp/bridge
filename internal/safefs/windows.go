//go:build windows

package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const openFlags = 0

const (
	// A folder holding the service's program and settings: SYSTEM and
	// Administrators have full control of it and what it holds; Users may only
	// look into the folder itself.
	installSDDL = "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x1200a9;;;BU)"
	// A folder above it, or one whose files everyone may read (the logs).
	readableSDDL = "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"
	// What the install folder holds: SYSTEM and Administrators only.
	privateDirSDDL  = "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	privateFileSDDL = "O:BAD:PAI(A;;FA;;;SY)(A;;FA;;;BA)"
	// The program, which everyone may run.
	publicFileSDDL = "O:BAD:PAI(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1200a9;;;BU)"

	trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

	// Rights on a folder that let an account move, replace or re-permission what is in it.
	takeOver = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_ALL | 0x40 /* FILE_DELETE_CHILD */
)

func ownedByUs(os.FileInfo) bool { return true }

func elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

var privileges sync.Once

// enablePrivileges lets an administrator's process take a folder over and set
// its permissions whatever they were (SYSTEM and elevated tokens hold these).
func enablePrivileges() {
	privileges.Do(func() {
		var token windows.Token
		if windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token) != nil {
			return
		}
		defer token.Close()
		for _, name := range []string{"SeTakeOwnershipPrivilege", "SeRestorePrivilege", "SeBackupPrivilege"} {
			var luid windows.LUID
			p, _ := windows.UTF16PtrFromString(name)
			if windows.LookupPrivilegeValue(nil, p, &luid) != nil {
				continue
			}
			tp := windows.Tokenprivileges{PrivilegeCount: 1}
			tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
			_ = windows.AdjustTokenPrivileges(token, false, &tp, 0, nil, nil)
		}
	})
}

var (
	procNetLocalGroupGetMembers = windows.NewLazySystemDLL("netapi32.dll").NewProc("NetLocalGroupGetMembers")
	currentUser                 *windows.SID
	currentUserOnce             sync.Once
)

func self() *windows.SID {
	currentUserOnce.Do(func() {
		if u, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil {
			currentUser, _ = u.User.Sid.Copy()
		}
	})
	return currentUser
}

// trustedSID: Administrators, SYSTEM, TrustedInstaller, a member of the local
// Administrators group, or the account this program runs as.
func trustedSID(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	if sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || sid.IsWellKnown(windows.WinLocalSystemSid) || sid.String() == trustedInstaller {
		return true
	}
	if me := self(); me != nil && sid.Equals(me) {
		return true
	}
	return localAdmin(sid)
}

func localAdmin(sid *windows.SID) bool {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	name, _, _, err := admins.LookupAccount("")
	if err != nil {
		return false
	}
	group, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false
	}
	var buf *byte
	var read, total uint32
	var resume uintptr
	r, _, _ := procNetLocalGroupGetMembers.Call(0, uintptr(unsafe.Pointer(group)), 0,
		uintptr(unsafe.Pointer(&buf)), 0xFFFFFFFF, uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&resume)))
	if r != 0 || buf == nil {
		return false
	}
	defer windows.NetApiBufferFree(buf)
	for _, m := range unsafe.Slice((**windows.SID)(unsafe.Pointer(buf)), read) {
		if m != nil && m.Equals(sid) {
			return true
		}
	}
	return false
}

// handle opens path itself, never what a link or junction there points to.
func handle(path string, access uint32) (windows.Handle, *windows.ByHandleFileInformation, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, nil, err
	}
	h, err := windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		windows.CloseHandle(h)
		return 0, nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return h, &fi, nil
}

func ownerOf(h windows.Handle) (*windows.SID, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, err
	}
	owner, _, err := sd.Owner()
	return owner, err
}

func apply(h windows.Handle, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil)
}

// Trusted reports whether path, which isn't a link or a junction, belongs to
// an administrator, SYSTEM or this account. A program that isn't elevated
// can't read the owner of the service's own files, which it couldn't read
// either: it takes them as the service's.
func Trusted(path string) bool {
	h, fi, err := handle(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !elevated() {
			h, fi, err := handle(path, windows.FILE_READ_ATTRIBUTES)
			if err != nil {
				return false
			}
			windows.CloseHandle(h)
			return fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
		}
		return false
	}
	defer windows.CloseHandle(h)
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	owner, err := ownerOf(h)
	return err == nil && trustedSID(owner)
}

func mkdir(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	if err := windows.CreateDirectory(p, sa); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

// secureDir gives an existing folder (not a link or a junction) sddl, after
// checking whose it was: strict refuses one that isn't an administrator's.
func secureDir(path, sddl string, strict bool) (string, error) {
	h, fi, err := handle(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", refused(path, "is a junction or a link: remove it, then install again")
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return "", refused(path, "isn't a folder: remove it, then install again")
	}
	var note string
	if owner, err := ownerOf(h); err != nil || !trustedSID(owner) {
		if strict {
			return "", refused(path, "belongs to an account that isn't an administrator: remove it, then install again")
		}
		note = path + " belonged to an account that isn't an administrator: Administrators own it again"
	}
	if err := apply(h, sddl); err != nil {
		return note, &os.PathError{Op: "set the permissions of", Path: path, Err: err}
	}
	return note, nil
}

// SecureInstallDir makes C:\opt, C:\opt\viaveritas and the install folder
// (made when missing) Administrators', with SYSTEM and Administrators in full
// control and Users allowed to look and run; what the install folder holds is
// Administrators' alone, but for public (names inside it, such as the program
// and the logs folder), which Users may read. strict (an install) refuses a
// folder or an entry that is a junction or a link, a file with other names, or
// one that isn't an administrator's; otherwise (the service starting) it takes
// the folders back, removes such an entry and says what it found.
func SecureInstallDir(dir string, public []string, strict bool) ([]string, error) {
	enablePrivileges()
	dir = filepath.Clean(dir)
	var notes []string
	for _, p := range installChain(dir) {
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			if err := mkdir(p, chainSDDL(p, dir)); err != nil {
				return notes, err
			}
		}
		note, err := secureDir(p, chainSDDL(p, dir), strict)
		if note != "" {
			notes = append(notes, note)
		}
		if err != nil {
			return notes, err
		}
	}
	more, err := secureChildren(dir, "", public, strict)
	return append(notes, more...), err
}

// installChain is dir and the folders above it, the drive's root left out,
// from the top down.
func installChain(dir string) []string {
	up := ancestors(dir)
	if len(up) > 0 {
		up = up[:len(up)-1]
	}
	chain := make([]string, 0, len(up))
	for i := len(up) - 1; i >= 0; i-- {
		chain = append(chain, up[i])
	}
	return chain
}

func chainSDDL(p, dir string) string {
	if p == dir {
		return installSDDL
	}
	return readableSDDL
}

func isPublic(rel string, public []string) bool {
	for _, p := range public {
		if strings.EqualFold(rel, p) || strings.HasPrefix(strings.ToLower(rel), strings.ToLower(p)+`\`) {
			return true
		}
	}
	return false
}

func secureChildren(dir, rel string, public []string, strict bool) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, rel))
	if err != nil {
		return nil, err
	}
	var notes []string
	for _, e := range entries {
		name := filepath.Join(rel, e.Name())
		path := filepath.Join(dir, name)
		h, fi, err := handle(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER|windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			if strict {
				return notes, err
			}
			notes = append(notes, path+" couldn't be checked: "+err.Error())
			continue
		}
		isDir := fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
		reparse := fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
		why := ""
		switch {
		case reparse:
			why = "is a junction or a link"
		case !isDir && fi.NumberOfLinks > 1:
			why = "has other names (hard links)"
		default:
			if owner, oerr := ownerOf(h); oerr != nil || !trustedSID(owner) {
				why = "belongs to an account that isn't an administrator"
			}
		}
		if why != "" {
			windows.CloseHandle(h)
			if strict {
				return notes, refused(path, why+": remove it, then install again")
			}
			notes = append(notes, removeEntry(path, why, reparse))
			continue
		}
		sddl := privateFileSDDL
		switch {
		case isDir && isPublic(name, public):
			sddl = readableSDDL
		case isDir:
			sddl = privateDirSDDL
		case isPublic(name, public):
			sddl = publicFileSDDL
		}
		err = apply(h, sddl)
		windows.CloseHandle(h)
		if err != nil {
			if strict {
				return notes, &os.PathError{Op: "set the permissions of", Path: path, Err: err}
			}
			notes = append(notes, path+": "+err.Error())
		}
		if isDir {
			more, err := secureChildren(dir, name, public, strict)
			notes = append(notes, more...)
			if err != nil {
				return notes, err
			}
		}
	}
	return notes, nil
}

// SecureStateDir makes the folder that holds the bridge's settings and keys
// (made when missing) SYSTEM's and Administrators' alone, before a secret is
// written to it. install says it is the install folder, which with the
// folders above it gets SecureInstallDir's permissions, given again only where
// someone else could change it. A folder that is a junction, or isn't an
// administrator's, is refused. Run without elevation (a developer's run), it
// only makes it.
func SecureStateDir(dir string, install bool) error {
	if !elevated() {
		return os.MkdirAll(dir, 0o700)
	}
	enablePrivileges()
	dir = filepath.Clean(dir)
	if install {
		for _, p := range installChain(dir) {
			if err := ensureDir(p, chainSDDL(p, dir)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return mkdir(dir, privateDirSDDL)
	}
	_, err := secureDir(dir, privateDirSDDL, true)
	return err
}

// SecureStateFiles keeps the files directly in a state folder outside the
// install folder (an older bridge's, next to its program) to SYSTEM and
// Administrators, as the service starts: one that was another account's
// becomes Administrators', and a link or a file with other names is removed,
// since its permissions are those of what it leads to. Its folders are left
// as they are. Run without elevation, it does nothing.
func SecureStateFiles(dir string) []string {
	if !elevated() {
		return nil
	}
	enablePrivileges()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{dir + " couldn't be read: " + err.Error()}
	}
	var notes []string
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		h, fi, err := handle(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER|windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			notes = append(notes, path+" couldn't be checked: "+err.Error())
			continue
		}
		why := ""
		switch {
		case fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
			why = "is a junction or a link"
		case fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
			windows.CloseHandle(h)
			continue
		case fi.NumberOfLinks > 1:
			why = "has other names (hard links)"
		}
		if why != "" {
			windows.CloseHandle(h)
			notes = append(notes, removeEntry(path, why, true))
			continue
		}
		if owner, err := ownerOf(h); err != nil || !trustedSID(owner) {
			notes = append(notes, path+" belonged to an account that isn't an administrator: Administrators own it again")
		}
		if err := apply(h, privateFileSDDL); err != nil {
			notes = append(notes, path+": "+err.Error())
		}
		windows.CloseHandle(h)
	}
	return notes
}

// ensureDir makes p with sddl, or gives an existing p sddl when someone other
// than an administrator could change it.
func ensureDir(p, sddl string) error {
	if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
		return mkdir(p, sddl)
	}
	open, err := writableByOthers(p)
	if err != nil || !open {
		return err
	}
	_, err = secureDir(p, sddl, false)
	return err
}

// removeEntry takes out of one of the bridge's folders what the bridge didn't
// put there: a junction, a link or a file's other name itself, never what it
// leads to.
func removeEntry(path, why string, link bool) string {
	var err error
	if link {
		err = os.Remove(path)
	} else {
		err = os.RemoveAll(path)
	}
	if err != nil {
		return path + " " + why + ", and couldn't be removed: " + err.Error()
	}
	return path + " " + why + ": it was removed"
}

// writableByOthers reports whether an account that isn't an administrator
// owns path or may move, replace or re-permission what is in it.
func writableByOthers(path string) (bool, error) {
	h, fi, err := handle(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return true, nil
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	if owner, _, err := sd.Owner(); err != nil || !trustedSID(owner) {
		return true, nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return false, err
	}
	if dacl == nil {
		return true, nil
	}
	creator, _ := windows.CreateWellKnownSid(windows.WinCreatorOwnerSid)
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if trustedSID(sid) || (creator != nil && sid.Equals(creator)) {
			continue
		}
		if uint32(ace.Mask)&takeOver != 0 {
			return true, nil
		}
	}
	return false, nil
}

// SecureLogDir makes the folder the log is written to (made when missing):
// SYSTEM and Administrators may change it, everyone may read it. A folder
// above it that someone other than an administrator may change is refused,
// since they could put another folder in its place.
func SecureLogDir(dir string) error {
	if !elevated() {
		return os.MkdirAll(dir, 0o755)
	}
	enablePrivileges()
	dir = filepath.Clean(dir)
	chain := ancestors(dir)
	if len(chain) > 1 {
		for _, p := range chain[1 : len(chain)-1] {
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				continue
			}
			open, err := writableByOthers(p)
			if err != nil {
				return err
			}
			if open {
				return refused(p, "can be changed by accounts that aren't administrators, who could put another folder in the log's place")
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := mkdir(dir, readableSDDL); err != nil {
			return err
		}
	}
	_, err := secureDir(dir, readableSDDL, false)
	return err
}

// Restrict keeps a file of secrets to SYSTEM and Administrators, when the
// program runs as one of them.
func Restrict(f *os.File) error {
	if !elevated() {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString("D:PAI(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// FinalPath is where the open file or folder is now, every link and junction resolved.
func FinalPath(f *os.File) (string, error) {
	h := windows.Handle(f.Fd())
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

func lockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol)
}

func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
