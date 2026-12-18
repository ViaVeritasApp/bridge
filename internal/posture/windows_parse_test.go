package posture

import (
	"fmt"
	"testing"
	"time"
)

func winPtr[T any](v T) *T { return &v }

func TestWinPackage(t *testing.T) {
	tests := []struct {
		name string
		in   winUninstallEntry
		want *Package
	}{
		{"registry", winUninstallEntry{DisplayName: " 7-Zip 23.01 (x64) ", DisplayVersion: "23.01", Publisher: "Igor Pavlov"},
			&Package{Name: "7-Zip 23.01 (x64)", Version: "23.01", Source: "registry", Publisher: "Igor Pavlov"}},
		{"msi", winUninstallEntry{DisplayName: "Microsoft Visual C++ 2022", DisplayVersion: "14.38", WindowsInstaller: 1},
			&Package{Name: "Microsoft Visual C++ 2022", Version: "14.38", Source: "msi"}},
		{"no name", winUninstallEntry{DisplayVersion: "1.0"}, nil},
		{"system component", winUninstallEntry{DisplayName: "Hidden", SystemComponent: 1}, nil},
		{"update of a parent", winUninstallEntry{DisplayName: "Update for Office", ParentKeyName: "Office16"}, nil},
		{"hotfix", winUninstallEntry{DisplayName: "Hotfix 1", ReleaseType: "Hotfix"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := winPackage(tt.in)
			if tt.want == nil {
				if ok {
					t.Fatalf("kept %+v", got)
				}
				return
			}
			if !ok || got != *tt.want {
				t.Fatalf("got %+v %v, want %+v", got, ok, *tt.want)
			}
		})
	}
}

func TestWinSoftware(t *testing.T) {
	got := winSoftware([]winUninstallEntry{
		{DisplayName: "zlib", DisplayVersion: "1"},
		{DisplayName: "Alpha", DisplayVersion: "2"},
		{DisplayName: "alpha", DisplayVersion: "2"},
		{DisplayName: "Alpha", DisplayVersion: "1"},
		{DisplayName: "", DisplayVersion: "3"},
	})
	want := []string{"Alpha 1", "Alpha 2", "zlib 1"}
	if len(got.Software) != len(want) || got.Truncated {
		t.Fatalf("got %+v", got)
	}
	for i, p := range got.Software {
		if p.Name+" "+p.Version != want[i] {
			t.Fatalf("at %d got %q, want %q", i, p.Name+" "+p.Version, want[i])
		}
	}

	many := make([]winUninstallEntry, MaxSoftware+5)
	for i := range many {
		many[i] = winUninstallEntry{DisplayName: fmt.Sprintf("app %05d", i)}
	}
	if s := winSoftware(many); len(s.Software) != MaxSoftware || !s.Truncated {
		t.Fatalf("got %d truncated=%v", len(s.Software), s.Truncated)
	}
}

