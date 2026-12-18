//go:build windows

package remotefiles

import (
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

var (
	namesMu sync.Mutex
	owners  = map[string]string{}
)

// ownerOf names the file's owner as DOMAIN\name, "" when its SID names no
// account the computer knows. Windows files have no group to show.
func ownerOf(path string, _ *finfo) (string, string) {
	h, err := openHandle(path, windows.READ_CONTROL, false)
	if err != nil {
		return "", ""
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return "", ""
	}
	sid, _, err := sd.Owner()
	if err != nil || sid == nil {
		return "", ""
	}
	key := sid.String()
	namesMu.Lock()
	defer namesMu.Unlock()
	if n, ok := owners[key]; ok {
		return n, ""
	}
	n := ""
	if account, domain, _, err := sid.LookupAccount(""); err == nil && account != "" {
		n = account
		if domain != "" {
			n = domain + `\` + account
		}
	}
	owners[key] = n
	return n, ""
}

// openHandle opens path itself, never what a link or junction there leads
// to; keep stops others deleting or renaming it while it is open.
func openHandle(path string, access uint32, keep bool) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	if keep {
		share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
	}
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return h, nil
}
