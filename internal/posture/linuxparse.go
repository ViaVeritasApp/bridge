package posture

// What the Linux collectors read, parsed apart from reading it so the parsing
// is tested on every system. system_linux.go does the reading.

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// stanzas splits a file of "Key: value" paragraphs (dpkg's status, apk's
// installed db) into maps; a line that starts with a space continues the field
// above and is dropped, since nothing read here spans lines.
func stanzas(r io.Reader, sep string) []map[string]string {
	var out []map[string]string
	cur := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				out = append(out, cur)
				cur = map[string]string{}
			}
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if k, v, ok := strings.Cut(line, sep); ok {
			cur[k] = strings.TrimSpace(v)
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// parseDpkgStatus is the installed packages in /var/lib/dpkg/status.
func parseDpkgStatus(r io.Reader) []Package {
	var out []Package
	for _, s := range stanzas(r, ":") {
		status := strings.Fields(s["Status"])
		if s["Package"] == "" || len(status) == 0 || status[len(status)-1] != "installed" {
			continue
		}
		out = append(out, Package{Name: s["Package"], Version: s["Version"], Source: "dpkg"})
	}
	return out
}

// parseApkInstalled is the packages in /lib/apk/db/installed.
func parseApkInstalled(r io.Reader) []Package {
	var out []Package
	for _, s := range stanzas(r, ":") {
		if s["P"] != "" {
			out = append(out, Package{Name: s["P"], Version: s["V"], Source: "apk"})
		}
	}
	return out
}

// parsePacmanDesc is the package one /var/lib/pacman/local/*/desc describes.
func parsePacmanDesc(r io.Reader) (Package, bool) {
	p := Package{Source: "pacman"}
	var section string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			section = ""
		case strings.HasPrefix(line, "%") && strings.HasSuffix(line, "%"):
			section = line
		case section == "%NAME%" && p.Name == "":
			p.Name = line
		case section == "%VERSION%" && p.Version == "":
			p.Version = line
		}
	}
	return p, p.Name != ""
}

// rpmQueryFormat is what parseRPMList reads: name and epoch:version-release.
const rpmQueryFormat = `%{NAME}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n`

// parseRPMList is what `rpm -qa --queryformat rpmQueryFormat` printed.
func parseRPMList(b []byte) []Package {
	var out []Package
	for _, line := range strings.Split(string(b), "\n") {
		name, version, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || name == "" || name == "gpg-pubkey" {
			continue
		}
		out = append(out, Package{Name: name, Version: version, Source: "rpm"})
	}
	return out
}

// tidyPackages sorts packages by name and drops repeats (one package
// installed for two architectures).
func tidyPackages(list []Package) []Package {
	slices.SortFunc(list, func(a, b Package) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Version, b.Version))
	})
	return slices.CompactFunc(list, func(a, b Package) bool {
		return a.Name == b.Name && a.Source == b.Source && a.Version == b.Version
	})
}

var aptInst = regexp.MustCompile(`^Inst (\S+) \[([^\]]*)\] \((\S+) ([^)]*)\)`)

// parseAptSimulate is the upgrades in what `apt-get -s upgrade` printed. A
// package is a security update when one of its origins is a -security archive.
func parseAptSimulate(b []byte) []PendingUpdate {
	var out []PendingUpdate
	for _, line := range strings.Split(string(b), "\n") {
		m := aptInst.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		name, _, _ := strings.Cut(m[1], ":")
		out = append(out, PendingUpdate{
			Name: name, From: m[2], To: m[3],
			Security: strings.Contains(strings.ToLower(m[4]), "-security"),
		})
	}
	return tidyPending(out)
}

// parseDnfCheckUpdate is the packages in what `dnf check-update` (or yum's)
// printed: "name.arch version repo" lines, a long name wrapping the rest onto
// the next line, until the obsoleted packages.
func parseDnfCheckUpdate(b []byte) []PendingUpdate {
	var out []PendingUpdate
	var carry string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			carry = ""
			continue
		}
		if strings.HasPrefix(f[0], "Obsoleting") {
			break
		}
		if carry != "" {
			f = append([]string{carry}, f...)
			carry = ""
		}
		if len(f) == 1 {
			if strings.Contains(f[0], ".") {
				carry = f[0]
			}
			continue
		}
		dot := strings.LastIndex(f[0], ".")
		if len(f) != 3 || dot <= 0 || !strings.ContainsAny(f[1][:1], "0123456789") {
			continue
		}
		out = append(out, PendingUpdate{Name: f[0][:dot], To: f[1]})
	}
	return tidyPending(out)
}

