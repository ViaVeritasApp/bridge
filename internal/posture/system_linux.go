//go:build linux

package posture

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	gsensors "github.com/shirou/gopsutil/v4/sensors"
)

func has(tool string) bool {
	_, err := exec.LookPath(tool)
	return err == nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// exitCode runs a command as output does and answers what it printed and its
// exit code; err only when it couldn't run or took too long.
func exitCode(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, int, error) {
	out, err := output(ctx, timeout, name, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return out, exit.ExitCode(), nil
	}
	if err != nil {
		return nil, -1, err
	}
	return out, 0, nil
}

// newest is the latest change among the files the patterns match.
func newest(patterns ...string) *time.Time {
	var last time.Time
	for _, p := range patterns {
		files, _ := filepath.Glob(p)
		for _, f := range files {
			if st, err := os.Stat(f); err == nil && st.ModTime().After(last) {
				last = st.ModTime()
			}
		}
	}
	if last.IsZero() {
		return nil
	}
	last = last.UTC()
	return &last
}

func software(ctx context.Context) (*Software, error) {
	var list []Package
	found := false
	if f, err := os.Open("/var/lib/dpkg/status"); err == nil {
		found = true
		list = append(list, parseDpkgStatus(f)...)
		_ = f.Close()
	}
	if has("rpm") && (exists("/var/lib/rpm") || exists("/usr/lib/sysimage/rpm")) {
		if out, err := output(ctx, SoftwareTimeout, "rpm", "-qa", "--queryformat", rpmQueryFormat); err == nil {
			found = true
			list = append(list, parseRPMList(out)...)
		}
	}
	if f, err := os.Open("/lib/apk/db/installed"); err == nil {
		found = true
		list = append(list, parseApkInstalled(f)...)
		_ = f.Close()
	}
	if descs, _ := filepath.Glob("/var/lib/pacman/local/*/desc"); len(descs) > 0 {
		found = true
		for _, d := range descs {
			if f, err := os.Open(d); err == nil {
				if p, ok := parsePacmanDesc(f); ok {
					list = append(list, p)
				}
				_ = f.Close()
			}
		}
	}
	if !found {
		return nil, ErrUnavailable
	}
	out := &Software{Software: tidyPackages(list)}
	if len(out.Software) > MaxSoftware {
		out.Software, out.Truncated = out.Software[:MaxSoftware], true
	}
	return out, nil
}

// updates asks the package manager what its cache holds, never letting it
// refresh: apt simulates, dnf, yum and zypper run cache-only, apk without the
// network, pacman compares against the sync databases it has.
func updates(ctx context.Context) (*Updates, error) {
	u := &Updates{RebootRequired: exists("/var/run/reboot-required") || exists("/run/reboot-required") || exists("/run/reboot-needed")}
	switch {
	case has("apt-get") && exists("/var/lib/dpkg/status"):
		out, err := output(ctx, CommandTimeout, "apt-get", "-s", "-o", "Debug::NoLocking=1", "upgrade")
		if err != nil {
			return nil, err
		}
		u.Source, u.Pending = "apt", parseAptSimulate(out)
		u.LastCheckedAt = newest("/var/lib/apt/periodic/update-success-stamp")
		if u.LastCheckedAt == nil {
			u.LastCheckedAt = newest("/var/lib/apt/lists/*Release", "/var/lib/apt/lists/*Packages*")
		}
	case has("dnf") || has("yum"):
		tool := "dnf"
		if !has("dnf") {
			tool = "yum"
		}
		out, code, err := exitCode(ctx, CommandTimeout, tool, "-C", "-q", "check-update")
		if err != nil {
			return nil, err
		}
		if code != 0 && code != 100 {
			return nil, ErrUnavailable // no cache yet
		}
		u.Source, u.Pending = tool, parseDnfCheckUpdate(out)
		if sec, code, err := exitCode(ctx, CommandTimeout, tool, "-C", "-q", "check-update", "--security"); err == nil && (code == 0 || code == 100) {
			markSecurity(u.Pending, parseDnfCheckUpdate(sec))
		}
		if tool == "dnf" {
			if _, code, err := exitCode(ctx, CommandTimeout, "dnf", "-C", "-q", "needs-restarting", "-r"); err == nil && code == 1 {
				u.RebootRequired = true
			}
		} else if has("needs-restarting") {
			if _, code, err := exitCode(ctx, CommandTimeout, "needs-restarting", "-r"); err == nil && code == 1 {
				u.RebootRequired = true
			}
		}
		u.LastCheckedAt = newest("/var/cache/dnf/*/repodata/repomd.xml", "/var/cache/libdnf5/*/repodata/repomd.xml",
			"/var/cache/yum/*/*/*/repomd.xml")
	case has("zypper"):
		zyp := []string{"--non-interactive", "--no-refresh", "--xmlout"}
		out, code, err := exitCode(ctx, CommandTimeout, "zypper", append(zyp, "list-updates")...)
		if err != nil {
			return nil, err
		}
		pending, perr := parseZypperUpdates(out, false)
		if code != 0 || perr != nil {
			return nil, ErrUnavailable
		}
		// list-patches answers 100 when patches are needed, 101 when security ones are.
		if out, code, err := exitCode(ctx, CommandTimeout, "zypper", append(zyp, "list-patches", "--category", "security")...); err == nil && (code == 0 || code == 100 || code == 101) {
			if patches, err := parseZypperUpdates(out, true); err == nil {
				pending = append(pending, patches...)
			}
		}
		u.Source, u.Pending = "zypper", tidyPending(pending)
		u.LastCheckedAt = newest("/var/cache/zypp/raw/*/repodata/repomd.xml")
	case has("apk"):
		out, err := output(ctx, CommandTimeout, "apk", "--no-network", "version", "-l", "<")
		if err != nil {
			return nil, err
		}
		u.Source, u.Pending = "apk", parseApkVersion(out)
		u.LastCheckedAt = newest("/var/cache/apk/APKINDEX.*.tar.gz", "/etc/apk/cache/APKINDEX.*.tar.gz")
	case has("pacman"):
		u.LastCheckedAt = newest("/var/lib/pacman/sync/*.db")
		if u.LastCheckedAt == nil {
			return nil, ErrUnavailable
		}
		// -Qu reads the sync databases already on disk; it answers 1 when nothing is newer.
		out, code, err := exitCode(ctx, CommandTimeout, "pacman", "-Qu")
		if err != nil || code > 1 {
			return nil, ErrUnavailable
		}
		u.Source, u.Pending = "pacman", parsePacmanQu(out)
	default:
		return nil, ErrUnavailable
	}
	if len(u.Pending) > MaxPending {
		u.Pending, u.Truncated = u.Pending[:MaxPending], true
	}
	return u, nil
}

func security(ctx context.Context) (*Security, error) {
	s := &Security{Antivirus: []Antivirus{}}
	if av := clamav(); av != nil {
		s.Antivirus = append(s.Antivirus, *av)
	}
	s.SELinux = selinux(ctx)
	s.AppArmor = apparmor(ctx)
	s.SecureBoot = secureBoot(ctx)
	s.AutoUpdates = autoUpdates(ctx)
	return s, nil
}

// clamav is ClamAV when its daemon is installed: on while clamd runs, its
// signatures as old as its newest database. A scanner run by hand isn't listed.
func clamav() *Antivirus {
	if !has("clamd") && !exists("/usr/sbin/clamd") {
		return nil
	}
	av := &Antivirus{Name: "ClamAV", Enabled: running("clamd")}
	av.SignaturesAt = newest("/var/lib/clamav/*.cvd", "/var/lib/clamav/*.cld", "/var/clamav/*.cvd", "/var/clamav/*.cld")
	return av
}

// running reports whether a process of that name runs.
func running(name string) bool {
	comms, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, c := range comms {
		if b, err := os.ReadFile(c); err == nil && strings.TrimSpace(string(b)) == name {
			return true
		}
	}
	return false
}

func selinux(ctx context.Context) string {
	if b, err := os.ReadFile("/sys/fs/selinux/enforce"); err == nil {
		if strings.TrimSpace(string(b)) == "1" {
			return "enforcing"
		}
		return "permissive"
	}
	if has("getenforce") {
		if out, err := output(ctx, CommandTimeout, "getenforce"); err == nil {
			switch mode := strings.ToLower(strings.TrimSpace(string(out))); mode {
			case "enforcing", "permissive", "disabled":
				return mode
			}
		}
	}
	if exists("/etc/selinux/config") {
		return "disabled"
	}
	return ""
}

func apparmor(ctx context.Context) *bool {
	if b, err := os.ReadFile("/sys/module/apparmor/parameters/enabled"); err == nil {
		on := strings.TrimSpace(string(b)) == "Y"
		return &on
	}
	if has("aa-status") {
		if _, code, err := exitCode(ctx, CommandTimeout, "aa-status", "--enabled"); err == nil && code <= 1 {
			on := code == 0
			return &on
		}
	}
	return nil
}

// secureBoot reads the firmware's SecureBoot variable (4 bytes of attributes,
// then the value). Without UEFI it can't be told.
func secureBoot(ctx context.Context) *bool {
	if !exists("/sys/firmware/efi") {
		return nil
	}
	if b, err := os.ReadFile("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"); err == nil && len(b) >= 5 {
		on := b[4] == 1
		return &on
	}
	if has("mokutil") {
		if out, _, err := exitCode(ctx, CommandTimeout, "mokutil", "--sb-state"); err == nil {
			text := strings.ToLower(string(out))
			switch {
			case strings.Contains(text, "secureboot enabled"):
				on := true
				return &on
			case strings.Contains(text, "secureboot disabled"):
				on := false
				return &on
			}
		}
	}
	off := false
	return &off
}

// autoUpdates is whether updates install by themselves: unattended-upgrades
// on Debian and Ubuntu, dnf-automatic or yum-cron set to apply them.
func autoUpdates(ctx context.Context) *bool {
	yes := func(v bool) *bool { return &v }
	switch {
	case has("apt-config"):
		if !has("unattended-upgrade") && !exists("/usr/bin/unattended-upgrade") {
			return yes(false)
		}
		out, err := output(ctx, CommandTimeout, "apt-config", "dump")
		if err != nil {
			return nil
		}
		return yes(parseAptUnattended(out))
	case has("dnf"):
		if unitEnabled(ctx, "dnf-automatic-install.timer") {
			return yes(true)
		}
		if unitEnabled(ctx, "dnf-automatic.timer") || unitEnabled(ctx, "dnf5-automatic.timer") {
			return yes(applyUpdates("/etc/dnf/automatic.conf"))
		}
		return yes(false)
	case has("yum"):
		if unitEnabled(ctx, "yum-cron.service") {
			return yes(applyUpdates("/etc/yum/yum-cron.conf"))
		}
		return yes(false)
	}
	return nil
}

func unitEnabled(ctx context.Context, unit string) bool {
	if !has("systemctl") {
		return false
	}
	out, err := output(ctx, CommandTimeout, "systemctl", "is-enabled", unit)
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "enabled")
}

