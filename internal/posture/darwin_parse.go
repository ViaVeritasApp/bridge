package posture

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io/fs"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	gosensors "github.com/shirou/gopsutil/v4/sensors"
)

// The macOS parsers live in an untagged file so their tests run anywhere.
// macOS tools print property lists, decoded here into map[string]any, []any,
// string, int64, uint64, float64, bool, time.Time and []byte.

func darwinPlist(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local != "plist" {
			return darwinPlistValue(dec, start)
		}
	}
}

func darwinPlistValue(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		m := map[string]any{}
		key, haveKey := "", false
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "key" {
					if key, err = darwinPlistText(dec); err != nil {
						return nil, err
					}
					haveKey = true
					continue
				}
				v, err := darwinPlistValue(dec, t)
				if err != nil {
					return nil, err
				}
				if haveKey {
					m[key] = v
					haveKey = false
				}
			case xml.EndElement:
				return m, nil
			}
		}
	case "array":
		list := []any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				v, err := darwinPlistValue(dec, t)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			case xml.EndElement:
				return list, nil
			}
		}
	case "true", "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return start.Name.Local == "true", nil
	}
	text, err := darwinPlistText(dec)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	switch start.Name.Local {
	case "string":
		return text, nil
	case "integer":
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, nil
		}
		if n, err := strconv.ParseUint(text, 10, 64); err == nil {
			return n, nil
		}
		return nil, nil
	case "real":
		f, _ := strconv.ParseFloat(text, 64)
		return f, nil
	case "date":
		t, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return nil, nil
		}
		return t, nil
	case "data":
		b, _ := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
		return b, nil
	}
	return nil, nil
}

func darwinPlistText(dec *xml.Decoder) (string, error) {
	var sb strings.Builder
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if depth == 0 {
				sb.Write(t)
			}
		case xml.StartElement:
			depth++
		case xml.EndElement:
			if depth == 0 {
				return sb.String(), nil
			}
			depth--
		}
	}
}

func darwinMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func darwinList(v any) []any {
	l, _ := v.([]any)
	return l
}

func darwinString(v any) string {
	s, _ := v.(string)
	return s
}

func darwinBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func darwinUint(v any) (uint64, bool) {
	switch n := v.(type) {
	case int64:
		if n >= 0 {
			return uint64(n), true
		}
	case uint64:
		return n, true
	case float64:
		if n >= 0 {
			return uint64(n), true
		}
	}
	return 0, false
}

