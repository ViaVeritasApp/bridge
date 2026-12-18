//go:build darwin

package posture

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"
	gosensors "github.com/shirou/gopsutil/v4/sensors"
)

// The bridge runs as a launchd daemon with a short PATH, so tools are called by
// their full path.
const (
	darwinPlutil   = "/usr/bin/plutil"
	darwinDiskutil = "/usr/sbin/diskutil"
	darwinDscl     = "/usr/bin/dscl"
	darwinProfiler = "/usr/sbin/system_profiler"

	darwinSoftwareUpdate        = "/Library/Preferences/com.apple.SoftwareUpdate.plist"
	darwinManagedSoftwareUpdate = "/Library/Managed Preferences/com.apple.SoftwareUpdate.plist"
)

var darwinBrewPrefixes = []string{"/opt/homebrew", "/usr/local"}

// darwinRun is output, keeping what a tool printed when it exits non-zero:
// spctl reports Gatekeeper off with exit code 1.
func darwinRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := output(ctx, CommandTimeout, name, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(out) > 0 && ctx.Err() == nil {
		return out, nil
	}
	return out, err
}

// darwinReadPlist gives a plist file as XML; binary ones go through plutil.
func darwinReadPlist(ctx context.Context, path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(b, []byte("bplist")) {
		return output(ctx, CommandTimeout, darwinPlutil, "-convert", "xml1", "-o", "-", path)
	}
	return b, nil
}

func software(ctx context.Context) (*Software, error) {
	var pkgs []Package
	found := false
	if out, err := output(ctx, SoftwareTimeout, darwinProfiler, "SPApplicationsDataType", "-json", "-detailLevel", "mini"); err == nil {
		if apps, err := darwinApps(out); err == nil {
			pkgs = append(pkgs, apps...)
			found = true
		}
	}
	for _, prefix := range darwinBrewPrefixes {
		if _, err := os.Stat(filepath.Join(prefix, "bin", "brew")); err != nil {
			continue
		}
		cellar := filepath.Join(prefix, "Cellar")
		if _, err := os.Stat(cellar); err != nil {
			continue
		}
		pkgs = append(pkgs, darwinCellar(os.DirFS(cellar))...)
		found = true
	}
	if !found {
		return nil, ErrUnavailable
	}
	return darwinSoftware(pkgs), nil
}

func updates(ctx context.Context) (*Updates, error) {
	plist, err := darwinReadPlist(ctx, darwinSoftwareUpdate)
	if err != nil {
		return nil, ErrUnavailable
	}
	version, _ := output(ctx, CommandTimeout, "/usr/bin/sw_vers", "-productVersion")
	u, err := darwinUpdates(plist, strings.TrimSpace(string(version)))
	if err != nil {
		return nil, ErrUnavailable
	}
	return u, nil
}

func security(ctx context.Context) (*Security, error) {
	s := &Security{Antivirus: []Antivirus{}}
	if out, err := darwinRun(ctx, "/usr/bin/csrutil", "status"); err == nil {
		s.SIP = darwinSIP(out)
	}
	if out, err := darwinRun(ctx, "/usr/sbin/spctl", "--status"); err == nil {
		s.Gatekeeper = darwinGatekeeper(out)
	}
	var best darwinXProtectInfo
	for _, bundle := range []string{
		"/Library/Apple/System/Library/CoreServices/XProtect.bundle",
		"/private/var/protected/xprotect/XProtect.bundle",
	} {
		path := filepath.Join(bundle, "Contents", "Info.plist")
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		info, err := darwinReadPlist(ctx, path)
		if err != nil {
			continue
		}
		if x, ok := darwinXProtect(info, st.ModTime()); ok &&
			(x.Version > best.Version || x.Version == best.Version && x.At.After(best.At)) {
			best = x
		}
	}
	if best.Version > 0 {
		at := best.At
		s.Antivirus = append(s.Antivirus, Antivirus{Name: "XProtect", Enabled: true, SignaturesAt: &at})
	}
	managed, _ := darwinReadPlist(ctx, darwinManagedSoftwareUpdate)
	local, _ := darwinReadPlist(ctx, darwinSoftwareUpdate)
	s.AutoUpdates = darwinAutoUpdates(managed, local)
	if s.SIP == nil && s.Gatekeeper == nil && len(s.Antivirus) == 0 && s.AutoUpdates == nil {
		return nil, ErrUnavailable
	}
	return s, nil
}