// parseZypperUpdates is the updates in zypper's --xmlout list-updates or
// list-patches. A patch that isn't needed any more is left out.
func parseZypperUpdates(b []byte, security bool) ([]PendingUpdate, error) {
	var out []PendingUpdate
	d := xml.NewDecoder(bytes.NewReader(b))
	seen := false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if el.Name.Local == "stream" {
			seen = true
		}
		if el.Name.Local != "update" {
			continue
		}
		a := map[string]string{}
		for _, at := range el.Attr {
			a[at.Name.Local] = at.Value
		}
		if a["name"] == "" || (a["status"] != "" && a["status"] != "needed") {
			continue
		}
		out = append(out, PendingUpdate{
			Name: a["name"], From: a["edition-old"], To: a["edition"],
			Security: security || a["category"] == "security",
		})
	}
	if !seen {
		return nil, errors.New("not zypper's xml")
	}
	return out, nil
}

// parseApkVersion is what `apk version -l '<'` printed: "name-version < new".
func parseApkVersion(b []byte) []PendingUpdate {
	var out []PendingUpdate
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "<" {
			continue
		}
		name, from := splitApkVersion(f[0])
		out = append(out, PendingUpdate{Name: name, From: from, To: f[2]})
	}
	return tidyPending(out)
}

// splitApkVersion splits "name-1.2.3-r4" into its name and version: apk's
// versions always end in -r<release>.
func splitApkVersion(s string) (string, string) {
	i := strings.LastIndex(s, "-")
	if i <= 0 {
		return s, ""
	}
	j := strings.LastIndex(s[:i], "-")
	if j <= 0 {
		return s, ""
	}
	return s[:j], s[j+1:]
}

// parsePacmanQu is what `pacman -Qu` printed: "name old -> new".
func parsePacmanQu(b []byte) []PendingUpdate {
	var out []PendingUpdate
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "->" {
			continue
		}
		out = append(out, PendingUpdate{Name: f[0], From: f[1], To: f[3]})
	}
	return tidyPending(out)
}

func tidyPending(list []PendingUpdate) []PendingUpdate {
	slices.SortFunc(list, func(a, b PendingUpdate) int { return cmp.Compare(a.Name, b.Name) })
	out := []PendingUpdate{}
	for _, u := range list {
		if n := len(out); n > 0 && out[n-1].Name == u.Name {
			out[n-1].Security = out[n-1].Security || u.Security
			continue
		}
		out = append(out, u)
	}
	return out
}

// markSecurity sets Security on the pending updates named in security.
func markSecurity(list []PendingUpdate, security []PendingUpdate) {
	names := map[string]bool{}
	for _, s := range security {
		names[s.Name] = true
	}
	for i := range list {
		if names[list[i].Name] {
			list[i].Security = true
		}
	}
}

