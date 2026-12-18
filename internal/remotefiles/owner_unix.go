//go:build !windows

package remotefiles

import (
	"os/user"
	"strconv"
	"sync"
)

var (
	namesMu sync.Mutex
	users   = map[uint32]string{}
	groups  = map[uint32]string{}
)

// ownerOf names the file's owner and group, their numbers when the computer
// knows no name for them.
func ownerOf(_ string, fi *finfo) (string, string) {
	return userName(uint32(fi.uid)), groupName(uint32(fi.gid))
}

func userName(uid uint32) string {
	namesMu.Lock()
	defer namesMu.Unlock()
	if n, ok := users[uid]; ok {
		return n
	}
	n := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(n); err == nil && u.Username != "" {
		n = u.Username
	}
	users[uid] = n
	return n
}

func groupName(gid uint32) string {
	namesMu.Lock()
	defer namesMu.Unlock()
	if n, ok := groups[gid]; ok {
		return n
	}
	n := strconv.FormatUint(uint64(gid), 10)
	if g, err := user.LookupGroupId(n); err == nil && g.Name != "" {
		n = g.Name
	}
	groups[gid] = n
	return n
}
