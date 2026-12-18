package posture

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The rows below carry WMI's property names: the wmi package fills a field by
// its name.

// winUninstallEntry is one key under an Uninstall registry key.
type winUninstallEntry struct {
	DisplayName      string
	DisplayVersion   string
	Publisher        string
	ParentKeyName    string
	ReleaseType      string
	SystemComponent  uint64
	WindowsInstaller uint64
}

func winPackage(e winUninstallEntry) (Package, bool) {
	name := strings.TrimSpace(e.DisplayName)
	if name == "" || e.SystemComponent == 1 || strings.TrimSpace(e.ParentKeyName) != "" {
		return Package{}, false
	}
	switch strings.ToLower(strings.TrimSpace(e.ReleaseType)) {
	case "update", "hotfix", "security update", "service pack":
		return Package{}, false
	}
	source := "registry"
	if e.WindowsInstaller == 1 {
		source = "msi"
	}
	return Package{
		Name:      name,
		Version:   strings.TrimSpace(e.DisplayVersion),
		Source:    source,
		Publisher: strings.TrimSpace(e.Publisher),
	}, true
}

// winSoftware keeps the entries that are programs, once each (the 64- and
// 32-bit views often list the same one), sorted by name.
func winSoftware(entries []winUninstallEntry) *Software {
	seen := map[string]bool{}
	out := &Software{Software: []Package{}}
	for _, e := range entries {
		p, ok := winPackage(e)
		if !ok {
			continue
		}
		key := strings.ToLower(p.Name) + "\x00" + p.Version
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Software = append(out.Software, p)
	}
	sort.Slice(out.Software, func(i, j int) bool {
		a, b := strings.ToLower(out.Software[i].Name), strings.ToLower(out.Software[j].Name)
		if a != b {
			return a < b
		}
		return out.Software[i].Version < out.Software[j].Version
	})
	if len(out.Software) > MaxSoftware {
		out.Software = out.Software[:MaxSoftware]
		out.Truncated = true
	}
	return out
}

// Windows Update's category ids for "Security Updates" and "Critical Updates";
// the names are translated, the ids are not.
var winSecurityCategories = map[string]bool{
	"0fa1201d-4330-4fa8-8ae9-b877473b6441": true,
	"e6cf1350-c01b-414d-a61f-263d14d133b4": true,
}

// winUpdateRow is what one IUpdate of a search says.
type winUpdateRow struct {
	Title         string
	MsrcSeverity  string
	CategoryIDs   []string
	CategoryNames []string
	KBs           []string
}

func winIsSecurityUpdate(u winUpdateRow) bool {
	if strings.TrimSpace(u.MsrcSeverity) != "" {
		return true
	}
	for _, id := range u.CategoryIDs {
		if winSecurityCategories[strings.ToLower(strings.TrimSpace(id))] {
			return true
		}
	}
	for _, name := range u.CategoryNames {
		switch strings.TrimSpace(name) {
		case "Security Updates", "Critical Updates":
			return true
		}
	}
	return false
}

func winPendingUpdate(u winUpdateRow) PendingUpdate {
	p := PendingUpdate{Name: strings.TrimSpace(u.Title), Security: winIsSecurityUpdate(u)}
	for _, kb := range u.KBs {
		if kb = strings.TrimSpace(kb); kb != "" {
			p.To = "KB" + strings.TrimPrefix(strings.ToUpper(kb), "KB")
			break
		}
	}
	return p
}

func winUpdates(rows []winUpdateRow, reboot bool, lastChecked *time.Time) *Updates {
	out := &Updates{Source: "windows_update", Pending: []PendingUpdate{}, RebootRequired: reboot, LastCheckedAt: lastChecked}
	for _, r := range rows {
		if len(out.Pending) == MaxPending {
			out.Truncated = true
			break
		}
		out.Pending = append(out.Pending, winPendingUpdate(r))
	}
	return out
}

// winOLEDate reads an automation date: days since 1899-12-30, the fraction the
// time of day. Windows Update gives it in UTC; zero means never.
func winOLEDate(days float64) (time.Time, bool) {
	if days <= 0 || math.IsNaN(days) || math.IsInf(days, 0) {
		return time.Time{}, false
	}
	base := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	return base.Add(time.Duration(math.Round(days*86400*1e3)) * time.Millisecond), true
}