// parseNftRuleset reads `nft -j list ruleset`: it filters when a chain on the
// input hook drops by default or itself drops or rejects in a rule. Rules that
// only jump elsewhere don't count: kube-proxy's do so on hosts that filter
// nothing. The count is of every rule.
func parseNftRuleset(b []byte) (enabled bool, rules int, err error) {
	var doc struct {
		Nftables []map[string]json.RawMessage `json:"nftables"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return false, 0, err
	}
	type chain struct{ family, table, name string }
	inputs := map[chain]bool{}
	refusing := map[chain]bool{}
	for _, item := range doc.Nftables {
		if raw, ok := item["chain"]; ok {
			var c struct {
				Family, Table, Name, Hook, Policy string
			}
			if json.Unmarshal(raw, &c) == nil && c.Hook == "input" {
				inputs[chain{c.Family, c.Table, c.Name}] = true
				if c.Policy == "drop" {
					enabled = true
				}
			}
		}
		if raw, ok := item["rule"]; ok {
			var r struct {
				Family, Table, Chain string
				Expr                 []map[string]json.RawMessage
			}
			if json.Unmarshal(raw, &r) == nil {
				rules++
				for _, e := range r.Expr {
					if _, drop := e["drop"]; drop {
						refusing[chain{r.Family, r.Table, r.Chain}] = true
					}
					if _, reject := e["reject"]; reject {
						refusing[chain{r.Family, r.Table, r.Chain}] = true
					}
				}
			}
		}
	}
	for c := range inputs {
		if refusing[c] {
			enabled = true
		}
	}
	return enabled, rules, nil
}

// parseUfwStatus reads `ufw status`: whether it is active and how many rules
// it lists under its "--" line.
func parseUfwStatus(b []byte) (active bool, rules int) {
	under := false
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Status:"):
			active = strings.TrimSpace(strings.TrimPrefix(t, "Status:")) == "active"
		case strings.HasPrefix(t, "--"):
			under = true
		case under && t != "":
			rules++
		}
	}
	return active, rules
}

// parseIptablesS reads `iptables -S`: it filters when INPUT drops by default
// or one of its own rules drops or rejects (a jump elsewhere, as kube-proxy's,
// doesn't count). The count is of every rule.
func parseIptablesS(b []byte) (enabled bool, rules int) {
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch {
		case f[0] == "-P" && f[1] == "INPUT" && len(f) > 2 && f[2] == "DROP":
			enabled = true
		case f[0] == "-A":
			rules++
			if f[1] == "INPUT" && iptablesRefuses(f) {
				enabled = true
			}
		}
	}
	return enabled, rules
}

func iptablesRefuses(f []string) bool {
	for i := 0; i+1 < len(f); i++ {
		if (f[i] == "-j" || f[i] == "--jump") && (f[i+1] == "DROP" || f[i+1] == "REJECT") {
			return true
		}
	}
	return false
}

// lsblkBool and lsblkUint read lsblk's JSON, which older versions write as strings.
type lsblkBool bool

func (v *lsblkBool) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	*v = lsblkBool(s == "true" || s == "1")
	return nil
}

type lsblkUint uint64

func (v *lsblkUint) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		return nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	*v = lsblkUint(n)
	return err
}

type lsblkDevice struct {
	Name        string    `json:"name"`
	Type        string    `json:"type"`
	FSType      *string   `json:"fstype"`
	PKName      *string   `json:"pkname"`
	Mountpoint  *string   `json:"mountpoint"`
	Mountpoints []*string `json:"mountpoints"`
	Model       *string   `json:"model"`
	Serial      *string   `json:"serial"`
	Size        lsblkUint `json:"size"`
	Rota        lsblkBool `json:"rota"`
	Tran        *string   `json:"tran"`
}

func lsblkText(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func parseLsblk(b []byte) ([]lsblkDevice, error) {
	var doc struct {
		Blockdevices []lsblkDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	return doc.Blockdevices, nil
}

// parseLsblkVolumes reads `lsblk -J -l -o NAME,TYPE,FSTYPE,PKNAME,MOUNTPOINT(S)`:
// every mounted volume, encrypted when a dm-crypt device lies under it (LUKS
// when that device's parent is a LUKS container).
func parseLsblkVolumes(b []byte) ([]EncryptedVolume, error) {
	devs, err := parseLsblk(b)
	if err != nil {
		return nil, err
	}
	byName := map[string]lsblkDevice{}
	parents := map[string][]string{}
	for _, d := range devs {
		if _, ok := byName[d.Name]; !ok {
			byName[d.Name] = d
		}
		if p := lsblkText(d.PKName); p != "" && !slices.Contains(parents[d.Name], p) {
			parents[d.Name] = append(parents[d.Name], p)
		}
	}
	// crypt is the method of the first dm-crypt device at or under name.
	var crypt func(name string, depth int) (bool, string)
	crypt = func(name string, depth int) (bool, string) {
		d, ok := byName[name]
		if !ok || depth > 16 {
			return false, ""
		}
		if d.Type == "crypt" {
			for _, p := range parents[name] {
				if lsblkText(byName[p].FSType) == "crypto_LUKS" {
					return true, "luks"
				}
			}
			return true, ""
		}
		for _, p := range parents[name] {
			if ok, method := crypt(p, depth+1); ok {
				return true, method
			}
		}
		return false, ""
	}
	out := []EncryptedVolume{}
	done := map[string]bool{}
	for _, d := range devs {
		if done[d.Name] || d.Type == "loop" || d.Type == "rom" {
			continue
		}
		var mounts []string
		for _, m := range append([]*string{d.Mountpoint}, d.Mountpoints...) {
			if m := lsblkText(m); m != "" && !strings.HasPrefix(m, "[") {
				mounts = append(mounts, m)
			}
		}
		if len(mounts) == 0 {
			continue
		}
		done[d.Name] = true
		mount := mounts[0]
		if slices.Contains(mounts, "/") {
			mount = "/"
		}
		enc, method := crypt(d.Name, 0)
		out = append(out, EncryptedVolume{Volume: d.Name, Mount: mount, System: mount == "/", Encrypted: enc, Method: method})
	}
	slices.SortFunc(out, func(a, b EncryptedVolume) int { return cmp.Compare(a.Mount, b.Mount) })
	return out, nil
}

// parseLsblkDisks reads `lsblk -J -b -d -o NAME,MODEL,SERIAL,SIZE,ROTA,TRAN,TYPE`:
// the physical disks, without RAM disks and zram.
func parseLsblkDisks(b []byte) ([]PhysicalDisk, error) {
	devs, err := parseLsblk(b)
	if err != nil {
		return nil, err
	}
	out := []PhysicalDisk{}
	for _, d := range devs {
		if d.Type != "disk" || strings.HasPrefix(d.Name, "zram") || strings.HasPrefix(d.Name, "ram") {
			continue
		}
		disk := PhysicalDisk{Device: "/dev/" + d.Name, Model: lsblkText(d.Model), Serial: lsblkText(d.Serial), Size: uint64(d.Size)}
		switch {
		case lsblkText(d.Tran) == "nvme" || strings.HasPrefix(d.Name, "nvme"):
			disk.Type = "nvme"
		case bool(d.Rota):
			disk.Type = "hdd"
		default:
			disk.Type = "ssd"
		}
		out = append(out, disk)
	}
	slices.SortFunc(out, func(a, b PhysicalDisk) int { return cmp.Compare(a.Device, b.Device) })
	return out, nil
}

// smartctlReport reads `smartctl --json -a`: nil when it holds no health
// verdict (the disk couldn't be opened, or doesn't do SMART).
func smartctlReport(b []byte) *SMART {
	var doc struct {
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
				ID  int `json:"id"`
				Raw struct {
					Value uint64 `json:"value"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
		NVMe *struct {
			PercentageUsed *float64 `json:"percentage_used"`
		} `json:"nvme_smart_health_information_log"`
	}
	if json.Unmarshal(b, &doc) != nil || doc.SmartStatus == nil {
		return nil
	}
	s := &SMART{Passed: doc.SmartStatus.Passed}
	if doc.Temperature != nil {
		s.Temperature = doc.Temperature.Current
	}
	if doc.PowerOnTime != nil {
		s.PowerOnHours = doc.PowerOnTime.Hours
	}
	if doc.ATA != nil {
		for _, a := range doc.ATA.Table {
			if a.ID == 5 {
				v := a.Raw.Value
				s.Reallocated = &v
			}
		}
	}
	if doc.NVMe != nil {
		s.WearPercent = doc.NVMe.PercentageUsed
	}
	return s
}

