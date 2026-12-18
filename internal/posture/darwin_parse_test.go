package posture

import (
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	gosensors "github.com/shirou/gopsutil/v4/sensors"
)

// Fixtures were captured on macOS 26 (Apple silicon) as a user, then trimmed
// and stripped of names and serials.

const darwinAppsFixture = `{
  "SPApplicationsDataType" : [
    {"_name":"App Store","arch_kind":"arch_arm_i64","lastModified":"2026-02-25T03:41:32Z","obtained_from":"apple","path":"/System/Applications/App Store.app","signed_by":["Software Signing","Apple Code Signing Certification Authority","Apple Root CA"],"version":"3.0"},
    {"_name":"Automator Application Stub","obtained_from":"unknown","path":"/System/Library/CoreServices/Automator Application Stub.app","version":"1.3"},
    {"_name":"Firefox","obtained_from":"identified_developer","path":"/Applications/Firefox.app","signed_by":["Developer ID Application: Mozilla Corporation (43AQ936H96)","Developer ID Certification Authority","Apple Root CA"],"version":"162.0"},
    {"_name":"Pages","obtained_from":"mac_app_store","path":"/Applications/Pages.app","signed_by":["Apple Mac OS Application Signing","Apple Worldwide Developer Relations Certification Authority","Apple Root CA"],"version":"14.5"},
    {"_name":"IntelliJ IDEA","obtained_from":"identified_developer","path":"/Users/alex/Applications/IntelliJ IDEA.app","signed_by":["Developer ID Application: JetBrains s.r.o. (2ZEFAR8TH3)","Developer ID Certification Authority","Apple Root CA"],"version":"2026.2.3"},
    {"_name":"IDLE","obtained_from":"unknown","path":"/Applications/Python 3.11/IDLE.app","version":"3.11.1"},
    {"_name":"Simulator","obtained_from":"apple","path":"/Applications/Xcode.app/Contents/Developer/Applications/Simulator.app","version":"26.0"},
    {"_name":"https+++example","obtained_from":"unknown","path":"/Users/alex/Library/Application Support/Firefox/Profiles/x.default-release/storage/default/https+++example.app"},
    {"_name":"chrome","obtained_from":"unknown","path":"/Users/alex/code/site/node_modules/puppeteer/chrome.app"},
    {"_name":"RzUpdater","obtained_from":"identified_developer","path":"/Library/Application Support/Razer/RzUpdater.app","version":"1.0"}
  ]
}`

