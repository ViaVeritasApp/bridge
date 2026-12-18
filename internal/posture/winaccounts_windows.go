//go:build windows

package posture

import (
	"context"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procNetLocalGroupGetMembers = windows.NewLazySystemDLL("netapi32.dll").NewProc("NetLocalGroupGetMembers")

const winMaxPreferredLength = 0xFFFFFFFF

func accounts(ctx context.Context) (*Accounts, error) {
	users, err := winQuery[winUserRow](ctx, winCIMV2,
		"SELECT Name, Domain, SID, Disabled FROM Win32_UserAccount WHERE LocalAccount=True")
	if err != nil {
		return nil, err
	}
	out := &Accounts{}
	admins := map[string]bool{}
	// The group's name is translated; its SID is the same everywhere.
	if sid, err := windows.StringToSid("S-1-5-32-544"); err == nil {
		if name, _, _, err := sid.LookupAccount(""); err == nil {
			out.AdminsGroup = name
			if members, err := winGroupMemberSIDs(name); err == nil {
				for _, m := range members {
					admins[strings.ToUpper(m)] = true
				}
			}
		}
	}
	out.Accounts = winAccounts(users, admins, winLastLogons())
	return out, nil
}

// winGroupMemberSIDs lists a local group's members by SID (level 0), which
// never asks a domain controller to name them.
func winGroupMemberSIDs(group string) ([]string, error) {
	name, err := windows.UTF16PtrFromString(group)
	if err != nil {
		return nil, err
	}
	var buf *byte
	var read, total uint32
	var resume uintptr
	r, _, _ := procNetLocalGroupGetMembers.Call(0, uintptr(unsafe.Pointer(name)), 0,
		uintptr(unsafe.Pointer(&buf)), winMaxPreferredLength,
		uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&resume)))
	if buf != nil {
		defer windows.NetApiBufferFree(buf)
	}
	if r != 0 {
		return nil, syscall.Errno(r)
	}
	// LOCALGROUP_MEMBERS_INFO_0 holds only the member's SID.
	entries := unsafe.Slice((**windows.SID)(unsafe.Pointer(buf)), read)
	out := make([]string, 0, read)
	for _, sid := range entries {
		if sid != nil {
			out = append(out, sid.String())
		}
	}
	return out, nil
}

// winUserInfo11 is USER_INFO_11.
type winUserInfo11 struct {
	Name         *uint16
	Comment      *uint16
	UsrComment   *uint16
	FullName     *uint16
	Priv         uint32
	AuthFlags    uint32
	PasswordAge  uint32
	HomeDir      *uint16
	Parms        *uint16
	LastLogon    uint32
	LastLogoff   uint32
	BadPwCount   uint32
	NumLogons    uint32
	LogonServer  *uint16
	CountryCode  uint32
	Workstations *uint16
	MaxStorage   uint32
	UnitsPerWeek uint32
	LogonHours   *byte
	CodePage     uint32
}

// winLastLogons reads the local accounts' last logon from the computer's own
// account database, by lower-case name. Win32_NetworkLoginProfile would also
// ask a domain controller about domain profiles.
func winLastLogons() map[string]time.Time {
	out := map[string]time.Time{}
	var buf *byte
	var read, total, resume uint32
	err := windows.NetUserEnum(nil, 11, 2 /* FILTER_NORMAL_ACCOUNT */, &buf, winMaxPreferredLength, &read, &total, &resume)
	if buf != nil {
		defer windows.NetApiBufferFree(buf)
	}
	if err != nil && err != windows.ERROR_MORE_DATA {
		return out
	}
	for _, u := range unsafe.Slice((*winUserInfo11)(unsafe.Pointer(buf)), read) {
		if t, ok := winUnixLogon(u.LastLogon); ok && u.Name != nil {
			out[strings.ToLower(windows.UTF16PtrToString(u.Name))] = t
		}
	}
	return out
}
