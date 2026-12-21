package platform

import (
	"runtime"
	"strconv"
)

// maxGroups is how many supplementary groups a process may have: macOS allows
// 16 (NGROUPS_MAX) and refuses more with EINVAL, though an account can be in
// more; Linux allows 65536, more than an account is ever in.
var maxGroups = map[string]int{"darwin": 16}

// Groups is the supplementary group list to start a process with as an
// account whose primary group is gid and whose groups the system lists as ids
// (user.User.GroupIds): gid first, then the others in the system's order
// without repeats, cut to what this system takes. A longer list makes
// setgroups, and so the whole start, fail.
func Groups(gid uint32, ids []string) []uint32 {
	return groupsFor(runtime.GOOS, gid, ids)
}

func groupsFor(goos string, gid uint32, ids []string) []uint32 {
	groups := []uint32{gid}
	seen := map[uint32]bool{gid: true}
	for _, id := range ids {
		n, err := strconv.ParseUint(id, 10, 32)
		if err != nil || seen[uint32(n)] {
			continue
		}
		seen[uint32(n)] = true
		groups = append(groups, uint32(n))
	}
	if m := maxGroups[goos]; m > 0 && len(groups) > m {
		groups = groups[:m]
	}
	return groups
}