func applyUpdates(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return parseApplyUpdates(f)
}

// firewall names what filters: ufw or firewalld when they run, else nftables
// or iptables when their input chain drops or holds rules.
func firewall(ctx context.Context) (*Firewall, error) {
	var nftOK, nftOn, iptOK, iptOn bool
	var nftRules, iptRules int
	if has("nft") {
		if out, err := output(ctx, CommandTimeout, "nft", "-j", "list", "ruleset"); err == nil {
			if on, n, err := parseNftRuleset(out); err == nil {
				nftOK, nftOn, nftRules = true, on, n
			}
		}
	}
	if has("iptables") {
		if out, err := output(ctx, CommandTimeout, "iptables", "-S"); err == nil {
			iptOK = true
			iptOn, iptRules = parseIptablesS(out)
		}
	}
	count := func(n int) *int { return &n }
	var rules *int
	switch {
	case nftOK:
		rules = count(nftRules)
	case iptOK:
		rules = count(iptRules)
	}

	ufw, firewalld := has("ufw"), has("firewall-cmd")
	if ufw {
		if out, err := output(ctx, CommandTimeout, "ufw", "status"); err == nil {
			if active, n := parseUfwStatus(out); active {
				return &Firewall{Enabled: true, Product: "ufw", RulesCount: count(n)}, nil
			}
		}
	}
	if firewalld {
		if out, _, err := exitCode(ctx, CommandTimeout, "firewall-cmd", "--state"); err == nil && strings.TrimSpace(string(out)) == "running" {
			return &Firewall{Enabled: true, Product: "firewalld", RulesCount: rules}, nil
		}
	}
	switch {
	case nftOn:
		return &Firewall{Enabled: true, Product: "nftables", RulesCount: rules}, nil
	case iptOn:
		return &Firewall{Enabled: true, Product: "iptables", RulesCount: count(iptRules)}, nil
	case ufw:
		return &Firewall{Product: "ufw", RulesCount: rules}, nil
	case firewalld:
		return &Firewall{Product: "firewalld", RulesCount: rules}, nil
	case nftOK:
		return &Firewall{Product: "nftables", RulesCount: rules}, nil
	case iptOK:
		return &Firewall{Product: "iptables", RulesCount: rules}, nil
	}
	return nil, ErrUnavailable
}