type passwdEntry struct {
	name  string
	uid   int
	gid   int
	shell string
}

func parsePasswd(r io.Reader) []passwdEntry {
	var out []passwdEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 7 || strings.HasPrefix(f[0], "#") {
			continue
		}
		uid, err1 := strconv.Atoi(f[2])
		gid, err2 := strconv.Atoi(f[3])
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, passwdEntry{name: f[0], uid: uid, gid: gid, shell: f[6]})
	}
	return out
}

type shadowEntry struct {
	hash    string
	expires int // days since 1970, 0 when it doesn't
}

func parseShadow(r io.Reader) map[string]shadowEntry {
	out := map[string]shadowEntry{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 2 {
			continue
		}
		e := shadowEntry{hash: f[1]}
		if len(f) > 7 {
			e.expires, _ = strconv.Atoi(f[7])
		}
		out[f[0]] = e
	}
	return out
}

type groupEntry struct {
	gid     int
	members []string
}

func parseGroup(r io.Reader) map[string]groupEntry {
	out := map[string]groupEntry{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 4 {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		e := groupEntry{gid: gid}
		for _, m := range strings.Split(f[3], ",") {
			if m = strings.TrimSpace(m); m != "" {
				e.members = append(e.members, m)
			}
		}
		out[f[0]] = e
	}
	return out
}

// parseLoginDefsUIDMin is UID_MIN in /etc/login.defs, 1000 when it isn't set.
func parseLoginDefsUIDMin(r io.Reader) int {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "UID_MIN" {
			if n, err := strconv.Atoi(f[1]); err == nil {
				return n
			}
		}
	}
	return 1000
}