func TestWinPendingUpdate(t *testing.T) {
	tests := []struct {
		name string
		in   winUpdateRow
		want PendingUpdate
	}{
		{"severity", winUpdateRow{Title: "2026-12 Cumulative Update", MsrcSeverity: "Critical", KBs: []string{"5034441"}},
			PendingUpdate{Name: "2026-12 Cumulative Update", To: "KB5034441", Security: true}},
		{"security category id", winUpdateRow{Title: "x", CategoryIDs: []string{"0FA1201D-4330-4FA8-8AE9-B877473B6441"}},
			PendingUpdate{Name: "x", Security: true}},
		{"critical category id", winUpdateRow{Title: "x", CategoryIDs: []string{"e6cf1350-c01b-414d-a61f-263d14d133b4"}},
			PendingUpdate{Name: "x", Security: true}},
		{"category name", winUpdateRow{Title: "x", CategoryNames: []string{"Security Updates"}},
			PendingUpdate{Name: "x", Security: true}},
		{"driver", winUpdateRow{Title: "Intel - Display", CategoryIDs: []string{"ebfc1fc5-71a4-4f7b-9aca-3b9a503104a0"}, CategoryNames: []string{"Drivers"}, KBs: []string{"", "KB123"}},
			PendingUpdate{Name: "Intel - Display", To: "KB123"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := winPendingUpdate(tt.in); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestWinUpdates(t *testing.T) {
	rows := make([]winUpdateRow, MaxPending+1)
	got := winUpdates(rows, true, nil)
	if got.Source != "windows_update" || !got.RebootRequired || len(got.Pending) != MaxPending || !got.Truncated {
		t.Fatalf("got source=%s reboot=%v n=%d truncated=%v", got.Source, got.RebootRequired, len(got.Pending), got.Truncated)
	}
	if got := winUpdates(nil, false, nil); got.Pending == nil || got.Truncated {
		t.Fatalf("got %+v", got)
	}
}

func TestWinOLEDate(t *testing.T) {
	tests := []struct {
		in   float64
		want time.Time
		ok   bool
	}{
		{0, time.Time{}, false},
		{-1, time.Time{}, false},
		{1, time.Date(1899, 12, 31, 0, 0, 0, 0, time.UTC), true},
		{46008.5, time.Date(2025, 12, 17, 12, 0, 0, 0, time.UTC), true},
		{46008.25, time.Date(2025, 12, 17, 6, 0, 0, 0, time.UTC), true},
	}
	for _, tt := range tests {
		got, ok := winOLEDate(tt.in)
		if ok != tt.ok || !got.Equal(tt.want) {
			t.Errorf("winOLEDate(%v) = %v %v, want %v %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestWinCIMDatetime(t *testing.T) {
	tests := []struct {
		in   string
		want time.Time
		ok   bool
	}{
		{"20261216103000.000000+000", time.Date(2026, 12, 16, 10, 30, 0, 0, time.UTC), true},
		{"20261216103000.500000+120", time.Date(2026, 12, 16, 8, 30, 0, 500e6, time.UTC), true},
		{"20261216103000.000000-300", time.Date(2026, 12, 16, 15, 30, 0, 0, time.UTC), true},
		{"**************.******+***", time.Time{}, false},
		{"16010101000000.000000+000", time.Time{}, false},
		{"", time.Time{}, false},
		{"20261216103000.000000x000", time.Time{}, false},
	}
	for _, tt := range tests {
		got, ok := winCIMDatetime(tt.in)
		if ok != tt.ok || !got.Equal(tt.want) {
			t.Errorf("winCIMDatetime(%q) = %v %v, want %v %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestWinAntivirus(t *testing.T) {
	tests := []struct {
		state            uint32
		enabled, current bool
	}{
		{0x061100, true, true},   // 397568: on, up to date
		{0x061110, true, false},  // 397584: on, out of date
		{0x060100, false, true},  // 393472: off, up to date
		{0x041000, true, true},   // 266240
		{0x060110, false, false}, // off, out of date
	}
	for _, tt := range tests {
		av := winAntivirus(winAntiVirusProduct{DisplayName: " Windows Defender ", ProductState: tt.state})
		if av.Name != "Windows Defender" || av.Enabled != tt.enabled || av.UpToDate == nil || *av.UpToDate != tt.current {
			t.Errorf("state %#x: got %+v", tt.state, av)
		}
	}
	if !(winAntiVirusProduct{PathToSignedProductExe: "windowsdefender://"}).isDefender() {
		t.Error("windowsdefender:// isn't Defender")
	}
	if (winAntiVirusProduct{PathToSignedProductExe: `C:\Program Files\Other\av.exe`}).isDefender() {
		t.Error("another product is Defender")
	}
}

func TestWinDefender(t *testing.T) {
	tests := []struct {
		name    string
		in      winMpStatus
		enabled bool
		current *bool
		sigs    bool
	}{
		{"on and current", winMpStatus{AntivirusEnabled: true, RealTimeProtectionEnabled: true, AntivirusSignatureAge: winPtr[uint32](1),
			AntivirusSignatureLastUpdated: "20261216103000.000000+000"}, true, winPtr(true), true},
		{"real-time off", winMpStatus{AntivirusEnabled: true, AntivirusSignatureAge: winPtr[uint32](9)}, false, winPtr(false), false},
		{"out-of-date flag wins", winMpStatus{AntivirusEnabled: true, RealTimeProtectionEnabled: true, AntivirusSignatureAge: winPtr[uint32](1),
			DefenderSignaturesOutOfDate: winPtr(true)}, true, winPtr(false), false},
		{"never updated", winMpStatus{AntivirusSignatureAge: winPtr[uint32](65535)}, false, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			av := winDefender(tt.in)
			if av.Enabled != tt.enabled || (av.SignaturesAt != nil) != tt.sigs {
				t.Fatalf("got %+v", av)
			}
			if (av.UpToDate == nil) != (tt.current == nil) || (av.UpToDate != nil && *av.UpToDate != *tt.current) {
				t.Fatalf("up to date %v, want %v", av.UpToDate, tt.current)
			}
		})
	}
}

func TestWinFirewall(t *testing.T) {
	profiles := []FirewallProfile{
		winFirewallProfile(winFirewallProfileRow{Name: "Domain", Enabled: 1, DefaultInboundAction: 0}),
		winFirewallProfile(winFirewallProfileRow{Name: "Private", Enabled: 2, DefaultInboundAction: 4}),
		winFirewallProfile(winFirewallProfileRow{Name: "Public", Enabled: 1, DefaultInboundAction: 2}),
	}
	want := []FirewallProfile{
		{Name: "Domain", Enabled: true, DefaultInbound: "block"},
		{Name: "Private", Enabled: true, DefaultInbound: "block"},
		{Name: "Public", Enabled: true, DefaultInbound: "allow"},
	}
	for i := range want {
		if profiles[i] != want[i] {
			t.Fatalf("profile %d: got %+v, want %+v", i, profiles[i], want[i])
		}
	}
	if fw := winFirewall(profiles, winPtr(12)); !fw.Enabled || fw.Product != "windows" || *fw.RulesCount != 12 {
		t.Fatalf("got %+v", fw)
	}
	off := append(profiles, winFirewallProfile(winFirewallProfileRow{Name: "Extra", Enabled: 0}))
	if fw := winFirewall(off, nil); fw.Enabled {
		t.Fatal("a profile off leaves the firewall on")
	}
	if fw := winFirewall(nil, nil); fw.Enabled {
		t.Fatal("no profiles reads as on")
	}
	if winFirewallAction(0) != "block" || winFirewallAction(1) != "allow" {
		t.Fatal("NET_FW_ACTION misread")
	}
}

func TestWinBitLockerVolume(t *testing.T) {
	tests := []struct {
		name string
		in   winEncryptableVolume
		want *EncryptedVolume
	}{
		{"system on", winEncryptableVolume{DeviceID: `\\?\Volume{a}\`, DriveLetter: "C:", ProtectionStatus: 1, ConversionStatus: winPtr[uint32](1), EncryptionMethod: 6, VolumeType: winPtr[uint32](0)},
			&EncryptedVolume{Volume: `\\?\Volume{a}\`, Mount: `C:\`, System: true, Encrypted: true, Method: "bitlocker", ProtectionOn: winPtr(true)}},
		{"suspended", winEncryptableVolume{DeviceID: "v", DriveLetter: "D:", ProtectionStatus: 0, ConversionStatus: winPtr[uint32](1), VolumeType: winPtr[uint32](1)},
			&EncryptedVolume{Volume: "v", Mount: `D:\`, Encrypted: true, Method: "bitlocker", ProtectionOn: winPtr(false)}},
		{"encrypting", winEncryptableVolume{DeviceID: "v", DriveLetter: "D:", ProtectionStatus: 2, ConversionStatus: winPtr[uint32](2)},
			&EncryptedVolume{Volume: "v", Mount: `D:\`, Encrypted: true, Method: "bitlocker"}},
		{"decrypting", winEncryptableVolume{DeviceID: "v", DriveLetter: "D:", ConversionStatus: winPtr[uint32](3)},
			&EncryptedVolume{Volume: "v", Mount: `D:\`}},
		{"plain, by system drive", winEncryptableVolume{DriveLetter: "c:", ConversionStatus: winPtr[uint32](0)},
			&EncryptedVolume{Volume: "c:", Mount: `c:\`, System: true}},
		{"old Windows, no conversion status", winEncryptableVolume{DeviceID: "v", DriveLetter: "E:", ProtectionStatus: 1, EncryptionMethod: 4},
			&EncryptedVolume{Volume: "v", Mount: `E:\`, Encrypted: true, Method: "bitlocker", ProtectionOn: winPtr(true)}},
		{"no drive letter", winEncryptableVolume{DeviceID: "v"}, nil},
		{"removable", winEncryptableVolume{DeviceID: "v", DriveLetter: "F:", VolumeType: winPtr[uint32](2)}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := winBitLockerVolume(tt.in, "C:")
			if !sameVolume(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
	if got := winPlainVolume(winVolumeRow{DeviceID: "v", DriveLetter: "C:"}, `C:\`); !sameVolume(got, &EncryptedVolume{Volume: "v", Mount: `C:\`, System: true}) {
		t.Fatalf("plain volume: got %+v", got)
	}
	if winPlainVolume(winVolumeRow{DeviceID: "v"}, "C:") != nil {
		t.Fatal("a volume without a letter is kept")
	}
}

func sameVolume(a, b *EncryptedVolume) bool {
	if a == nil || b == nil {
		return a == b
	}
	if (a.ProtectionOn == nil) != (b.ProtectionOn == nil) || (a.ProtectionOn != nil && *a.ProtectionOn != *b.ProtectionOn) {
		return false
	}
	x, y := *a, *b
	x.ProtectionOn, y.ProtectionOn = nil, nil
	return x == y
}

func TestWinAccounts(t *testing.T) {
	login := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	got := winAccounts([]winUserRow{
		{Name: "jo", SID: "S-1-5-21-1-2-3-1001"},
		{Name: "Administrator", SID: "s-1-5-21-1-2-3-500", Disabled: true},
		{Name: "Guest", SID: "S-1-5-21-1-2-3-501", Disabled: true},
		{Name: "kiosk", SID: "S-1-5-21-1-2-3-1002"},
	}, map[string]bool{"S-1-5-21-1-2-3-500": true, "S-1-5-21-1-2-3-1001": true}, map[string]time.Time{"jo": login})
	want := []Account{
		{Name: "Administrator", UID: "s-1-5-21-1-2-3-500", Admin: true, Disabled: true},
		{Name: "Guest", UID: "S-1-5-21-1-2-3-501", Disabled: true},
		{Name: "jo", UID: "S-1-5-21-1-2-3-1001", Admin: true, LastLogin: &login},
		{Name: "kiosk", UID: "S-1-5-21-1-2-3-1002"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if (g.LastLogin == nil) != (w.LastLogin == nil) || (g.LastLogin != nil && !g.LastLogin.Equal(*w.LastLogin)) {
			t.Fatalf("%s last login %v, want %v", g.Name, g.LastLogin, w.LastLogin)
		}
		g.LastLogin, w.LastLogin = nil, nil
		if g != w {
			t.Fatalf("at %d got %+v, want %+v", i, g, w)
		}
	}
	if _, ok := winUnixLogon(0); ok {
		t.Fatal("zero is a logon")
	}
	if got, _ := winUnixLogon(1765000000); !got.Equal(time.Unix(1765000000, 0)) {
		t.Fatalf("got %v", got)
	}
}

func TestWinDiskType(t *testing.T) {
	tests := []struct {
		media, bus uint16
		want       string
	}{{4, 17, "nvme"}, {0, 17, "nvme"}, {4, 11, "ssd"}, {3, 11, "hdd"}, {0, 7, ""}, {5, 11, ""}}
	for _, tt := range tests {
		if got := winDiskType(tt.media, tt.bus); got != tt.want {
			t.Errorf("winDiskType(%d, %d) = %q, want %q", tt.media, tt.bus, got, tt.want)
		}
	}
}

func TestWinPNPMatches(t *testing.T) {
	pnp := `SCSI\DISK&VEN_SAMSUNG&PROD_SSD\4&1A2B&0&000000`
	tests := []struct {
		instance string
		want     bool
	}{
		{`SCSI\Disk&Ven_Samsung&Prod_SSD\4&1a2b&0&000000_0`, true},
		{`SCSI\DISK&VEN_SAMSUNG&PROD_SSD\4&1A2B&0&000000`, true},
		{`SCSI\DISK&VEN_OTHER\4&1A2B&0&000000_0`, false},
		{"", false},
	}
	for _, tt := range tests {
		if got := winPNPMatches(tt.instance, pnp); got != tt.want {
			t.Errorf("winPNPMatches(%q) = %v", tt.instance, got)
		}
	}
}

func TestWinDiskSMART(t *testing.T) {
	healthy, unhealthy, warning := winPtr[uint16](0), winPtr[uint16](2), winPtr[uint16](1)
	rel := &winReliabilityRow{Temperature: winPtr[uint64](41), Wear: winPtr[uint64](3), PowerOnHours: winPtr[uint64](1200)}
	tests := []struct {
		name    string
		predict *winFailurePredictRow
		phys    *winPhysicalDiskRow
		rel     *winReliabilityRow
		passed  *bool
	}{
		{"prediction ok", &winFailurePredictRow{}, &winPhysicalDiskRow{HealthStatus: unhealthy}, rel, winPtr(true)},
		{"prediction failing", &winFailurePredictRow{PredictFailure: true}, nil, nil, winPtr(false)},
		{"healthy", nil, &winPhysicalDiskRow{HealthStatus: healthy}, rel, winPtr(true)},
		{"unhealthy", nil, &winPhysicalDiskRow{HealthStatus: unhealthy}, nil, winPtr(false)},
		{"warning tells nothing", nil, &winPhysicalDiskRow{HealthStatus: warning}, rel, nil},
		{"nothing", nil, nil, rel, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := winDiskSMART(tt.predict, tt.phys, tt.rel)
			if (s == nil) != (tt.passed == nil) {
				t.Fatalf("got %+v", s)
			}
			if s == nil {
				return
			}
			if s.Passed != *tt.passed {
				t.Fatalf("passed %v", s.Passed)
			}
			if tt.rel != nil && (*s.Temperature != 41 || *s.WearPercent != 3 || *s.PowerOnHours != 1200) {
				t.Fatalf("counters %+v", s)
			}
		})
	}
}

func TestWinSmartctl(t *testing.T) {
	ata := []byte(`{"smart_status":{"passed":true},"temperature":{"current":38},"power_on_time":{"hours":9000},
		"ata_smart_attributes":{"table":[{"id":5,"value":100,"raw":{"value":2}},{"id":177,"value":93,"raw":{"value":120}}]}}`)
	s := winSmartctl(ata)
	if s == nil || !s.Passed || *s.Temperature != 38 || *s.PowerOnHours != 9000 || *s.Reallocated != 2 || *s.WearPercent != 7 {
		t.Fatalf("ata: got %+v", s)
	}
	nvme := []byte(`{"smart_status":{"passed":false},"temperature":{"current":61},"nvme_smart_health_information_log":{"percentage_used":91}}`)
	s = winSmartctl(nvme)
	if s == nil || s.Passed || *s.WearPercent != 91 || s.Reallocated != nil {
		t.Fatalf("nvme: got %+v", s)
	}
	endurance := []byte(`{"smart_status":{"passed":true},"endurance_used":{"indicator":{"percentage_used":12}},
		"ata_smart_attributes":{"table":[{"id":177,"value":50}]}}`)
	if s = winSmartctl(endurance); s == nil || *s.WearPercent != 12 {
		t.Fatalf("endurance: got %+v", s)
	}
	for _, b := range [][]byte{nil, []byte(`{"device":{"name":"/dev/pd0"}}`), []byte("not json")} {
		if s := winSmartctl(b); s != nil {
			t.Fatalf("%q: got %+v", b, s)
		}
	}
}

func TestWinThermalSensor(t *testing.T) {
	tests := []struct {
		name string
		in   winThermalRow
		want *Sensor
	}{
		{"zone", winThermalRow{InstanceName: `ACPI\ThermalZone\TZ00_0`, CurrentTemperature: 3132, CriticalTripPoint: 3732},
			&Sensor{Name: "ACPI TZ00", Kind: "temperature", Value: 40.1, Critical: winPtr(100.1)}},
		{"no critical", winThermalRow{InstanceName: `ACPI\ThermalZone\CPUZ_0`, CurrentTemperature: 2982},
			&Sensor{Name: "ACPI CPUZ", Kind: "temperature", Value: 25.1}},
		{"zero", winThermalRow{InstanceName: `ACPI\ThermalZone\TZ01_0`}, nil},
		{"absurd", winThermalRow{InstanceName: `ACPI\ThermalZone\TZ01_0`, CurrentTemperature: 9999}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := winThermalSensor(tt.in)
			if tt.want == nil {
				if ok {
					t.Fatalf("kept %+v", got)
				}
				return
			}
			if !ok || got.Name != tt.want.Name || got.Kind != tt.want.Kind || got.Value != tt.want.Value ||
				(got.Critical == nil) != (tt.want.Critical == nil) || (got.Critical != nil && *got.Critical != *tt.want.Critical) {
				t.Fatalf("got %+v, want %+v", got, *tt.want)
			}
		})
	}
}