func TestDarwinApps(t *testing.T) {
	got, err := darwinApps([]byte(darwinAppsFixture))
	if err != nil {
		t.Fatal(err)
	}
	want := []Package{
		{Name: "App Store", Version: "3.0", Source: "app", Publisher: "Apple"},
		{Name: "Firefox", Version: "162.0", Source: "app", Publisher: "Mozilla Corporation"},
		{Name: "Pages", Version: "14.5", Source: "app"},
		{Name: "IntelliJ IDEA", Version: "2026.2.3", Source: "app", Publisher: "JetBrains s.r.o."},
		{Name: "IDLE", Version: "3.11.1", Source: "app"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if _, err := darwinApps([]byte("not json")); err == nil {
		t.Fatal("bad JSON gave no error")
	}
}

func TestDarwinCellarAndSoftware(t *testing.T) {
	cellar := fstest.MapFS{
		"bash/5.3.15/bin/bash":      {},
		"automake/1.18.1_1/README":  {},
		"python@3.12/3.12.8/README": {},
		"python@3.12/3.12.9/README": {},
		"python@3.12/.DS_Store":     {},
		".metadata/x":               {},
		"stray-file":                {},
	}
	pkgs := darwinCellar(cellar)
	pkgs = append(pkgs,
		Package{Name: "Firefox", Version: "162.0", Source: "app"},
		Package{Name: "Firefox", Version: "162.0", Source: "app"},
	)
	got := darwinSoftware(pkgs)
	want := []Package{
		{Name: "Firefox", Version: "162.0", Source: "app"},
		{Name: "automake", Version: "1.18.1_1", Source: "brew"},
		{Name: "bash", Version: "5.3.15", Source: "brew"},
		{Name: "python@3.12", Version: "3.12.8", Source: "brew"},
		{Name: "python@3.12", Version: "3.12.9", Source: "brew"},
	}
	if got.Truncated || !reflect.DeepEqual(got.Software, want) {
		t.Fatalf("got %+v", got)
	}

	many := make([]Package, MaxSoftware+3)
	for i := range many {
		many[i] = Package{Name: "p", Version: time.Duration(i).String(), Source: "brew"}
	}
	if s := darwinSoftware(many); !s.Truncated || len(s.Software) != MaxSoftware {
		t.Fatalf("cap: %d truncated=%v", len(s.Software), s.Truncated)
	}
}

const darwinPlistHead = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
`

const darwinSoftwareUpdateFixture = darwinPlistHead + `<dict>
	<key>AutomaticDownload</key>
	<true/>
	<key>AutomaticallyInstallMacOSUpdates</key>
	<false/>
	<key>CriticalUpdateInstall</key>
	<true/>
	<key>DDMPersistedErrorKey</key>
	<dict>
		<key>count</key>
		<integer>9</integer>
		<key>reason</key>
		<string>Error Domain=SUMacControllerError Code=7748 "Failed to commit stash" UserInfo={target_update=25D771280a}</string>
	</dict>
	<key>LastFullSuccessfulDate</key>
	<date>2026-12-17T05:48:44Z</date>
	<key>LastSuccessfulDate</key>
	<date>2026-12-17T05:57:08Z</date>
	<key>LastRecommendedUpdatesAvailable</key>
	<integer>4</integer>
	<key>RecommendedUpdates</key>
	<array>
		<dict>
			<key>Display Name</key>
			<string>macOS 27.3</string>
			<key>Display Version</key>
			<string>27.3</string>
			<key>Identifier</key>
			<string>MSU_UPDATE_26C62_patch_27.3_major</string>
			<key>MobileSoftwareUpdate</key>
			<true/>
			<key>Product Key</key>
			<string>MSU_UPDATE_26C62_patch_27.3_major</string>
		</dict>
		<dict>
			<key>Display Name</key>
			<string>macOS Tahoe 26.7.4</string>
			<key>Display Version</key>
			<string>26.7.4</string>
			<key>Identifier</key>
			<string>MSU_UPDATE_25G429_patch_26.7.4_minor</string>
			<key>MobileSoftwareUpdate</key>
			<true/>
			<key>Product Key</key>
			<string>MSU_UPDATE_25G429_patch_26.7.4_minor</string>
		</dict>
		<dict>
			<key>Display Name</key>
			<string>macOS Tahoe 26.3.1 (a)</string>
			<key>Display Version</key>
			<string>26.3.1 (a)</string>
			<key>Identifier</key>
			<string>MSU_UPDATE_25D771280a_patch_26.3.1_rsr</string>
		</dict>
		<dict>
			<key>Display Name</key>
			<string>XProtectPlistConfigData</string>
			<key>Display Version</key>
			<string>5378</string>
			<key>Identifier</key>
			<string>XProtectPlistConfigData</string>
			<key>Restart Required</key>
			<false/>
		</dict>
		<dict>
			<key>Display Name</key>
			<string>Safari</string>
			<key>Display Version</key>
			<string>27.2</string>
			<key>Identifier</key>
			<string>Safari27.2TahoeAuto</string>
			<key>Action</key>
			<string>restart</string>
		</dict>
	</array>
</dict>
</plist>
`

func TestDarwinUpdates(t *testing.T) {
	got, err := darwinUpdates([]byte(darwinSoftwareUpdateFixture), "26.3.1")
	if err != nil {
		t.Fatal(err)
	}
	checked := time.Date(2026, 12, 17, 5, 57, 8, 0, time.UTC)
	want := &Updates{
		Source: "softwareupdate",
		Pending: []PendingUpdate{
			{Name: "macOS Tahoe 26.7.4", From: "26.3.1", To: "26.7.4"},
			{Name: "macOS Tahoe 26.3.1 (a)", From: "26.3.1", To: "26.3.1 (a)", Security: true},
			{Name: "XProtectPlistConfigData", To: "5378", Security: true},
			{Name: "Safari", To: "27.2"},
		},
		RebootRequired: true,
		LastCheckedAt:  &checked,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	empty := darwinPlistHead + `<dict><key>LastSuccessfulDate</key><date>2026-12-01T00:00:00Z</date></dict></plist>`
	got, err = darwinUpdates([]byte(empty), "")
	if err != nil || len(got.Pending) != 0 || got.Pending == nil || got.RebootRequired {
		t.Fatalf("empty: %+v %v", got, err)
	}
	if _, err := darwinUpdates([]byte("garbage"), ""); err == nil {
		t.Fatal("garbage gave no error")
	}
}

func TestDarwinSecurityParsers(t *testing.T) {
	yes, no := darwinPtr(true), darwinPtr(false)
	for _, tc := range []struct {
		out  string
		want *bool
	}{
		{"System Integrity Protection status: enabled.\n", yes},
		{"System Integrity Protection status: disabled.\n", no},
		{"System Integrity Protection status: unknown (Custom Configuration).\n\nConfiguration:\n\tApple Internal: disabled\n", no},
		{"System Integrity Protection status: enabled (Custom Configuration).\n\nConfiguration:\n\tKext Signing: disabled\n", no},
		{"csrutil: command not found", nil},
	} {
		if got := darwinSIP([]byte(tc.out)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SIP %q: got %v", tc.out, got)
		}
	}
	for _, tc := range []struct {
		out  string
		want *bool
	}{
		{"assessments enabled\n", yes},
		{"assessments disabled\n", no},
		{"", nil},
	} {
		if got := darwinGatekeeper([]byte(tc.out)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Gatekeeper %q: got %v", tc.out, got)
		}
	}

	mtime := time.Date(2026, 11, 14, 0, 59, 6, 0, time.UTC)
	shipped := darwinPlistHead + `<dict>
	<key>CFBundleIdentifier</key>
	<string>com.apple.XProtectFramework.plugin-API</string>
	<key>CFBundleShortVersionString</key>
	<string>5377</string>
	<key>CFBundleVersion</key>
	<string>1</string>
</dict></plist>`
	x, ok := darwinXProtect([]byte(shipped), mtime)
	if !ok || x.Version != 5377 || !x.At.Equal(mtime) {
		t.Errorf("shipped XProtect: %+v %v", x, ok)
	}
	updated := darwinPlistHead + `<dict>
	<key>CFBundleIdentifier</key>
	<string>com.apple.XProtect</string>
	<key>CFBundleShortVersionString</key>
	<string>5377</string>
	<key>InstallationTime</key>
	<date>2026-11-20T18:59:32Z</date>
</dict></plist>`
	x, ok = darwinXProtect([]byte(updated), mtime)
	if !ok || x.Version != 5377 || !x.At.Equal(time.Date(2026, 11, 20, 18, 59, 32, 0, time.UTC)) {
		t.Errorf("updated XProtect: %+v %v", x, ok)
	}
	if _, ok := darwinXProtect([]byte(darwinPlistHead+`<dict/></plist>`), mtime); ok {
		t.Error("XProtect without a version was read")
	}

	off := darwinPlistHead + `<dict><key>AutomaticallyInstallMacOSUpdates</key><false/><key>CriticalUpdateInstall</key><false/></dict></plist>`
	critical := darwinPlistHead + `<dict><key>CriticalUpdateInstall</key><true/></dict></plist>`
	unrelated := darwinPlistHead + `<dict><key>AutomaticDownload</key><true/></dict></plist>`
	for _, tc := range []struct {
		name   string
		plists [][]byte
		want   *bool
	}{
		{"fixture", [][]byte{[]byte(darwinSoftwareUpdateFixture)}, yes},
		{"off", [][]byte{[]byte(off)}, no},
		{"managed wins", [][]byte{[]byte(off), []byte(critical)}, no},
		{"no managed", [][]byte{nil, []byte(critical)}, yes},
		{"unset", [][]byte{nil, []byte(unrelated)}, nil},
	} {
		if got := darwinAutoUpdates(tc.plists...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("auto updates %s: got %v", tc.name, got)
		}
	}
}

func TestDarwinFirewall(t *testing.T) {
	apps := "Total number of apps = 89 \n1 : /Applications/Firefox.app \n             (Allow incoming connections)\n"
	rules := 89
	for _, tc := range []struct {
		name          string
		alf, apps, pf []byte
		want          *Firewall
	}{
		{"alf on", []byte("Firewall is enabled. (State = 1)\n"), []byte(apps), nil,
			&Firewall{Enabled: true, Product: "alf", RulesCount: &rules}},
		{"alf blocks all", []byte("Firewall is blocking all non-essential incoming connections. (State = 2)\n"), nil, nil,
			&Firewall{Enabled: true, Product: "alf"}},
		{"alf off, pf on (root)", []byte("Firewall is disabled. (State = 0)\n"), []byte(apps),
			[]byte("Status: Enabled for 0 days 01:02:03           Debug: Urgent\n\nState Table                          Total             Rate\n"),
			&Firewall{Enabled: true, Product: "pf"}},
		{"alf off, pf off", []byte("Firewall is disabled. (State = 0)\n"), []byte(apps),
			[]byte("Status: Disabled                              Debug: Urgent\n"),
			&Firewall{Enabled: false, Product: "alf", RulesCount: &rules}},
		{"alf off, pf unreadable", []byte("Firewall is disabled. (State = 0)\n"), nil, nil,
			&Firewall{Enabled: false, Product: "alf"}},
		{"only pf", nil, nil, []byte("Status: Disabled\n"), &Firewall{Enabled: false, Product: "pf"}},
		{"nothing", nil, nil, []byte("pfctl: /dev/pf: Permission denied\n"), nil},
	} {
		if got := darwinFirewall(tc.alf, tc.apps, tc.pf); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v want %+v", tc.name, got, tc.want)
		}
	}
}

const darwinRootInfoFixture = darwinPlistHead + `<dict>
	<key>APFSContainerReference</key>
	<string>disk3</string>
	<key>DeviceIdentifier</key>
	<string>disk3s1s1</string>
	<key>Encryption</key>
	<true/>
	<key>FileVault</key>
	<true/>
	<key>MountPoint</key>
	<string>/</string>
	<key>VolumeName</key>
	<string>Macintosh HD</string>
</dict></plist>`

func darwinAPFSVolume(device, name, role string, encryption, fileVault bool) string {
	b := func(v bool) string {
		if v {
			return "<true/>"
		}
		return "<false/>"
	}
	roles := "<array/>"
	if role != "" {
		roles = "<array><string>" + role + "</string></array>"
	}
	return `<dict>
	<key>CryptoMigrationOn</key><false/>
	<key>DeviceIdentifier</key><string>` + device + `</string>
	<key>Encryption</key>` + b(encryption) + `
	<key>FileVault</key>` + b(fileVault) + `
	<key>Locked</key><false/>
	<key>Name</key><string>` + name + `</string>
	<key>Roles</key>` + roles + `
</dict>`
}

var darwinAPFSFixture = darwinPlistHead + `<dict><key>Containers</key><array>
<dict>
	<key>ContainerReference</key><string>disk1</string>
	<key>Volumes</key><array>` +
	darwinAPFSVolume("disk1s1", "iSCPreboot", "Preboot", false, false) +
	darwinAPFSVolume("disk1s2", "xART", "xART", false, false) +
	darwinAPFSVolume("disk1s3", "Hardware", "Hardware", false, false) + `</array>
</dict>
<dict>
	<key>ContainerReference</key><string>disk3</string>
	<key>Volumes</key><array>` +
	darwinAPFSVolume("disk3s1", "Macintosh HD", "System", true, true) +
	darwinAPFSVolume("disk3s2", "Preboot", "Preboot", false, false) +
	darwinAPFSVolume("disk3s5", "Data", "Data", true, true) +
	darwinAPFSVolume("disk3s6", "VM", "VM", false, false) +
	darwinAPFSVolume("disk3s7", "Projects", "", true, false) + `</array>
</dict>
<dict>
	<key>ContainerReference</key><string>disk5</string>
	<key>Volumes</key><array>` +
	darwinAPFSVolume("disk5s1", "Backups", "Backup", false, false) + `</array>
</dict>
</array></dict></plist>`

func TestDarwinEncryption(t *testing.T) {
	mounts := map[string]string{"disk3s7": "/Volumes/Projects", "disk5s1": "/Volumes/Backups"}
	got := darwinEncryption([]byte("FileVault is On.\n"), []byte(darwinRootInfoFixture), []byte(darwinAPFSFixture), mounts)
	want := &Encryption{Volumes: []EncryptedVolume{
		{Volume: "Macintosh HD", Mount: "/", System: true, Encrypted: true, Method: "filevault"},
		{Volume: "Projects", Mount: "/Volumes/Projects", Encrypted: true, Method: "apfs"},
		{Volume: "Backups", Mount: "/Volumes/Backups", Encrypted: false},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// The volume name macOS 26 printed on the capturing Mac.
	oddRoot := []byte(darwinPlistHead + `<dict><key>APFSContainerReference</key><string>disk3</string><key>VolumeName</key><string>=</string></dict></plist>`)
	got = darwinEncryption([]byte("FileVault is Off.\n"), oddRoot, nil, nil)
	want = &Encryption{Volumes: []EncryptedVolume{{Volume: "/", Mount: "/", System: true, Encrypted: false}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("off: got %+v", got)
	}

	// fdesetup unreadable: diskutil's FileVault key stands in.
	got = darwinEncryption(nil, []byte(darwinRootInfoFixture), nil, nil)
	if got == nil || len(got.Volumes) != 1 || !got.Volumes[0].Encrypted {
		t.Fatalf("fallback: got %+v", got)
	}
	if got := darwinEncryption(nil, nil, nil, nil); got != nil {
		t.Fatalf("nothing readable: got %+v", got)
	}
}

func darwinUserRecord(names []string, uid, shell string, auth ...string) string {
	list := func(vs []string) string {
		s := "<array>"
		for _, v := range vs {
			s += "<string>" + v + "</string>"
		}
		return s + "</array>"
	}
	r := "<dict><key>dsAttrTypeStandard:RecordName</key>" + list(names) +
		"<key>dsAttrTypeStandard:UniqueID</key>" + list([]string{uid}) +
		"<key>dsAttrTypeStandard:UserShell</key>" + list([]string{shell})
	if len(auth) > 0 {
		r += "<key>dsAttrTypeStandard:AuthenticationAuthority</key>" + list(auth)
	}
	return r + "</dict>"
}

var darwinUsersFixture = darwinPlistHead + "<array>" +
	darwinUserRecord([]string{"_amavisd", "amavisd"}, "83", "/usr/bin/false") +
	darwinUserRecord([]string{"_analyticsd"}, "263", "/usr/bin/false") +
	darwinUserRecord([]string{"daemon"}, "1", "/usr/bin/false") +
	darwinUserRecord([]string{"alex", "com.apple.idms.appleid.prd.000000-00-00000000-0000-0000-0000-000000000000"}, "501", "/bin/zsh",
		";ShadowHash;HASHLIST:&lt;SALTED-SHA512-PBKDF2,SRP-RFC5054-4096-SHA512-PBKDF2&gt;", ";SecureToken;",
		";Kerberosv5;;alex@LKDC:SHA1.0000000000000000000000000000000000000000;LKDC:SHA1.0000000000000000000000000000000000000000;") +
	darwinUserRecord([]string{"sam"}, "502", "/bin/bash",
		";DisabledUser;;ShadowHash;HASHLIST:&lt;SALTED-SHA512-PBKDF2&gt;") +
	darwinUserRecord([]string{"nobody"}, "-2", "/usr/bin/false") +
	darwinUserRecord([]string{"root", `BUILTIN\Local System`}, "0", "/bin/sh") +
	"</array></plist>"

const darwinAdminsFixture = darwinPlistHead + `<dict>
	<key>dsAttrTypeStandard:GroupMembership</key>
	<array>
		<string>root</string>
		<string>alex</string>
	</array>
</dict></plist>`

func TestDarwinAccounts(t *testing.T) {
	guestOff := []byte(darwinPlistHead + `<dict><key>GuestEnabled</key><false/><key>RecentUsers</key><array><string>alex</string></array></dict></plist>`)
	got, err := darwinAccounts([]byte(darwinUsersFixture), []byte(darwinAdminsFixture), guestOff)
	if err != nil {
		t.Fatal(err)
	}
	want := &Accounts{AdminsGroup: "admin", Accounts: []Account{
		{Name: "Guest", Disabled: true},
		{Name: "alex", UID: "501", Admin: true, Shell: "/bin/zsh"},
		{Name: "sam", UID: "502", Disabled: true, Shell: "/bin/bash"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	withGuest := darwinPlistHead + "<array>" +
		darwinUserRecord([]string{"alex"}, "501", "/bin/zsh") +
		darwinUserRecord([]string{"Guest"}, "201", "/bin/bash") + "</array></plist>"
	guestOn := []byte(darwinPlistHead + `<dict><key>GuestEnabled</key><true/></dict></plist>`)
	got, err = darwinAccounts([]byte(withGuest), nil, guestOn)
	if err != nil {
		t.Fatal(err)
	}
	want = &Accounts{AdminsGroup: "admin", Accounts: []Account{
		{Name: "Guest", UID: "201", Shell: "/bin/bash"},
		{Name: "alex", UID: "501", Shell: "/bin/zsh"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("guest on: got %+v", got)
	}

	got, _ = darwinAccounts([]byte(withGuest), nil, nil)
	if len(got.Accounts) != 1 || got.Accounts[0].Name != "alex" {
		t.Fatalf("loginwindow unreadable: got %+v", got)
	}
	if _, err := darwinAccounts([]byte("dscl: DS Error"), nil, nil); err == nil {
		t.Fatal("bad dscl output gave no error")
	}
}

const darwinDiskListFixture = darwinPlistHead + `<dict>
	<key>AllDisks</key>
	<array><string>disk0</string><string>disk0s1</string><string>disk0s2</string><string>disk0s3</string><string>disk4</string></array>
	<key>VolumesFromDisks</key>
	<array/>
	<key>WholeDisks</key>
	<array><string>disk0</string><string>disk4</string></array>
</dict></plist>`

const darwinDiskInfoFixture = darwinPlistHead + `<dict>
	<key>AESHardware</key><true/>
	<key>BusProtocol</key><string>Apple Fabric</string>
	<key>DeviceIdentifier</key><string>disk0</string>
	<key>DeviceNode</key><string>/dev/disk0</string>
	<key>Internal</key><true/>
	<key>IOKitSize</key><integer>500277792768</integer>
	<key>MediaName</key><string>APPLE SSD AP0512Z</string>
	<key>SMARTDeviceSpecificKeysMayVaryNotGuaranteed</key>
	<dict>
		<key>AVAILABLE_SPARE</key><integer>100</integer>
		<key>DATA_UNITS_READ_0</key><integer>1073515821</integer>
		<key>HOST_READ_COMMANDS_0</key><integer>22289301090</integer>
		<key>MEDIA_ERRORS_0</key><integer>0</integer>
		<key>PERCENTAGE_USED</key><integer>12</integer>
		<key>POWER_ON_HOURS_0</key><integer>8385</integer>
		<key>POWER_ON_HOURS_1</key><integer>0</integer>
		<key>TEMPERATURE</key><integer>300</integer>
	</dict>
	<key>SMARTStatus</key><string>Verified</string>
	<key>Size</key><integer>500277792768</integer>
	<key>SolidState</key><true/>
	<key>VirtualOrPhysical</key><string>Unknown</string>
	<key>WholeDisk</key><true/>
</dict></plist>`

const darwinUSBDiskFixture = darwinPlistHead + `<dict>
	<key>BusProtocol</key><string>USB</string>
	<key>DeviceIdentifier</key><string>disk4</string>
	<key>MediaName</key><string>Example USB Drive Media</string>
	<key>SMARTStatus</key><string>Not Supported</string>
	<key>Size</key><integer>64023257088</integer>
	<key>SolidState</key><false/>
</dict></plist>`

const darwinSATADiskFixture = darwinPlistHead + `<dict>
	<key>BusProtocol</key><string>SATA</string>
	<key>DeviceIdentifier</key><string>disk2</string>
	<key>MediaName</key><string>Example HDD 2TB</string>
	<key>SMARTStatus</key><string>Failing</string>
	<key>TotalSize</key><integer>2000398934016</integer>
	<key>SolidState</key><false/>
</dict></plist>`

const darwinProfilerFixture = `{
  "SPNVMeDataType" : [
    {"_items":[{"_name":"APPLE SSD AP0512Z","bsd_name":"disk0","device_model":"APPLE SSD AP0512Z","device_serial":"TESTSERIAL0001","size_in_bytes":500277792768,"smart_status":"Verified"}],"_name":"Apple SSD Controller"}
  ],
  "SPSerialATADataType" : [
    {"_items":[{"_name":"Example HDD 2TB","bsd_name":"disk2","device_serial":"  TESTSERIAL0002 "}],"_name":"SATA Controller"}
  ]
}`

func TestDarwinDisks(t *testing.T) {
	whole, err := darwinWholeDisks([]byte(darwinDiskListFixture))
	if err != nil || !reflect.DeepEqual(whole, []string{"disk0", "disk4"}) {
		t.Fatalf("whole disks: %v %v", whole, err)
	}

	serials, nvme := darwinSerials([]byte(darwinProfilerFixture))
	if !reflect.DeepEqual(serials, map[string]string{"disk0": "TESTSERIAL0001", "disk2": "TESTSERIAL0002"}) ||
		!reflect.DeepEqual(nvme, map[string]bool{"disk0": true}) {
		t.Fatalf("serials %v nvme %v", serials, nvme)
	}

	u := func(n uint64) *uint64 { return &n }
	f := func(n float64) *float64 { return &n }
	for _, tc := range []struct {
		name string
		info string
		nvme bool
		want PhysicalDisk
	}{
		{"apple silicon", darwinDiskInfoFixture, true, PhysicalDisk{
			Device: "disk0", Model: "APPLE SSD AP0512Z", Size: 500277792768, Type: "nvme",
			SMART: &SMART{Passed: true, Temperature: f(27), PowerOnHours: u(8385), WearPercent: f(12)},
		}},
		{"apple fabric without the profiler", darwinDiskInfoFixture, false, PhysicalDisk{
			Device: "disk0", Model: "APPLE SSD AP0512Z", Size: 500277792768, Type: "nvme",
			SMART: &SMART{Passed: true, Temperature: f(27), PowerOnHours: u(8385), WearPercent: f(12)},
		}},
		{"usb stick", darwinUSBDiskFixture, false, PhysicalDisk{
			Device: "disk4", Model: "Example USB Drive Media", Size: 64023257088,
		}},
		{"failing sata disk", darwinSATADiskFixture, false, PhysicalDisk{
			Device: "disk2", Model: "Example HDD 2TB", Size: 2000398934016, Type: "hdd", SMART: &SMART{Passed: false},
		}},
	} {
		got, err := darwinDisk([]byte(tc.info), tc.nvme)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v (smart %+v) err %v", tc.name, got, got.SMART, err)
		}
	}
}

// Shaped as smartmontools 7.4 prints them; smartctl wasn't installed on the
// capturing Mac.
const darwinSmartctlATA = `{
  "json_format_version": [1, 0],
  "smartctl": {"version": [7, 4], "exit_status": 4},
  "device": {"name": "/dev/disk2", "type": "ata"},
  "model_name": "Example HDD 2TB",
  "serial_number": "TESTSERIAL0002",
  "smart_status": {"passed": true},
  "ata_smart_attributes": {"revision": 16, "table": [
    {"id": 1, "name": "Raw_Read_Error_Rate", "raw": {"value": 0, "string": "0"}},
    {"id": 5, "name": "Reallocated_Sector_Ct", "raw": {"value": 8, "string": "8"}},
    {"id": 9, "name": "Power_On_Hours", "raw": {"value": 12000, "string": "12000"}}
  ]},
  "power_on_time": {"hours": 12000},
  "temperature": {"current": 41},
  "endurance_used": {"indicator": {"percentage_used": 3}}
}`

const darwinSmartctlNVMe = `{
  "smartctl": {"version": [7, 4], "exit_status": 0},
  "device": {"name": "/dev/disk0", "type": "nvme"},
  "model_name": "APPLE SSD AP0512Z",
  "serial_number": "TESTSERIAL0001",
  "smart_status": {"passed": false, "nvme": {"value": 4}},
  "nvme_smart_health_information_log": {"critical_warning": 4, "temperature": 52, "percentage_used": 91, "power_on_hours": 9001, "media_errors": 0},
  "temperature": {"current": 52},
  "power_on_time": {"hours": 9001}
}`

func TestDarwinSmartctl(t *testing.T) {
	u := func(n uint64) *uint64 { return &n }
	f := func(n float64) *float64 { return &n }

	d := PhysicalDisk{Device: "disk2", Size: 1}
	darwinSmartctl(&d, []byte(darwinSmartctlATA))
	want := PhysicalDisk{Device: "disk2", Model: "Example HDD 2TB", Serial: "TESTSERIAL0002", Size: 1,
		SMART: &SMART{Passed: true, Temperature: f(41), PowerOnHours: u(12000), Reallocated: u(8), WearPercent: f(3)}}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("ata: got %+v smart %+v", d, d.SMART)
	}

	d, _ = darwinDisk([]byte(darwinDiskInfoFixture), true)
	d.Serial = "FROMPROFILER"
	darwinSmartctl(&d, []byte(darwinSmartctlNVMe))
	if d.Serial != "FROMPROFILER" || d.SMART.Passed || *d.SMART.WearPercent != 91 || *d.SMART.PowerOnHours != 9001 ||
		*d.SMART.Temperature != 52 || d.SMART.Reallocated != nil {
		t.Errorf("nvme: got %+v smart %+v", d, d.SMART)
	}

	// A sleeping drive (-n standby) prints no verdict: diskutil's stays.
	d, _ = darwinDisk([]byte(darwinDiskInfoFixture), true)
	darwinSmartctl(&d, []byte(`{"smartctl":{"exit_status":2},"device":{"name":"/dev/disk0"}}`))
	if !d.SMART.Passed || *d.SMART.WearPercent != 12 {
		t.Errorf("standby: got %+v", d.SMART)
	}
	darwinSmartctl(&d, []byte("not json"))
	if !d.SMART.Passed {
		t.Error("bad JSON changed the disk")
	}
}

func TestDarwinSensors(t *testing.T) {
	got := darwinSensors([]gosensors.TemperatureStat{
		{SensorKey: "PMU tdie1", Temperature: 39.280670166015625},
		{SensorKey: "PMU tcal", Temperature: 51.850006103515625},
		{SensorKey: "noname", Temperature: 0},
		{SensorKey: "PMU2 tdev3", Temperature: -1.393218994140625},
		{SensorKey: "NAND CH0 temp", Temperature: 27},
		{SensorKey: "gas gauge battery", Temperature: 25.399993896484375},
		{SensorKey: "TC0P", Temperature: 55.25, High: 90, Critical: 105},
		{SensorKey: "TG0D", Temperature: 0},
	})
	hi, crit := 90.0, 105.0
	want := []Sensor{
		{Name: "CPU proximity", Kind: "temperature", Value: 55.3, High: &hi, Critical: &crit},
		{Name: "NAND CH0 temp", Kind: "temperature", Value: 27},
		{Name: "PMU tdie1", Kind: "temperature", Value: 39.3},
		{Name: "gas gauge battery", Kind: "temperature", Value: 25.4},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := darwinSensors(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil: %+v", got)
	}
}

func TestDarwinPlist(t *testing.T) {
	v, err := darwinPlist([]byte(darwinPlistHead + `<dict>
	<key>s</key><string>a &amp; b</string>
	<key>empty</key><string/>
	<key>i</key><integer>-2</integer>
	<key>big</key><integer>18446744073709551615</integer>
	<key>r</key><real>1.5</real>
	<key>d</key><data>
	aGVsbG8=
	</data>
	<key>nested</key><array><dict><key>t</key><true/></dict><array/></array>
	<key>dangling</key>
</dict></plist>`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"s": "a & b", "empty": "", "i": int64(-2), "big": uint64(18446744073709551615), "r": 1.5,
		"d": []byte("hello"), "nested": []any{map[string]any{"t": true}, []any{}},
	}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %#v", v)
	}
	if _, err := darwinPlist([]byte("<plist><dict><key>x</key>")); err == nil {
		t.Fatal("truncated plist gave no error")
	}
}
