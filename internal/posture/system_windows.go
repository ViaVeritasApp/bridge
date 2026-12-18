//go:build windows

package posture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// The Uninstall keys of the 64-bit view and of 32-bit programs.
var winUninstallKeys = []string{
	`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`,
	`SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`,
}

func software(ctx context.Context) (*Software, error) {
	var entries []winUninstallEntry
	opened := false
	for _, path := range winUninstallKeys {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
		if err != nil {
			continue
		}
		opened = true
		names, _ := k.ReadSubKeyNames(-1)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				k.Close()
				return nil, err
			}
			if e, ok := winUninstallValues(k, name); ok {
				entries = append(entries, e)
			}
		}
		k.Close()
	}
	if !opened {
		return nil, ErrUnavailable
	}
	return winSoftware(entries), nil
}

func winUninstallValues(parent registry.Key, name string) (winUninstallEntry, bool) {
	k, err := registry.OpenKey(parent, name, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return winUninstallEntry{}, false
	}
	defer k.Close()
	str := func(v string) string { s, _, _ := k.GetStringValue(v); return s }
	num := func(v string) uint64 { n, _, _ := k.GetIntegerValue(v); return n }
	return winUninstallEntry{
		DisplayName:      str("DisplayName"),
		DisplayVersion:   str("DisplayVersion"),
		Publisher:        str("Publisher"),
		ParentKeyName:    str("ParentKeyName"),
		ReleaseType:      str("ReleaseType"),
		SystemComponent:  num("SystemComponent"),
		WindowsInstaller: num("WindowsInstaller"),
	}, true
}

func winRegistryDWORD(path, value string) (uint64, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return 0, false
	}
	defer k.Close()
	n, _, err := k.GetIntegerValue(value)
	return n, err == nil
}

func security(ctx context.Context) (*Security, error) {
	out := &Security{Antivirus: winAntiviruses(ctx)}
	if n, ok := winRegistryDWORD(`SYSTEM\CurrentControlSet\Control\SecureBoot\State`, "UEFISecureBootEnabled"); ok {
		on := n == 1
		out.SecureBoot = &on
	}
	// Policy turns automatic updates off with NoAutoUpdate=1 or AUOptions=1
	// (never check); without a policy they are on.
	const au = `SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU`
	on := true
	if n, ok := winRegistryDWORD(au, "NoAutoUpdate"); ok && n == 1 {
		on = false
	}
	if n, ok := winRegistryDWORD(au, "AUOptions"); ok && n == 1 {
		on = false
	}
	out.AutoUpdates = &on
	return out, nil
}

// winAntiviruses is what Security Center registered; Windows Server has no
// Security Center, and there Defender is asked itself. Nil when neither answers.
func winAntiviruses(ctx context.Context) []Antivirus {
	products, err := winQuery[winAntiVirusProduct](ctx, winSecurityCtr,
		"SELECT displayName, productState, pathToSignedProductExe FROM AntiVirusProduct")
	if err != nil || len(products) == 0 {
		status, derr := winDefenderStatus(ctx)
		if derr != nil {
			if err == nil {
				return []Antivirus{}
			}
			return nil
		}
		return []Antivirus{winDefender(*status)}
	}
	out := make([]Antivirus, 0, len(products))
	for _, p := range products {
		av := winAntivirus(p)
		if p.isDefender() {
			if status, err := winDefenderStatus(ctx); err == nil {
				av.SignaturesAt = winDefender(*status).SignaturesAt
			}
		}
		out = append(out, av)
	}
	return out
}

func winDefenderStatus(ctx context.Context) (*winMpStatus, error) {
	rows, err := winQuery[winMpStatus](ctx, winDefenderNS, "SELECT * FROM MSFT_MpComputerStatus")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrUnavailable
	}
	return &rows[0], nil
}

// The firewall's profiles, by NET_FW_PROFILE_TYPE2.
var winFirewallProfiles = []struct {
	bit  int32
	name string
}{{1, "Domain"}, {2, "Private"}, {4, "Public"}}

// firewall reads the state in force (Group Policy included) from
// HNetCfg.FwPolicy2; MSFT_NetFirewallProfile only knows the local settings,
// and is the fallback.
func firewall(ctx context.Context) (*Firewall, error) {
	type state struct {
		profiles []FirewallProfile
		rules    *int
	}
	s, err := winCOM(ctx, CommandTimeout, func() (state, error) {
		policy, err := winCreate("HNetCfg.FwPolicy2")
		if err != nil {
			return state{}, err
		}
		defer policy.Release()
		var st state
		for _, p := range winFirewallProfiles {
			enabled, ok := winBool(policy, "FirewallEnabled", p.bit)
			if !ok {
				return state{}, fmt.Errorf("posture: firewall profile %s unreadable", p.name)
			}
			fp := FirewallProfile{Name: p.name, Enabled: enabled}
			if action, ok := winInt(policy, "DefaultInboundAction", p.bit); ok {
				fp.DefaultInbound = winFirewallAction(action)
			}
			st.profiles = append(st.profiles, fp)
		}
		if rules, v, err := winDispatch(policy, "Rules"); err == nil {
			if n, ok := winInt(rules, "Count"); ok {
				c := int(n)
				st.rules = &c
			}
			v.Clear()
		}
		return st, nil
	})
	if err == nil {
		return winFirewall(s.profiles, s.rules), nil
	}
	rows, werr := winQuery[winFirewallProfileRow](ctx, winFirewallNS,
		"SELECT Name, Enabled, DefaultInboundAction FROM MSFT_NetFirewallProfile")
	if werr != nil || len(rows) == 0 {
		return nil, errors.Join(err, werr)
	}
	profiles := make([]FirewallProfile, 0, len(rows))
	for _, r := range rows {
		profiles = append(profiles, winFirewallProfile(r))
	}
	return winFirewall(profiles, nil), nil
}