// linuxAdminGroups make a member an administrator, in the order one is named the admins group.
var linuxAdminGroups = []string{"sudo", "wheel", "admin"}

// linuxAccounts is the accounts a person signs in with: uid 0, or uid_min and
// above (not nobody), with a login shell. shadow is nil when it couldn't be read.
func linuxAccounts(passwd []passwdEntry, shadow map[string]shadowEntry, groups map[string]groupEntry, uidMin int, now time.Time) *Accounts {
	out := &Accounts{Accounts: []Account{}}
	admins := map[string]bool{}
	adminGIDs := map[int]bool{}
	for _, g := range linuxAdminGroups {
		e, ok := groups[g]
		if !ok {
			continue
		}
		if out.AdminsGroup == "" {
			out.AdminsGroup = g
		}
		adminGIDs[e.gid] = true
		for _, m := range e.members {
			admins[m] = true
		}
	}
	today := int(now.Unix() / 86400)
	for _, p := range passwd {
		human := p.uid == 0 || (p.uid >= uidMin && p.uid != 65534)
		if !human || !loginShell(p.shell) {
			continue
		}
		a := Account{
			Name: p.name, UID: strconv.Itoa(p.uid), Shell: p.shell,
			Admin: p.uid == 0 || admins[p.name] || adminGIDs[p.gid],
		}
		if s, ok := shadow[p.name]; ok {
			a.NoPassword = s.hash == ""
			a.Disabled = strings.HasPrefix(s.hash, "!") || strings.HasPrefix(s.hash, "*") ||
				(s.expires > 0 && s.expires <= today)
		}
		out.Accounts = append(out.Accounts, a)
	}
	slices.SortFunc(out.Accounts, func(a, b Account) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func loginShell(shell string) bool {
	if shell == "" {
		return false
	}
	switch filepath.Base(shell) {
	case "nologin", "false", "sync", "halt", "shutdown", "true":
		return false
	}
	return true
}

// lastlogRecord is the size of one struct lastlog in /var/log/lastlog: a
// 32-bit time, then the terminal (32 bytes) and the host (256), at uid × size.
const lastlogRecord = 4 + 32 + 256

// lastlogAt is when uid last signed in, as /var/log/lastlog says; nil when never.
func lastlogAt(r io.ReaderAt, uid int) *time.Time {
	var b [4]byte
	if _, err := r.ReadAt(b[:], int64(uid)*lastlogRecord); err != nil {
		return nil
	}
	sec := int32(binary.NativeEndian.Uint32(b[:]))
	if sec <= 0 {
		return nil
	}
	t := time.Unix(int64(sec), 0).UTC()
	return &t
}

// hwmonFans is every fan under root (/sys/class/hwmon): fanN_input in RPM,
// named after its chip and its label.
func hwmonFans(root string) []Sensor {
	inputs, _ := filepath.Glob(filepath.Join(root, "hwmon*", "fan*_input"))
	var out []Sensor
	for _, in := range inputs {
		raw, err := os.ReadFile(in)
		if err != nil {
			continue
		}
		rpm, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err != nil {
			continue
		}
		dir := filepath.Dir(in)
		fan := strings.TrimSuffix(filepath.Base(in), "_input")
		label := fan
		if b, err := os.ReadFile(filepath.Join(dir, fan+"_label")); err == nil && strings.TrimSpace(string(b)) != "" {
			label = strings.TrimSpace(string(b))
		}
		name := label
		if b, err := os.ReadFile(filepath.Join(dir, "name")); err == nil && strings.TrimSpace(string(b)) != "" {
			name = strings.TrimSpace(string(b)) + " " + label
		}
		out = append(out, Sensor{Name: name, Kind: "fan", Value: rpm})
	}
	return out
}

// parseAptUnattended reads `apt-config dump`: whether APT::Periodic::Unattended-Upgrade is on.
func parseAptUnattended(b []byte) bool {
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || k != "APT::Periodic::Unattended-Upgrade" {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `";`)
		if v == "always" {
			return true
		}
		n, err := strconv.Atoi(v)
		return err == nil && n > 0
	}
	return false
}

// parseApplyUpdates reads dnf-automatic's or yum-cron's config: apply_updates = yes.
func parseApplyUpdates(r io.Reader) bool {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok && strings.TrimSpace(k) == "apply_updates" {
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "yes", "true", "1", "on":
				return true
			}
			return false
		}
	}
	return false
}