func firewall(ctx context.Context) (*Firewall, error) {
	const socketfilterfw = "/usr/libexec/ApplicationFirewall/socketfilterfw"
	alf, err := darwinRun(ctx, socketfilterfw, "--getglobalstate")
	if err != nil {
		alf = nil
	}
	var apps []byte
	if alf != nil {
		apps, _ = darwinRun(ctx, socketfilterfw, "--listapps")
	}
	pf, err := darwinRun(ctx, "/sbin/pfctl", "-s", "info")
	if err != nil {
		pf = nil
	}
	f := darwinFirewall(alf, apps, pf)
	if f == nil {
		return nil, ErrUnavailable
	}
	return f, nil
}

func encryption(ctx context.Context) (*Encryption, error) {
	fde, _ := darwinRun(ctx, "/usr/bin/fdesetup", "status")
	rootInfo, _ := output(ctx, CommandTimeout, darwinDiskutil, "info", "-plist", "/")
	apfs, _ := output(ctx, CommandTimeout, darwinDiskutil, "apfs", "list", "-plist")
	mounts := map[string]string{}
	if parts, err := disk.PartitionsWithContext(ctx, true); err == nil {
		for _, p := range parts {
			mounts[strings.TrimPrefix(p.Device, "/dev/")] = p.Mountpoint
		}
	}
	e := darwinEncryption(fde, rootInfo, apfs, mounts)
	if e == nil {
		return nil, ErrUnavailable
	}
	return e, nil
}

func accounts(ctx context.Context) (*Accounts, error) {
	users, err := output(ctx, CommandTimeout, darwinDscl, "-plist", ".", "-readall", "/Users",
		"RecordName", "UniqueID", "UserShell", "AuthenticationAuthority")
	if err != nil {
		return nil, ErrUnavailable
	}
	admins, _ := output(ctx, CommandTimeout, darwinDscl, "-plist", ".", "-read", "/Groups/admin", "GroupMembership")
	loginwindow, err := darwinReadPlist(ctx, "/Library/Preferences/com.apple.loginwindow.plist")
	if err != nil {
		loginwindow = nil
	}
	a, err := darwinAccounts(users, admins, loginwindow)
	if err != nil {
		return nil, ErrUnavailable
	}
	return a, nil
}

func disks(ctx context.Context) (*Disks, error) {
	list, err := output(ctx, CommandTimeout, darwinDiskutil, "list", "-plist", "physical")
	if err != nil {
		return nil, ErrUnavailable
	}
	whole, err := darwinWholeDisks(list)
	if err != nil {
		return nil, ErrUnavailable
	}
	profile, _ := output(ctx, CommandTimeout, darwinProfiler, "SPNVMeDataType", "SPSerialATADataType", "-json")
	serials, nvme := darwinSerials(profile)
	smartctl := darwinSmartctlPath()
	out := &Disks{Disks: []PhysicalDisk{}}
	for _, dev := range whole {
		info, err := output(ctx, CommandTimeout, darwinDiskutil, "info", "-plist", dev)
		if err != nil {
			continue
		}
		d, err := darwinDisk(info, nvme[dev])
		if err != nil {
			continue
		}
		d.Serial = serials[dev]
		if smartctl != "" {
			// -n standby leaves a sleeping drive asleep.
			if data, err := darwinRun(ctx, smartctl, "--json", "-a", "-n", "standby", "/dev/"+dev); err == nil {
				darwinSmartctl(&d, data)
			}
		}
		out.Disks = append(out.Disks, d)
	}
	if len(out.Disks) == 0 {
		return nil, ErrUnavailable
	}
	return out, nil
}

func darwinSmartctlPath() string {
	for _, p := range []string{"/opt/homebrew/sbin/smartctl", "/usr/local/sbin/smartctl", "/usr/local/bin/smartctl"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("smartctl"); err == nil {
		return p
	}
	return ""
}

// gopsutil reads Apple silicon's HID thermal sensors and Intel's SMC without
// cgo; neither gives fan speeds.
func sensors(ctx context.Context) (*Sensors, error) {
	stats, _ := gosensors.TemperaturesWithContext(ctx)
	list := darwinSensors(stats)
	if len(list) == 0 {
		return nil, ErrUnavailable
	}
	return &Sensors{Sensors: list}, nil
}