func winSystemDrive() string {
	if d := os.Getenv("SystemDrive"); d != "" {
		return d
	}
	return "C:"
}

func encryption(ctx context.Context) (*Encryption, error) {
	systemDrive := winSystemDrive()
	out := &Encryption{Volumes: []EncryptedVolume{}}
	vols, err := winQuery[winEncryptableVolume](ctx, winBitLockerNS, "SELECT * FROM Win32_EncryptableVolume")
	if err == nil {
		for _, v := range vols {
			if ev := winBitLockerVolume(v, systemDrive); ev != nil {
				out.Volumes = append(out.Volumes, *ev)
			}
		}
		return out, nil
	}
	// Without BitLocker (Windows Home) nothing can encrypt a fixed volume.
	plain, perr := winQuery[winVolumeRow](ctx, winCIMV2, "SELECT DeviceID, DriveLetter FROM Win32_Volume WHERE DriveType=3")
	if perr != nil {
		return nil, ErrUnavailable
	}
	for _, v := range plain {
		if ev := winPlainVolume(v, systemDrive); ev != nil {
			out.Volumes = append(out.Volumes, *ev)
		}
	}
	return out, nil
}

func disks(ctx context.Context) (*Disks, error) {
	drives, err := winQuery[winDiskDriveRow](ctx, winCIMV2,
		"SELECT DeviceID, Index, Model, SerialNumber, Size, InterfaceType, PNPDeviceID FROM Win32_DiskDrive")
	if err != nil {
		return nil, err
	}
	if len(drives) == 0 {
		return nil, ErrUnavailable
	}
	physical := map[string]winPhysicalDiskRow{}
	if rows, err := winQuery[winPhysicalDiskRow](ctx, winStorageNS,
		"SELECT DeviceId, MediaType, BusType, HealthStatus FROM MSFT_PhysicalDisk"); err == nil {
		for _, r := range rows {
			physical[r.DeviceId] = r
		}
	}
	reliability := map[string]winReliabilityRow{}
	if rows, err := winQuery[winReliabilityRow](ctx, winStorageNS,
		"SELECT DeviceId, Temperature, Wear, PowerOnHours FROM MSFT_StorageReliabilityCounter"); err == nil {
		for _, r := range rows {
			reliability[r.DeviceId] = r
		}
	}
	predictions, _ := winQuery[winFailurePredictRow](ctx, winWMINamespace,
		"SELECT InstanceName, PredictFailure, Active FROM MSStorageDriver_FailurePredictStatus")
	smartctl := winSmartctlPath()

	out := &Disks{Disks: make([]PhysicalDisk, 0, len(drives))}
	for _, d := range drives {
		id := strconv.FormatUint(uint64(d.Index), 10)
		disk := PhysicalDisk{
			Device: d.DeviceID,
			Model:  strings.TrimSpace(d.Model),
			Serial: strings.TrimSpace(d.SerialNumber),
			Size:   d.Size,
		}
		if disk.Device == "" {
			disk.Device = `\\.\PHYSICALDRIVE` + id
		}
		var phys *winPhysicalDiskRow
		if p, ok := physical[id]; ok {
			phys = &p
			disk.Type = winDiskType(p.MediaType, p.BusType)
		}
		var predict *winFailurePredictRow
		for i := range predictions {
			if predictions[i].Active && winPNPMatches(predictions[i].InstanceName, d.PNPDeviceID) {
				predict = &predictions[i]
				break
			}
		}
		var rel *winReliabilityRow
		if r, ok := reliability[id]; ok {
			rel = &r
		}
		disk.SMART = winDiskSMART(predict, phys, rel)
		if smartctl != "" {
			// smartctl's exit code is a bitmask of findings: its JSON is read
			// whatever the code. A sleeping disk is left asleep.
			args := []string{"-j", "-n", "standby", "-H", "-A"}
			if disk.Type == "nvme" {
				args = append(args, "-d", "nvme")
			}
			b, _ := output(ctx, CommandTimeout, smartctl, append(args, "/dev/pd"+id)...)
			if s := winSmartctl(b); s != nil {
				disk.SMART = s
			}
		}
		out.Disks = append(out.Disks, disk)
	}
	return out, nil
}

func winSmartctlPath() string {
	if p, err := exec.LookPath("smartctl"); err == nil {
		return p
	}
	for _, dir := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, "smartmontools", "bin", "smartctl.exe")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func sensors(ctx context.Context) (*Sensors, error) {
	rows, err := winQuery[winThermalRow](ctx, winWMINamespace,
		"SELECT InstanceName, CurrentTemperature, CriticalTripPoint FROM MSAcpi_ThermalZoneTemperature")
	if err != nil {
		return nil, ErrUnavailable
	}
	out := &Sensors{Sensors: []Sensor{}}
	for _, r := range rows {
		if s, ok := winThermalSensor(r); ok {
			out.Sensors = append(out.Sensors, s)
		}
	}
	if len(out.Sensors) == 0 {
		return nil, ErrUnavailable
	}
	return out, nil
}