// darwinStrings is a directory attribute: dscl gives every one as a list.
func darwinStrings(v any) []string {
	var out []string
	for _, e := range darwinList(v) {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func darwinFirst(v any) string {
	if s := darwinStrings(v); len(s) > 0 {
		return s[0]
	}
	return ""
}

type darwinApp struct {
	Name         string   `json:"_name"`
	Version      string   `json:"version"`
	Path         string   `json:"path"`
	ObtainedFrom string   `json:"obtained_from"`
	SignedBy     []string `json:"signed_by"`
}

var darwinUserApps = regexp.MustCompile(`^/Users/[^/]+/Applications/`)
var darwinTeamID = regexp.MustCompile(`\s*\([A-Z0-9]{10}\)$`)

// darwinApps reads system_profiler SPApplicationsDataType -json. Spotlight
// finds every folder whose name ends in .app, browser profiles' site folders
// and apps bundled inside projects among them, so only the Applications
// folders count, and never a bundle nested inside another app.
func darwinApps(data []byte) ([]Package, error) {
	var doc struct {
		Apps []darwinApp `json:"SPApplicationsDataType"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	var out []Package
	for _, a := range doc.Apps {
		if a.Name == "" || !darwinInApplications(a.Path) {
			continue
		}
		out = append(out, Package{
			Name:      a.Name,
			Version:   a.Version,
			Source:    "app",
			Publisher: darwinPublisher(a),
		})
	}
	return out, nil
}

func darwinInApplications(path string) bool {
	if !strings.HasPrefix(path, "/Applications/") && !strings.HasPrefix(path, "/System/Applications/") &&
		!darwinUserApps.MatchString(path) {
		return false
	}
	dir := path[:strings.LastIndex(path, "/")]
	return !strings.Contains(dir+"/", ".app/")
}

func darwinPublisher(a darwinApp) string {
	if a.ObtainedFrom == "apple" {
		return "Apple"
	}
	if len(a.SignedBy) == 0 {
		return ""
	}
	// "Developer ID Application: Mozilla Corporation (43AQ936H96)". The App
	// Store's signature names Apple whoever made the app, so it says nothing.
	_, who, ok := strings.Cut(a.SignedBy[0], ": ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(darwinTeamID.ReplaceAllString(who, ""))
}

// darwinCellar reads Homebrew's Cellar, one folder per formula holding one per
// installed version: brew itself refuses to run as root.
func darwinCellar(cellar fs.FS) []Package {
	formulas, err := fs.ReadDir(cellar, ".")
	if err != nil {
		return nil
	}
	var out []Package
	for _, f := range formulas {
		if !f.IsDir() || strings.HasPrefix(f.Name(), ".") {
			continue
		}
		versions, err := fs.ReadDir(cellar, f.Name())
		if err != nil {
			continue
		}
		for _, v := range versions {
			if v.IsDir() && !strings.HasPrefix(v.Name(), ".") {
				out = append(out, Package{Name: f.Name(), Version: v.Name(), Source: "brew"})
			}
		}
	}
	return out
}

func darwinSoftware(pkgs []Package) *Software {
	sort.Slice(pkgs, func(i, j int) bool {
		a, b := pkgs[i], pkgs[j]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Version != b.Version {
			return a.Version < b.Version
		}
		return a.Publisher < b.Publisher
	})
	out := &Software{Software: []Package{}}
	for i, p := range pkgs {
		if i > 0 && pkgs[i-1].Source == p.Source && pkgs[i-1].Name == p.Name && pkgs[i-1].Version == p.Version {
			continue
		}
		if len(out.Software) == MaxSoftware {
			out.Truncated = true
			break
		}
		out.Software = append(out.Software, p)
	}
	return out
}

// darwinUpdates reads /Library/Preferences/com.apple.SoftwareUpdate.plist,
// what the last background check found. A newer major macOS is offered there
// too; it is an upgrade the organization chooses, not an update left waiting,
// so it is left out.
func darwinUpdates(plist []byte, osVersion string) (*Updates, error) {
	v, err := darwinPlist(plist)
	if err != nil {
		return nil, err
	}
	root := darwinMap(v)
	if root == nil {
		return nil, errors.New("posture: SoftwareUpdate is not a dictionary")
	}
	out := &Updates{Source: "softwareupdate", Pending: []PendingUpdate{}}
	for _, key := range []string{"LastSuccessfulDate", "LastFullSuccessfulDate"} {
		if t, ok := root[key].(time.Time); ok {
			t = t.UTC()
			out.LastCheckedAt = &t
			break
		}
	}
	osMajor := darwinMajor(osVersion)
	for _, e := range darwinList(root["RecommendedUpdates"]) {
		u := darwinMap(e)
		name := darwinString(u["Display Name"])
		if name == "" {
			name = darwinString(u["Identifier"])
		}
		if name == "" {
			continue
		}
		id := darwinString(u["Identifier"]) + " " + darwinString(u["Product Key"])
		to := darwinString(u["Display Version"])
		isMacOS := strings.HasPrefix(name, "macOS")
		if isMacOS && osMajor > 0 && darwinMajor(to) > osMajor {
			continue
		}
		p := PendingUpdate{Name: name, To: to, Security: darwinSecurityUpdate(name, id)}
		if isMacOS && to != osVersion {
			p.From = osVersion
		}
		if darwinRestart(u) {
			out.RebootRequired = true
		}
		if len(out.Pending) == MaxPending {
			out.Truncated = true
			break
		}
		out.Pending = append(out.Pending, p)
	}
	return out, nil
}

func darwinMajor(version string) int {
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	n, _ := strconv.Atoi(major)
	return n
}

func darwinSecurityUpdate(name, id string) bool {
	for _, mark := range []string{"Security", "XProtect", "MRT", "Gatekeeper"} {
		if strings.Contains(name, mark) {
			return true
		}
	}
	return strings.Contains(id, "_rsr")
}

// darwinRestart is an update's own restart flag, under whichever name the
// macOS release writes it.
func darwinRestart(u map[string]any) bool {
	for k, v := range u {
		lk := strings.ToLower(k)
		if !strings.Contains(lk, "restart") && lk != "action" {
			continue
		}
		if b, ok := darwinBool(v); ok && b {
			return true
		}
		if n, ok := darwinUint(v); ok && n > 0 {
			return true
		}
		if strings.EqualFold(darwinString(v), "restart") {
			return true
		}
	}
	return false
}

// darwinSIP reads csrutil status. A custom configuration has some of the
// protections off.
func darwinSIP(out []byte) *bool {
	s := string(out)
	_, status, ok := strings.Cut(s, "status:")
	if !ok {
		return nil
	}
	status = strings.TrimSpace(status)
	switch {
	case strings.HasPrefix(status, "enabled") && !strings.Contains(s, "Custom Configuration"):
		return darwinPtr(true)
	case strings.HasPrefix(status, "enabled"), strings.HasPrefix(status, "disabled"),
		strings.Contains(status, "Custom Configuration"):
		return darwinPtr(false)
	}
	return nil
}

func darwinGatekeeper(out []byte) *bool {
	switch s := string(out); {
	case strings.Contains(s, "assessments enabled"):
		return darwinPtr(true)
	case strings.Contains(s, "assessments disabled"):
		return darwinPtr(false)
	}
	return nil
}

type darwinXProtectInfo struct {
	Version int
	At      time.Time
}

// darwinXProtect reads an XProtect bundle's Info.plist. The copy macOS updates
// in the background records InstallationTime; the one shipped with the system
// doesn't, and its file's time stands for it.
func darwinXProtect(info []byte, modified time.Time) (darwinXProtectInfo, bool) {
	v, err := darwinPlist(info)
	if err != nil {
		return darwinXProtectInfo{}, false
	}
	m := darwinMap(v)
	version, err := strconv.Atoi(darwinString(m["CFBundleShortVersionString"]))
	if err != nil {
		return darwinXProtectInfo{}, false
	}
	at := modified
	if t, ok := m["InstallationTime"].(time.Time); ok {
		at = t
	}
	return darwinXProtectInfo{Version: version, At: at.UTC()}, true
}

// darwinAutoUpdates reads com.apple.SoftwareUpdate plists, the managed one
// first: a setting there is the one in force. Automatic installation of macOS
// updates or of security responses and system files counts.
func darwinAutoUpdates(plists ...[]byte) *bool {
	for _, p := range plists {
		if p == nil {
			continue
		}
		v, err := darwinPlist(p)
		if err != nil {
			continue
		}
		m := darwinMap(v)
		var seen, on bool
		for _, key := range []string{"AutomaticallyInstallMacOSUpdates", "CriticalUpdateInstall"} {
			if b, ok := darwinBool(m[key]); ok {
				seen = true
				on = on || b
			}
		}
		if seen {
			return darwinPtr(on)
		}
	}
	return nil
}

var darwinALFState = regexp.MustCompile(`\(State = (\d)\)`)

// darwinALF reads socketfilterfw --getglobalstate: 0 off, 1 on, 2 blocking
// everything but essential services.
func darwinALF(out []byte) (int, bool) {
	m := darwinALFState.FindSubmatch(out)
	if m == nil {
		switch s := string(out); {
		case strings.Contains(s, "is enabled"):
			return 1, true
		case strings.Contains(s, "is disabled"):
			return 0, true
		}
		return 0, false
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n, true
}

var darwinALFApps = regexp.MustCompile(`Total number of apps = (\d+)`)

func darwinALFRules(out []byte) *int {
	m := darwinALFApps.FindSubmatch(out)
	if m == nil {
		return nil
	}
	n, _ := strconv.Atoi(string(m[1]))
	return &n
}

func darwinPF(out []byte) (bool, bool) {
	for _, line := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Status:"); ok {
			return strings.HasPrefix(strings.TrimSpace(rest), "Enabled"), true
		}
	}
	return false, false
}

// darwinFirewall puts the Application Firewall and pf together; nil is a tool
// that couldn't be read. pf needs root.
func darwinFirewall(alf, alfApps, pf []byte) *Firewall {
	alfState, alfOK := darwinALF(alf)
	pfOn, pfOK := darwinPF(pf)
	switch {
	case alfOK && alfState > 0:
		return &Firewall{Enabled: true, Product: "alf", RulesCount: darwinALFRules(alfApps)}
	case pfOK && pfOn:
		return &Firewall{Enabled: true, Product: "pf"}
	case alfOK:
		return &Firewall{Enabled: false, Product: "alf", RulesCount: darwinALFRules(alfApps)}
	case pfOK:
		return &Firewall{Enabled: false, Product: "pf"}
	}
	return nil
}

func darwinFileVault(out []byte) *bool {
	switch s := string(out); {
	case strings.Contains(s, "FileVault is On"):
		return darwinPtr(true)
	case strings.Contains(s, "FileVault is Off"):
		return darwinPtr(false)
	}
	return nil
}

type darwinRoot struct {
	Name      string
	Container string
	FileVault *bool
}

// darwinRootInfo reads diskutil info -plist /.
func darwinRootInfo(info []byte) darwinRoot {
	v, err := darwinPlist(info)
	if err != nil {
		return darwinRoot{}
	}
	m := darwinMap(v)
	r := darwinRoot{Container: darwinString(m["APFSContainerReference"])}
	if darwinNamed(darwinString(m["VolumeName"])) {
		r.Name = darwinString(m["VolumeName"])
	}
	if b, ok := darwinBool(m["FileVault"]); ok {
		r.FileVault = &b
	}
	return r
}

func darwinNamed(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r > 127
	}) >= 0
}

// The volumes macOS makes for itself. The system's own data volume is the
// one FileVault protects, reported as the system volume.
var darwinSystemRoles = map[string]bool{
	"System": true, "Preboot": true, "Recovery": true, "VM": true, "Update": true,
	"xART": true, "Hardware": true, "Installer": true, "Prelogin": true,
}

// darwinEncryption builds the system volume from fdesetup and diskutil info /
// and adds the APFS volumes a person made (diskutil apfs list -plist). mounts
// maps a device (disk3s5) to where it is mounted.
func darwinEncryption(fdesetup, rootInfo, apfsList []byte, mounts map[string]string) *Encryption {
	out := &Encryption{Volumes: []EncryptedVolume{}}
	root := darwinRootInfo(rootInfo)
	fileVault := darwinFileVault(fdesetup)
	if fileVault == nil {
		fileVault = root.FileVault
	}
	if fileVault != nil {
		name := root.Name
		if name == "" {
			name = "/"
		}
		vol := EncryptedVolume{Volume: name, Mount: "/", System: true, Encrypted: *fileVault}
		if *fileVault {
			vol.Method = "filevault"
		}
		out.Volumes = append(out.Volumes, vol)
	}
	v, err := darwinPlist(apfsList)
	if err != nil {
		return darwinNonEmpty(out)
	}
	for _, c := range darwinList(darwinMap(v)["Containers"]) {
		container := darwinMap(c)
		inRoot := root.Container != "" && darwinString(container["ContainerReference"]) == root.Container
		for _, vv := range darwinList(container["Volumes"]) {
			vol := darwinMap(vv)
			skip := false
			for _, role := range darwinStrings(vol["Roles"]) {
				if darwinSystemRoles[role] || role == "Data" && (inRoot || root.Container == "") {
					skip = true
				}
			}
			if skip {
				continue
			}
			device := darwinString(vol["DeviceIdentifier"])
			name := darwinString(vol["Name"])
			if !darwinNamed(name) {
				name = device
			}
			fv, _ := darwinBool(vol["FileVault"])
			enc, _ := darwinBool(vol["Encryption"])
			ev := EncryptedVolume{Volume: name, Mount: mounts[device], Encrypted: fv || enc}
			switch {
			case fv:
				ev.Method = "filevault"
			case enc:
				ev.Method = "apfs"
			}
			out.Volumes = append(out.Volumes, ev)
		}
	}
	return darwinNonEmpty(out)
}

func darwinNonEmpty(e *Encryption) *Encryption {
	if len(e.Volumes) == 0 {
		return nil
	}
	return e
}

// darwinAccounts reads dscl -plist . -readall /Users (RecordName, UniqueID,
// UserShell, AuthenticationAuthority), dscl -plist . -read /Groups/admin
// GroupMembership and com.apple.loginwindow (nil when unreadable). People's
// accounts start at uid 500; the ones macOS keeps for itself start with _.
// Guest only signs in while loginwindow's GuestEnabled is on.
func darwinAccounts(users, admins, loginwindow []byte) (*Accounts, error) {
	v, err := darwinPlist(users)
	if err != nil {
		return nil, err
	}
	adminSet := map[string]bool{}
	if a, err := darwinPlist(admins); err == nil {
		for _, name := range darwinStrings(darwinMap(a)["dsAttrTypeStandard:GroupMembership"]) {
			adminSet[name] = true
		}
	}
	out := &Accounts{Accounts: []Account{}, AdminsGroup: "admin"}
	var guest *Account
	for _, r := range darwinList(v) {
		rec := darwinMap(r)
		name := darwinFirst(rec["dsAttrTypeStandard:RecordName"])
		uidText := darwinFirst(rec["dsAttrTypeStandard:UniqueID"])
		uid, err := strconv.ParseInt(uidText, 10, 64)
		if name == "" || err != nil {
			continue
		}
		acc := Account{
			Name:     name,
			UID:      uidText,
			Admin:    adminSet[name],
			Disabled: strings.Contains(strings.Join(darwinStrings(rec["dsAttrTypeStandard:AuthenticationAuthority"]), " "), ";DisabledUser;"),
			Shell:    darwinFirst(rec["dsAttrTypeStandard:UserShell"]),
		}
		if name == "Guest" {
			guest = &acc
			continue
		}
		if uid < 500 || strings.HasPrefix(name, "_") {
			continue
		}
		out.Accounts = append(out.Accounts, acc)
	}
	if loginwindow != nil {
		if lw, err := darwinPlist(loginwindow); err == nil {
			enabled, _ := darwinBool(darwinMap(lw)["GuestEnabled"])
			if guest == nil {
				guest = &Account{Name: "Guest"}
			}
			guest.Disabled = !enabled
			out.Accounts = append(out.Accounts, *guest)
		}
	}
	sort.Slice(out.Accounts, func(i, j int) bool { return out.Accounts[i].Name < out.Accounts[j].Name })
	return out, nil
}

// darwinWholeDisks reads diskutil list -plist physical.
func darwinWholeDisks(list []byte) ([]string, error) {
	v, err := darwinPlist(list)
	if err != nil {
		return nil, err
	}
	return darwinStrings(darwinMap(v)["WholeDisks"]), nil
}

// darwinSerials reads system_profiler SPNVMeDataType SPSerialATADataType
// -json: each disk's serial by its device, and which disks are NVMe.
func darwinSerials(data []byte) (serials map[string]string, nvme map[string]bool) {
	serials, nvme = map[string]string{}, map[string]bool{}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return
	}
	var walk func(v any, isNVMe bool)
	walk = func(v any, isNVMe bool) {
		switch t := v.(type) {
		case []any:
			for _, e := range t {
				walk(e, isNVMe)
			}
		case map[string]any:
			if bsd, _ := t["bsd_name"].(string); bsd != "" {
				if s, _ := t["device_serial"].(string); s != "" {
					serials[bsd] = strings.TrimSpace(s)
				}
				if isNVMe {
					nvme[bsd] = true
				}
			}
			walk(t["_items"], isNVMe)
		}
	}
	for section, v := range doc {
		walk(v, section == "SPNVMeDataType")
	}
	return
}

// darwinDisk reads diskutil info -plist <disk>. SMARTStatus is the drive's
// own verdict; the NVMe log beside it is what the system read, its
// temperature in kelvin.
func darwinDisk(info []byte, nvme bool) (PhysicalDisk, error) {
	v, err := darwinPlist(info)
	if err != nil {
		return PhysicalDisk{}, err
	}
	m := darwinMap(v)
	d := PhysicalDisk{
		Device: darwinString(m["DeviceIdentifier"]),
		Model:  strings.TrimSpace(darwinString(m["MediaName"])),
	}
	for _, key := range []string{"Size", "TotalSize", "IOKitSize"} {
		if n, ok := darwinUint(m[key]); ok && n > 0 {
			d.Size = n
			break
		}
	}
	bus := darwinString(m["BusProtocol"])
	solid, solidKnown := darwinBool(m["SolidState"])
	switch {
	case nvme, bus == "PCI-Express", bus == "NVMe", bus == "Apple Fabric" && solid:
		d.Type = "nvme"
	case solidKnown && solid:
		d.Type = "ssd"
	case solidKnown && bus != "USB" && bus != "Disk Image":
		d.Type = "hdd"
	}
	var smart *SMART
	switch darwinString(m["SMARTStatus"]) {
	case "Verified":
		smart = &SMART{Passed: true}
	case "Failing":
		smart = &SMART{Passed: false}
	}
	if smart != nil {
		log := darwinMap(m["SMARTDeviceSpecificKeysMayVaryNotGuaranteed"])
		if n, ok := darwinUint(log["PERCENTAGE_USED"]); ok {
			f := float64(n)
			smart.WearPercent = &f
		}
		if n, ok := darwinUint(log["POWER_ON_HOURS_0"]); ok {
			smart.PowerOnHours = &n
		}
		if n, ok := darwinUint(log["TEMPERATURE"]); ok && n > 273 {
			f := float64(n) - 273
			smart.Temperature = &f
		}
	}
	d.SMART = smart
	return d, nil
}

// darwinSmartctl adds what smartctl --json -a read to a disk. smartctl's exit
// code is a bitmask of findings, so its JSON is read whatever the code.
func darwinSmartctl(d *PhysicalDisk, data []byte) {
	var doc struct {
		ModelName    string `json:"model_name"`
		SerialNumber string `json:"serial_number"`
		SmartStatus  *struct {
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
				ID  int `json:"id"`
				Raw struct {
					Value uint64 `json:"value"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
		NVMe *struct {
			PercentageUsed *float64 `json:"percentage_used"`
		} `json:"nvme_smart_health_information_log"`
		ATAEndurance *struct {
			Indicator *struct {
				PercentageUsed *float64 `json:"percentage_used"`
			} `json:"indicator"`
		} `json:"endurance_used"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return
	}
	if d.Model == "" {
		d.Model = strings.TrimSpace(doc.ModelName)
	}
	if d.Serial == "" {
		d.Serial = strings.TrimSpace(doc.SerialNumber)
	}
	if doc.SmartStatus == nil {
		return
	}
	if d.SMART == nil {
		d.SMART = &SMART{}
	}
	s := d.SMART
	s.Passed = doc.SmartStatus.Passed
	if doc.Temperature != nil && doc.Temperature.Current != nil {
		s.Temperature = doc.Temperature.Current
	}
	if doc.PowerOnTime != nil && doc.PowerOnTime.Hours != nil {
		s.PowerOnHours = doc.PowerOnTime.Hours
	}
	if doc.ATA != nil {
		for _, a := range doc.ATA.Table {
			if a.ID == 5 {
				n := a.Raw.Value
				s.Reallocated = &n
			}
		}
	}
	if doc.NVMe != nil && doc.NVMe.PercentageUsed != nil {
		s.WearPercent = doc.NVMe.PercentageUsed
	} else if doc.ATAEndurance != nil && doc.ATAEndurance.Indicator != nil && doc.ATAEndurance.Indicator.PercentageUsed != nil {
		s.WearPercent = doc.ATAEndurance.Indicator.PercentageUsed
	}
}

// Intel Macs' SMC keys, as gopsutil reads them.
var darwinSMCNames = map[string]string{
	"TA0P": "Ambient 1", "TA1P": "Ambient 2",
	"TC0D": "CPU diode", "TC0H": "CPU heatsink", "TC0P": "CPU proximity",
	"TB0T": "Enclosure base 1", "TB1T": "Enclosure base 2", "TB2T": "Enclosure base 3", "TB3T": "Enclosure base 4",
	"TG0D": "GPU diode", "TG0H": "GPU heatsink", "TG0P": "GPU proximity",
	"TH0P": "Drive bay", "TM0S": "Memory slot", "TM0P": "Memory proximity",
	"TN0H": "Northbridge heatsink", "TN0D": "Northbridge diode", "TN0P": "Northbridge proximity",
	"TI0P": "Thunderbolt 1", "TI1P": "Thunderbolt 2", "TW0P": "Wireless module",
}

// darwinSensors keeps the readings that are temperatures. A missing SMC key
// reads 0, Apple silicon lists unnamed and calibration entries (tcal) and
// idle channels read below zero.
func darwinSensors(stats []gosensors.TemperatureStat) []Sensor {
	out := []Sensor{}
	for _, s := range stats {
		name := strings.TrimSpace(s.SensorKey)
		if name == "" || name == "noname" || strings.Contains(name, "tcal") {
			continue
		}
		if s.Temperature <= 0 || s.Temperature >= 150 || math.IsNaN(s.Temperature) {
			continue
		}
		if label, ok := darwinSMCNames[name]; ok {
			name = label
		}
		sensor := Sensor{Name: name, Kind: "temperature", Value: math.Round(s.Temperature*10) / 10}
		if s.High > 0 {
			sensor.High = darwinPtr(s.High)
		}
		if s.Critical > 0 {
			sensor.Critical = darwinPtr(s.Critical)
		}
		out = append(out, sensor)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func darwinPtr[T any](v T) *T { return &v }
