package config

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"bridge/internal/safefs"
	"bridge/internal/utils"
)

// versionFile holds the installed program's version, written by the install
// and by the service as it starts, in the folder only administrators change.
func versionFile() string { return filepath.Join(InstallDir(), "version") }

// InstalledVersion is the installed program's version as its install wrote
// it: "" when there is none, or it wasn't written (an install from before),
// or the file isn't an administrator's. The program itself is never run to ask.
func InstalledVersion() string {
	if _, err := os.Stat(InstalledBinary()); err != nil || !safefs.Trusted(versionFile()) {
		return ""
	}
	f, _, err := safefs.OpenRead(versionFile())
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 128))
	return strings.TrimSpace(string(b))
}

// WriteInstalledVersion records v as the installed program's version.
func WriteInstalledVersion(v string) error {
	return utils.AtomicWrite(versionFile(), []byte(v+"\n"), 0o644)
}

var releaseVersion = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// IsRelease reports whether v names a release (v1.2.3), not a developer's build.
func IsRelease(v string) bool { return releaseVersion.MatchString(v) }

// CompareVersions is -1, 0 or 1 for plain releases (v1.2.3), and 0 when either
// isn't one (a developer's build): nothing is refused for it.
func CompareVersions(a, b string) int {
	ma, mb := releaseVersion.FindStringSubmatch(a), releaseVersion.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	return 0
}