func encryption(ctx context.Context) (*Encryption, error) {
	if !has("lsblk") {
		return nil, ErrUnavailable
	}
	out, err := output(ctx, CommandTimeout, "lsblk", "-J", "-l", "-o", "NAME,TYPE,FSTYPE,PKNAME,MOUNTPOINTS")
	if err != nil {
		// util-linux before 2.37 has only MOUNTPOINT.
		out, err = output(ctx, CommandTimeout, "lsblk", "-J", "-l", "-o", "NAME,TYPE,FSTYPE,PKNAME,MOUNTPOINT")
	}
	if err != nil {
		return nil, err
	}
	vols, err := parseLsblkVolumes(out)
	if err != nil {
		return nil, err
	}
	if len(vols) == 0 {
		return nil, ErrUnavailable
	}
	return &Encryption{Volumes: vols}, nil
}

func accounts(_ context.Context) (*Accounts, error) {
	pf, err := os.Open("/etc/passwd")
	if err != nil {
		return nil, ErrUnavailable
	}
	passwd := parsePasswd(pf)
	_ = pf.Close()
	var shadow map[string]shadowEntry
	if f, err := os.Open("/etc/shadow"); err == nil {
		shadow = parseShadow(f)
		_ = f.Close()
	}
	groups := map[string]groupEntry{}
	if f, err := os.Open("/etc/group"); err == nil {
		groups = parseGroup(f)
		_ = f.Close()
	}
	uidMin := 1000
	if f, err := os.Open("/etc/login.defs"); err == nil {
		uidMin = parseLoginDefsUIDMin(f)
		_ = f.Close()
	}
	acc := linuxAccounts(passwd, shadow, groups, uidMin, time.Now())
	if f, err := os.Open("/var/log/lastlog"); err == nil {
		for i := range acc.Accounts {
			if uid, err := strconv.Atoi(acc.Accounts[i].UID); err == nil {
				acc.Accounts[i].LastLogin = lastlogAt(f, uid)
			}
		}
		_ = f.Close()
	}
	return acc, nil
}