// winCIMDatetime reads a CIM datetime, yyyymmddHHMMSS.ffffff±UUU with the
// offset in minutes. Unknown parts are asterisks, which read as no time.
func winCIMDatetime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 25 || strings.Contains(s, "*") {
		return time.Time{}, false
	}
	sign := s[21]
	if sign != '+' && sign != '-' {
		return time.Time{}, false
	}
	mins, err := strconv.Atoi(s[22:25])
	if err != nil {
		return time.Time{}, false
	}
	offset := mins * 60
	if sign == '-' {
		offset = -offset
	}
	t, err := time.ParseInLocation("20060102150405.000000", s[:21], time.FixedZone("", offset))
	if err != nil || t.Year() < 1970 {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// winAVState decodes SecurityCenter2's productState: 0x1000 is on, 0x10 is
// signatures out of date.
func winAVState(productState uint32) (enabled, upToDate bool) {
	return productState&0x1000 != 0, productState&0x10 == 0
}

// winAntiVirusProduct is SecurityCenter2's AntiVirusProduct (WMI matches
// property names without regard to case).
type winAntiVirusProduct struct {
	DisplayName            string
	ProductState           uint32
	PathToSignedProductExe string
}

func (p winAntiVirusProduct) isDefender() bool {
	return strings.HasPrefix(strings.ToLower(p.PathToSignedProductExe), "windowsdefender:")
}

func winAntivirus(p winAntiVirusProduct) Antivirus {
	enabled, upToDate := winAVState(p.ProductState)
	return Antivirus{Name: strings.TrimSpace(p.DisplayName), Enabled: enabled, UpToDate: &upToDate}
}

// winMpStatus is Defender's MSFT_MpComputerStatus.
type winMpStatus struct {
	AntivirusEnabled              bool
	RealTimeProtectionEnabled     bool
	AntivirusSignatureAge         *uint32
	AntivirusSignatureLastUpdated string
	DefenderSignaturesOutOfDate   *bool
}

func winDefender(s winMpStatus) Antivirus {
	av := Antivirus{Name: "Microsoft Defender Antivirus", Enabled: s.AntivirusEnabled && s.RealTimeProtectionEnabled}
	switch {
	case s.DefenderSignaturesOutOfDate != nil:
		up := !*s.DefenderSignaturesOutOfDate
		av.UpToDate = &up
	case s.AntivirusSignatureAge != nil && *s.AntivirusSignatureAge != math.MaxUint16 && *s.AntivirusSignatureAge != math.MaxUint32:
		up := *s.AntivirusSignatureAge <= 7
		av.UpToDate = &up
	}
	if t, ok := winCIMDatetime(s.AntivirusSignatureLastUpdated); ok {
		av.SignaturesAt = &t
	}
	return av
}

// winFirewallProfileRow is MSFT_NetFirewallProfile. Enabled is a GpoBoolean
// (0 false, 1 true, 2 not configured, which leaves it on); DefaultInboundAction
// is 0 not configured (block), 2 allow, 4 block.
type winFirewallProfileRow struct {
	Name                 string
	Enabled              uint16
	DefaultInboundAction uint16
}

func winFirewallProfile(r winFirewallProfileRow) FirewallProfile {
	p := FirewallProfile{Name: r.Name, Enabled: r.Enabled != 0, DefaultInbound: "block"}
	if r.DefaultInboundAction == 2 {
		p.DefaultInbound = "allow"
	}
	return p
}

// winFirewallAction names HNetCfg.FwPolicy2's NET_FW_ACTION: 0 block, 1 allow.
func winFirewallAction(action int64) string {
	if action == 1 {
		return "allow"
	}
	return "block"
}

func winFirewall(profiles []FirewallProfile, rules *int) *Firewall {
	out := &Firewall{Enabled: len(profiles) > 0, Product: "windows", Profiles: profiles, RulesCount: rules}
	for _, p := range profiles {
		if !p.Enabled {
			out.Enabled = false
		}
	}
	return out
}

// winEncryptableVolume is BitLocker's Win32_EncryptableVolume. VolumeType (0
// system, 1 fixed, 2 removable) and ConversionStatus exist from Windows 8.
type winEncryptableVolume struct {
	DeviceID         string
	DriveLetter      string
	ProtectionStatus uint32
	ConversionStatus *uint32
	EncryptionMethod uint32
	VolumeType       *uint32
}

// winBitLockerVolume is nil for a volume not worth reporting: no drive letter
// (recovery and EFI partitions) or removable.
func winBitLockerVolume(v winEncryptableVolume, systemDrive string) *EncryptedVolume {
	letter := strings.TrimSpace(v.DriveLetter)
	if letter == "" || (v.VolumeType != nil && *v.VolumeType == 2) {
		return nil
	}
	out := &EncryptedVolume{
		Volume: v.DeviceID,
		Mount:  winMount(letter),
		System: (v.VolumeType != nil && *v.VolumeType == 0) || strings.EqualFold(letter, strings.TrimRight(systemDrive, `\`)),
	}
	if out.Volume == "" {
		out.Volume = letter
	}
	if v.ConversionStatus != nil {
		// 1 fully encrypted, 2 encrypting, 4 encryption paused; 0, 3 and 5 are
		// decrypted or on the way there.
		switch *v.ConversionStatus {
		case 1, 2, 4:
			out.Encrypted = true
		}
	} else {
		out.Encrypted = v.EncryptionMethod != 0 || v.ProtectionStatus == 1
	}
	if out.Encrypted {
		out.Method = "bitlocker"
		switch v.ProtectionStatus {
		case 0:
			off := false
			out.ProtectionOn = &off
		case 1:
			on := true
			out.ProtectionOn = &on
		}
	}
	return out
}

func winMount(letter string) string {
	return strings.TrimRight(letter, `\`) + `\`
}

// winVolumeRow is Win32_Volume, for listing volumes where BitLocker can't be asked.
type winVolumeRow struct {
	DeviceID    string
	DriveLetter string
}

func winPlainVolume(v winVolumeRow, systemDrive string) *EncryptedVolume {
	letter := strings.TrimSpace(v.DriveLetter)
	if letter == "" {
		return nil
	}
	volume := v.DeviceID
	if volume == "" {
		volume = letter
	}
	return &EncryptedVolume{
		Volume: volume,
		Mount:  winMount(letter),
		System: strings.EqualFold(letter, strings.TrimRight(systemDrive, `\`)),
	}
}

// winUserRow is Win32_UserAccount. Its PasswordRequired is only the
// UF_PASSWD_NOTREQD flag, set on many accounts that have a password, so it
// never makes NoPassword: Windows can't tell that without trying to sign in.
type winUserRow struct {
	Name     string
	Domain   string
	SID      string
	Disabled bool
}

// winAccounts names the admins by SID; lastLogon is by lower-case name.
func winAccounts(users []winUserRow, adminSIDs map[string]bool, lastLogon map[string]time.Time) []Account {
	out := make([]Account, 0, len(users))
	for _, u := range users {
		a := Account{
			Name:     u.Name,
			UID:      u.SID,
			Admin:    adminSIDs[strings.ToUpper(u.SID)],
			Disabled: u.Disabled,
		}
		if t, ok := lastLogon[strings.ToLower(u.Name)]; ok {
			a.LastLogin = &t
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// winUnixLogon reads NetUserEnum's last logon, seconds since 1970; zero is never.
func winUnixLogon(seconds uint32) (time.Time, bool) {
	if seconds == 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(seconds), 0).UTC(), true
}

type winDiskDriveRow struct {
	DeviceID      string
	Index         uint32
	Model         string
	SerialNumber  string
	Size          uint64
	InterfaceType string
	PNPDeviceID   string
}

// winPhysicalDiskRow is MSFT_PhysicalDisk; DeviceId is the disk's number.
type winPhysicalDiskRow struct {
	DeviceId     string
	MediaType    uint16
	BusType      uint16
	HealthStatus *uint16
}

type winFailurePredictRow struct {
	InstanceName   string
	PredictFailure bool
	Active         bool
}

// winReliabilityRow is MSFT_StorageReliabilityCounter, keyed like the physical disk.
type winReliabilityRow struct {
	DeviceId     string
	Temperature  *uint64
	Wear         *uint64
	PowerOnHours *uint64
}

// winDiskType reads MSFT_PhysicalDisk: BusType 17 is NVMe, MediaType 3 HDD and 4 SSD.
func winDiskType(media, bus uint16) string {
	switch {
	case bus == 17:
		return "nvme"
	case media == 4:
		return "ssd"
	case media == 3:
		return "hdd"
	}
	return ""
}

// winPNPMatches pairs MSStorageDriver_FailurePredictStatus's InstanceName (the
// PNP device id with an instance suffix, "_0") with Win32_DiskDrive's PNPDeviceID.
func winPNPMatches(instance, pnp string) bool {
	if instance == "" || pnp == "" {
		return false
	}
	if i := strings.LastIndex(instance, "_"); i > 0 {
		if _, err := strconv.Atoi(instance[i+1:]); err == nil {
			instance = instance[:i]
		}
	}
	return strings.EqualFold(instance, pnp)
}

// winDiskSMART is the disk's health from what Windows keeps: the failure
// prediction first, else the storage stack's health (0 healthy, 2 unhealthy;
// 1 warning tells no verdict). No verdict, no SMART.
func winDiskSMART(predict *winFailurePredictRow, phys *winPhysicalDiskRow, rel *winReliabilityRow) *SMART {
	var s SMART
	switch {
	case predict != nil:
		s.Passed = !predict.PredictFailure
	case phys != nil && phys.HealthStatus != nil && *phys.HealthStatus == 0:
		s.Passed = true
	case phys != nil && phys.HealthStatus != nil && *phys.HealthStatus == 2:
		s.Passed = false
	default:
		return nil
	}
	if rel != nil {
		if rel.Temperature != nil && *rel.Temperature > 0 {
			t := float64(*rel.Temperature)
			s.Temperature = &t
		}
		if rel.Wear != nil && *rel.Wear <= 100 {
			w := float64(*rel.Wear)
			s.WearPercent = &w
		}
		if rel.PowerOnHours != nil && *rel.PowerOnHours > 0 {
			h := *rel.PowerOnHours
			s.PowerOnHours = &h
		}
	}
	return &s
}

// winSmartctl reads `smartctl -j` (7.0 and later). A disk asleep or one it
// can't read has no smart_status, and then no SMART.
func winSmartctl(b []byte) *SMART {
	var j struct {
		SmartStatus *struct {
			Passed bool `json:"passed"`
		} `json:"smart_status"`
		Temperature *struct {
			Current *float64 `json:"current"`
		} `json:"temperature"`
		PowerOnTime *struct {
			Hours *uint64 `json:"hours"`
		} `json:"power_on_time"`
		ATA *struct {
			Table []struct {
				ID    int `json:"id"`
				Value int `json:"value"`
				Raw   struct {
					Value uint64 `json:"value"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
		NVMe *struct {
			PercentageUsed *float64 `json:"percentage_used"`
		} `json:"nvme_smart_health_information_log"`
		Endurance *struct {
			Indicator *struct {
				PercentageUsed *float64 `json:"percentage_used"`
			} `json:"indicator"`
		} `json:"endurance_used"`
	}
	if json.Unmarshal(b, &j) != nil || j.SmartStatus == nil {
		return nil
	}
	s := &SMART{Passed: j.SmartStatus.Passed}
	if j.Temperature != nil && j.Temperature.Current != nil && *j.Temperature.Current > 0 {
		s.Temperature = j.Temperature.Current
	}
	if j.PowerOnTime != nil && j.PowerOnTime.Hours != nil {
		s.PowerOnHours = j.PowerOnTime.Hours
	}
	if j.NVMe != nil && j.NVMe.PercentageUsed != nil {
		s.WearPercent = j.NVMe.PercentageUsed
	} else if j.Endurance != nil && j.Endurance.Indicator != nil && j.Endurance.Indicator.PercentageUsed != nil {
		s.WearPercent = j.Endurance.Indicator.PercentageUsed
	}
	if j.ATA != nil {
		for _, a := range j.ATA.Table {
			switch a.ID {
			case 5:
				n := a.Raw.Value
				s.Reallocated = &n
			// Wear_Leveling_Count, SSD_Life_Left, Media_Wearout_Indicator:
			// the normalised value counts down from 100.
			case 177, 231, 233:
				if s.WearPercent == nil && a.Value > 0 && a.Value <= 100 {
					w := float64(100 - a.Value)
					s.WearPercent = &w
				}
			}
		}
	}
	return s
}

// winThermalRow is MSAcpi_ThermalZoneTemperature, in tenths of a kelvin.
type winThermalRow struct {
	InstanceName       string
	CurrentTemperature uint32
	CriticalTripPoint  uint32
}

func winKelvinTenths(v uint32) float64 {
	return math.Round(float64(v)-2731.5) / 10
}

// winThermalSensor is false for a zone that reads nothing believable.
func winThermalSensor(r winThermalRow) (Sensor, bool) {
	if r.CurrentTemperature == 0 {
		return Sensor{}, false
	}
	c := winKelvinTenths(r.CurrentTemperature)
	if c <= -40 || c >= 150 {
		return Sensor{}, false
	}
	name := r.InstanceName
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndex(name, "_"); i > 0 {
		if _, err := strconv.Atoi(name[i+1:]); err == nil {
			name = name[:i]
		}
	}
	if name == "" {
		name = "thermal zone"
	}
	s := Sensor{Name: "ACPI " + name, Kind: "temperature", Value: c}
	if r.CriticalTripPoint > 0 {
		if crit := winKelvinTenths(r.CriticalTripPoint); crit > 0 && crit < 200 {
			s.Critical = &crit
		}
	}
	return s, true
}
