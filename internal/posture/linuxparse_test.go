package posture

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseDpkgStatus(t *testing.T) {
	status := `Package: libc6
Status: install ok installed
Architecture: amd64
Version: 2.35-0ubuntu3.4
Description: GNU C Library
 continues here: not a field

Package: libc6
Status: install ok installed
Architecture: i386
Version: 2.35-0ubuntu3.4

Package: oldpkg
Status: deinstall ok config-files
Version: 1.0

Package: held
Status: hold ok installed
Version: 3.1
`
	got := tidyPackages(parseDpkgStatus(strings.NewReader(status)))
	want := []Package{
		{Name: "held", Version: "3.1", Source: "dpkg"},
		{Name: "libc6", Version: "2.35-0ubuntu3.4", Source: "dpkg"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseApkInstalled(t *testing.T) {
	db := "C:Q1abc=\nP:musl\nV:1.2.4-r2\nA:x86_64\n\nP:busybox\nV:1.36.1-r5\n"
	got := parseApkInstalled(strings.NewReader(db))
	want := []Package{{Name: "musl", Version: "1.2.4-r2", Source: "apk"}, {Name: "busybox", Version: "1.36.1-r5", Source: "apk"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParsePacmanDesc(t *testing.T) {
	desc := "%NAME%\nlinux\n\n%VERSION%\n6.6.2.arch1-1\n\n%DESC%\nThe Linux kernel\n"
	got, ok := parsePacmanDesc(strings.NewReader(desc))
	if !ok || got != (Package{Name: "linux", Version: "6.6.2.arch1-1", Source: "pacman"}) {
		t.Fatalf("got %+v %v", got, ok)
	}
	if _, ok := parsePacmanDesc(strings.NewReader("%DESC%\nnothing\n")); ok {
		t.Fatal("a desc without a name")
	}
}

func TestParseRPMList(t *testing.T) {
	out := "bash\t5.1.8-6.el9\ngpg-pubkey\t8483c65d-5ccc5b19\nopenssl\t1:3.0.7-24.el9\n\n"
	got := parseRPMList([]byte(out))
	want := []Package{{Name: "bash", Version: "5.1.8-6.el9", Source: "rpm"}, {Name: "openssl", Version: "1:3.0.7-24.el9", Source: "rpm"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseAptSimulate(t *testing.T) {
	out := `NOTE: This is only a simulation!
Reading package lists...
Calculating upgrade...
The following packages will be upgraded:
  libc6 tzdata
Inst libc6 [2.35-0ubuntu3.1] (2.35-0ubuntu3.4 Ubuntu:22.04/jammy-updates, Ubuntu:22.04/jammy-security [amd64])
Inst libc6:i386 [2.35-0ubuntu3.1] (2.35-0ubuntu3.4 Ubuntu:22.04/jammy-updates [i386])
Inst tzdata [2023c-0ubuntu0.22.04.1] (2024a-0ubuntu0.22.04 Ubuntu:22.04/jammy-updates [all])
Inst newdep (1.0-1 Ubuntu:22.04/jammy [amd64])
Inst openssl [3.0.11-1~deb12u1] (3.0.11-1~deb12u2 Debian-Security:12/stable-security [amd64]) []
Conf libc6 (2.35-0ubuntu3.4 Ubuntu:22.04/jammy-updates [amd64])
`
	got := parseAptSimulate([]byte(out))
	want := []PendingUpdate{
		{Name: "libc6", From: "2.35-0ubuntu3.1", To: "2.35-0ubuntu3.4", Security: true},
		{Name: "openssl", From: "3.0.11-1~deb12u1", To: "3.0.11-1~deb12u2", Security: true},
		{Name: "tzdata", From: "2023c-0ubuntu0.22.04.1", To: "2024a-0ubuntu0.22.04"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := parseAptSimulate(nil); got == nil || len(got) != 0 {
		t.Fatalf("nothing pending should be an empty list, got %#v", got)
	}
}

func TestParseDnfCheckUpdate(t *testing.T) {
	out := `
kernel.x86_64                         5.14.0-362.13.1.el9_3           baseos
openssl-libs.x86_64                   1:3.0.7-25.el9_3                baseos
a-very-long-package-name-that-wraps.noarch
                                      2.0-1.el9                       appstream
openssl-libs.i686                     1:3.0.7-25.el9_3                baseos
Obsoleting Packages
grub2-tools.x86_64                    1:2.06-70.el9                   baseos
`
	got := parseDnfCheckUpdate([]byte(out))
	want := []PendingUpdate{
		{Name: "a-very-long-package-name-that-wraps", To: "2.0-1.el9"},
		{Name: "kernel", To: "5.14.0-362.13.1.el9_3"},
		{Name: "openssl-libs", To: "1:3.0.7-25.el9_3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	sec := parseDnfCheckUpdate([]byte("kernel.x86_64  5.14.0-362.13.1.el9_3  baseos\n"))
	markSecurity(got, sec)
	if !got[1].Security || got[0].Security || got[2].Security {
		t.Fatalf("security marks: %+v", got)
	}
}

func TestParseZypperUpdates(t *testing.T) {
	lu := `<?xml version='1.0'?>
<stream>
<update-status version="0.6">
<update-list>
<update name="libopenssl3" edition="3.0.8-150500.5.20.1" arch="x86_64" kind="package" edition-old="3.0.8-150500.5.14.1">
<summary>Secure Sockets</summary>
<source url="http://example/update" alias="repo-update"/>
</update>
</update-list>
</update-status>
</stream>`
	got, err := parseZypperUpdates([]byte(lu), false)
	want := []PendingUpdate{{Name: "libopenssl3", From: "3.0.8-150500.5.14.1", To: "3.0.8-150500.5.20.1"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v %v", got, err)
	}
	lp := `<?xml version='1.0'?>
<stream><update-status version="0.6"><update-list>
<update name="openSUSE-SLE-15.5-2024-1234" edition="1" arch="noarch" kind="patch" status="needed" category="security" severity="important"/>
<update name="openSUSE-SLE-15.5-2024-1000" edition="1" arch="noarch" kind="patch" status="applied" category="security"/>
</update-list></update-status></stream>`
	got, err = parseZypperUpdates([]byte(lp), true)
	want = []PendingUpdate{{Name: "openSUSE-SLE-15.5-2024-1234", To: "1", Security: true}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v %v", got, err)
	}
	if _, err := parseZypperUpdates([]byte("Repository 'x' is out-of-date."), false); err == nil {
		t.Fatal("plain text read as zypper's xml")
	}
}

func TestParseApkVersion(t *testing.T) {
	out := "Installed:                                Available:\nbusybox-1.36.1-r5                       < 1.36.1-r7\nlibcrypto3-3.1.4-r1                     < 3.1.4-r3\n"
	got := parseApkVersion([]byte(out))
	want := []PendingUpdate{
		{Name: "busybox", From: "1.36.1-r5", To: "1.36.1-r7"},
		{Name: "libcrypto3", From: "3.1.4-r1", To: "3.1.4-r3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParsePacmanQu(t *testing.T) {
	out := "linux 6.6.1.arch1-1 -> 6.6.2.arch1-1\nfirefox 120.0-1 -> 120.0.1-1 [ignored]\n"
	got := parsePacmanQu([]byte(out))
	want := []PendingUpdate{{Name: "firefox", From: "120.0-1", To: "120.0.1-1"}, {Name: "linux", From: "6.6.1.arch1-1", To: "6.6.2.arch1-1"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseNftRuleset(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		enabled bool
		rules   int
	}{
		{"drop policy", `{"nftables":[{"metainfo":{"version":"1.0.6"}},{"table":{"family":"inet","name":"filter"}},
			{"chain":{"family":"inet","table":"filter","name":"input","hook":"input","prio":0,"policy":"drop"}},
			{"rule":{"family":"inet","table":"filter","chain":"input","expr":[]}},
			{"rule":{"family":"inet","table":"filter","chain":"input","expr":[]}}]}`, true, 2},
		{"a reject on input", `{"nftables":[{"chain":{"family":"ip","table":"filter","name":"INPUT","hook":"input","policy":"accept"}},
			{"rule":{"family":"ip","table":"filter","chain":"INPUT","expr":[{"accept":null}]}},
			{"rule":{"family":"ip","table":"filter","chain":"INPUT","expr":[{"reject":{"type":"icmpx"}}]}}]}`, true, 2},
		{"only jumps on input (kube-proxy)", `{"nftables":[{"chain":{"family":"ip","table":"filter","name":"INPUT","hook":"input","policy":"accept"}},
			{"chain":{"family":"ip","table":"filter","name":"KUBE-FIREWALL"}},
			{"rule":{"family":"ip","table":"filter","chain":"INPUT","expr":[{"jump":{"target":"KUBE-FIREWALL"}}]}},
			{"rule":{"family":"ip","table":"filter","chain":"KUBE-FIREWALL","expr":[{"drop":null}]}}]}`, false, 2},
		{"only forward", `{"nftables":[{"chain":{"family":"ip","table":"filter","name":"INPUT","hook":"input","policy":"accept"}},
			{"chain":{"family":"ip","table":"filter","name":"FORWARD","hook":"forward","policy":"drop"}},
			{"rule":{"family":"ip","table":"filter","chain":"FORWARD","expr":[]}}]}`, false, 1},
		{"empty", `{"nftables":[{"metainfo":{"version":"1.0.6"}}]}`, false, 0},
	}
	for _, c := range cases {
		on, n, err := parseNftRuleset([]byte(c.in))
		if err != nil || on != c.enabled || n != c.rules {
			t.Errorf("%s: got %v %d %v", c.name, on, n, err)
		}
	}
}

func TestParseUfwStatus(t *testing.T) {
	out := "Status: active\n\nTo                         Action      From\n--                         ------      ----\n22/tcp                     ALLOW       Anywhere\n22/tcp (v6)                ALLOW       Anywhere (v6)\n"
	if on, n := parseUfwStatus([]byte(out)); !on || n != 2 {
		t.Fatalf("got %v %d", on, n)
	}
	if on, n := parseUfwStatus([]byte("Status: inactive\n")); on || n != 0 {
		t.Fatalf("got %v %d", on, n)
	}
}

func TestParseIptablesS(t *testing.T) {
	cases := []struct {
		in      string
		enabled bool
		rules   int
	}{
		{"-P INPUT DROP\n-P FORWARD DROP\n-P OUTPUT ACCEPT\n-A INPUT -i lo -j ACCEPT\n", true, 1},
		{"-P INPUT ACCEPT\n-P FORWARD DROP\n-N DOCKER\n-A FORWARD -j DOCKER\n", false, 1},
		{"-P INPUT ACCEPT\n-A INPUT -p tcp --dport 22 -j ACCEPT\n", false, 1},
		{"-P INPUT ACCEPT\n-A INPUT -p tcp --dport 22 -j ACCEPT\n-A INPUT -j REJECT --reject-with icmp-host-prohibited\n", true, 2},
		{"-P INPUT ACCEPT\n-N KUBE-FIREWALL\n-A INPUT -j KUBE-FIREWALL\n-A KUBE-FIREWALL ! -s 127.0.0.0/8 -d 127.0.0.0/8 -j DROP\n", false, 2},
	}
	for i, c := range cases {
		if on, n := parseIptablesS([]byte(c.in)); on != c.enabled || n != c.rules {
			t.Errorf("%d: got %v %d", i, on, n)
		}
	}
}

func TestParseLsblkVolumes(t *testing.T) {
	// LUKS under LVM on Ubuntu, util-linux 2.37+ (mountpoints).
	luks := `{"blockdevices":[
		{"name":"nvme0n1","type":"disk","fstype":null,"pkname":null,"mountpoints":[null]},
		{"name":"nvme0n1p1","type":"part","fstype":"vfat","pkname":"nvme0n1","mountpoints":["/boot/efi"]},
		{"name":"nvme0n1p2","type":"part","fstype":"ext4","pkname":"nvme0n1","mountpoints":["/boot"]},
		{"name":"nvme0n1p3","type":"part","fstype":"crypto_LUKS","pkname":"nvme0n1","mountpoints":[null]},
		{"name":"dm_crypt-0","type":"crypt","fstype":"LVM2_member","pkname":"nvme0n1p3","mountpoints":[null]},
		{"name":"ubuntu--vg-ubuntu--lv","type":"lvm","fstype":"ext4","pkname":"dm_crypt-0","mountpoints":["/"]},
		{"name":"ubuntu--vg-swap","type":"lvm","fstype":"swap","pkname":"dm_crypt-0","mountpoints":["[SWAP]"]},
		{"name":"loop0","type":"loop","fstype":"squashfs","pkname":null,"mountpoints":["/snap/core/1"]}]}`
	got, err := parseLsblkVolumes([]byte(luks))
	want := []EncryptedVolume{
		{Volume: "ubuntu--vg-ubuntu--lv", Mount: "/", System: true, Encrypted: true, Method: "luks"},
		{Volume: "nvme0n1p2", Mount: "/boot"},
		{Volume: "nvme0n1p1", Mount: "/boot/efi"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v %v", got, err)
	}
	// Older util-linux: mountpoint, strings for numbers, btrfs mounted twice.
	plain := `{"blockdevices":[
		{"name":"sda","type":"disk","fstype":null,"pkname":null,"mountpoint":null},
		{"name":"sda1","type":"part","fstype":"btrfs","pkname":"sda","mountpoint":"/home"},
		{"name":"sda2","type":"part","fstype":"ext4","pkname":"sda","mountpoint":"/"}]}`
	got, err = parseLsblkVolumes([]byte(plain))
	want = []EncryptedVolume{{Volume: "sda2", Mount: "/", System: true}, {Volume: "sda1", Mount: "/home"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestParseLsblkDisks(t *testing.T) {
	in := `{"blockdevices":[
		{"name":"nvme0n1","model":"Samsung SSD 980 PRO 1TB ","serial":"S5GX","size":1000204886016,"rota":false,"tran":"nvme","type":"disk"},
		{"name":"sda","model":"WDC WD40EFRX","serial":"WD-1","size":"4000787030016","rota":"1","tran":"sata","type":"disk"},
		{"name":"sdb","model":"CT500MX500","serial":"X","size":500107862016,"rota":false,"tran":"sata","type":"disk"},
		{"name":"zram0","model":null,"serial":null,"size":8589934592,"rota":false,"tran":null,"type":"disk"},
		{"name":"sr0","model":"DVD","serial":null,"size":1073741312,"rota":true,"tran":"sata","type":"rom"}]}`
	got, err := parseLsblkDisks([]byte(in))
	want := []PhysicalDisk{
		{Device: "/dev/nvme0n1", Model: "Samsung SSD 980 PRO 1TB", Serial: "S5GX", Size: 1000204886016, Type: "nvme"},
		{Device: "/dev/sda", Model: "WDC WD40EFRX", Serial: "WD-1", Size: 4000787030016, Type: "hdd"},
		{Device: "/dev/sdb", Model: "CT500MX500", Serial: "X", Size: 500107862016, Type: "ssd"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSmartctlReport(t *testing.T) {
	ata := `{"smartctl":{"exit_status":4},"smart_status":{"passed":true},"temperature":{"current":34},
		"power_on_time":{"hours":21000},"ata_smart_attributes":{"table":[{"id":9,"raw":{"value":21000}},{"id":5,"raw":{"value":8}}]}}`
	s := smartctlReport([]byte(ata))
	if s == nil || !s.Passed || *s.Temperature != 34 || *s.PowerOnHours != 21000 || *s.Reallocated != 8 || s.WearPercent != nil {
		t.Fatalf("ata: %+v", s)
	}
	nvme := `{"smart_status":{"passed":false},"temperature":{"current":51},"power_on_time":{"hours":900},
		"nvme_smart_health_information_log":{"percentage_used":93}}`
	s = smartctlReport([]byte(nvme))
	if s == nil || s.Passed || *s.WearPercent != 93 || s.Reallocated != nil {
		t.Fatalf("nvme: %+v", s)
	}
	if s := smartctlReport([]byte(`{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY mode"}]}}`)); s != nil {
		t.Fatalf("standby: %+v", s)
	}
	if s := smartctlReport(nil); s != nil {
		t.Fatal("no output")
	}
}

func TestLinuxAccounts(t *testing.T) {
	passwd := parsePasswd(strings.NewReader(`root:x:0:0:root:/root:/bin/bash
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
alice:x:1000:1000:Alice:/home/alice:/bin/bash
bob:x:1001:1001::/home/bob:/bin/zsh
carol:x:1002:10::/home/carol:/bin/bash
svc:x:1003:1003::/srv:/usr/sbin/nologin
nobody:x:65534:65534:nobody:/nonexistent:/bin/sh
dave:x:1004:1004::/home/dave:/bin/bash
`))
	shadow := parseShadow(strings.NewReader(`root:*:19000:0:99999:7:::
alice:$6$abc:19000:0:99999:7:::
bob::19000:0:99999:7:::
carol:!$6$def:19000:0:99999:7:::
dave:$6$ghi:19000:0:99999:7::19500:
`))
	groups := parseGroup(strings.NewReader("root:x:0:\nwheel:x:10:\nsudo:x:27:alice\n"))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) // day 20454
	got := linuxAccounts(passwd, shadow, groups, 1000, now)
	want := &Accounts{AdminsGroup: "sudo", Accounts: []Account{
		{Name: "alice", UID: "1000", Admin: true, Shell: "/bin/bash"},
		{Name: "bob", UID: "1001", NoPassword: true, Shell: "/bin/zsh"},
		{Name: "carol", UID: "1002", Admin: true, Disabled: true, Shell: "/bin/bash"},
		{Name: "dave", UID: "1004", Disabled: true, Shell: "/bin/bash"},
		{Name: "root", UID: "0", Admin: true, Disabled: true, Shell: "/bin/bash"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if n := parseLoginDefsUIDMin(strings.NewReader("# comment\nUID_MIN\t\t\t 500\n")); n != 500 {
		t.Fatalf("UID_MIN %d", n)
	}
	if n := parseLoginDefsUIDMin(strings.NewReader("")); n != 1000 {
		t.Fatalf("UID_MIN default %d", n)
	}
}

func TestLastlogAt(t *testing.T) {
	buf := make([]byte, lastlogRecord*1002)
	binary.NativeEndian.PutUint32(buf[lastlogRecord*1000:], 1700000000)
	r := bytes.NewReader(buf)
	if got := lastlogAt(r, 1000); got == nil || !got.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("got %v", got)
	}
	if got := lastlogAt(r, 1001); got != nil {
		t.Fatalf("never signed in, got %v", got)
	}
	if got := lastlogAt(r, 5000); got != nil {
		t.Fatalf("past the file, got %v", got)
	}
}

func TestHwmonFans(t *testing.T) {
	root := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("hwmon2/name", "nct6775\n")
	write("hwmon2/fan1_input", "1200\n")
	write("hwmon2/fan2_input", "0\n")
	write("hwmon2/fan2_label", "CPU Fan\n")
	write("hwmon3/fan1_input", "garbage")
	got := hwmonFans(root)
	want := []Sensor{{Name: "nct6775 fan1", Kind: "fan", Value: 1200}, {Name: "nct6775 CPU Fan", Kind: "fan", Value: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestAutoUpdateConfigs(t *testing.T) {
	if !parseAptUnattended([]byte("APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n")) {
		t.Error("apt on")
	}
	if parseAptUnattended([]byte("APT::Periodic::Unattended-Upgrade \"0\";\n")) || parseAptUnattended(nil) {
		t.Error("apt off")
	}
	if !parseApplyUpdates(strings.NewReader("[commands]\nupgrade_type = default\napply_updates = yes\n")) {
		t.Error("dnf-automatic on")
	}
	if parseApplyUpdates(strings.NewReader("[commands]\napply_updates = no\n")) {
		t.Error("dnf-automatic off")
	}
}