// disks lists the physical disks; with smartctl, their health too. A disk
// that sleeps is left asleep (-n standby) and goes without SMART this time.
func disks(ctx context.Context) (*Disks, error) {
	if !has("lsblk") {
		return nil, ErrUnavailable
	}
	out, err := output(ctx, CommandTimeout, "lsblk", "-J", "-b", "-d", "-o", "NAME,MODEL,SERIAL,SIZE,ROTA,TRAN,TYPE")
	if err != nil {
		return nil, err
	}
	list, err := parseLsblkDisks(out)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrUnavailable
	}
	if has("smartctl") {
		for i := range list {
			// smartctl's exit code is a bitmask of findings and still comes with its report.
			b, _ := output(ctx, CommandTimeout, "smartctl", "--json", "-a", "-n", "standby", list[i].Device)
			list[i].SMART = smartctlReport(bytes.TrimSpace(b))
		}
	}
	return &Disks{Disks: list}, nil
}

func sensors(ctx context.Context) (*Sensors, error) {
	temps, err := gsensors.TemperaturesWithContext(ctx)
	var list []Sensor
	for _, t := range temps {
		s := Sensor{Name: t.SensorKey, Kind: "temperature", Value: math.Round(t.Temperature*10) / 10}
		if t.High > 0 {
			h := t.High
			s.High = &h
		}
		if t.Critical > 0 {
			c := t.Critical
			s.Critical = &c
		}
		list = append(list, s)
	}
	list = append(list, hwmonFans("/sys/class/hwmon")...)
	if len(list) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, ErrUnavailable
	}
	slices.SortFunc(list, func(a, b Sensor) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name)) })
	return &Sensors{Sensors: list}, nil
}
