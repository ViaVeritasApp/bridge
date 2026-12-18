// Package posture collects the computer's state beyond its inventory, one kind
// at a time on its own cadence, and sends each kind (protocol.Posture) when it
// changed. The API grades it; the bridge never judges what it collected.
//
// Every kind's data is an object. A part that can't be read is left out (nil,
// omitted), never guessed: the API reads a missing part as unknown. The API's
// types (`bridge-posture-data.ts`) and the portal's have the same shapes.
package posture

import "time"

// Processes is the busiest processes: the top 50 by CPU and the top 50 by
// memory, together and without repeats. Command lines are never collected.
type Processes struct {
	Processes []Process `json:"processes"`
	// Total is how many processes run.
	Total int `json:"total"`
}

type Process struct {
	PID  int32  `json:"pid"`
	Name string `json:"name"`
	Exe  string `json:"exe,omitempty"`
	// User only with inventory_personal.
	User       string     `json:"user,omitempty"`
	CPUPercent float64    `json:"cpu_percent"`
	RSS        uint64     `json:"rss"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
}

// Ports is what listens for connections.
type Ports struct {
	Ports     []Port `json:"ports"`
	Truncated bool   `json:"truncated,omitempty"`
}

type Port struct {
	// Proto is tcp, tcp6, udp or udp6.
	Proto   string `json:"proto"`
	Address string `json:"address"`
	Port    uint32 `json:"port"`
	PID     int32  `json:"pid,omitempty"`
	Process string `json:"process,omitempty"`
}

// Sensors is what the computer measures of itself.
type Sensors struct {
	Sensors []Sensor `json:"sensors"`
}

type Sensor struct {
	Name string `json:"name"`
	// Kind is temperature (°C) or fan (RPM).
	Kind     string   `json:"kind"`
	Value    float64  `json:"value"`
	High     *float64 `json:"high,omitempty"`
	Critical *float64 `json:"critical,omitempty"`
}

// Disks is the physical disks, with their SMART health when smartctl (or the
// system) can tell it.
type Disks struct {
	Disks []PhysicalDisk `json:"disks"`
}

type PhysicalDisk struct {
	Device string `json:"device"`
	Model  string `json:"model,omitempty"`
	Serial string `json:"serial,omitempty"`
	Size   uint64 `json:"size"`
	// Type is ssd, hdd or nvme; empty when unknown.
	Type  string `json:"type,omitempty"`
	SMART *SMART `json:"smart,omitempty"`
}

type SMART struct {
	Passed       bool     `json:"passed"`
	Temperature  *float64 `json:"temperature,omitempty"`
	PowerOnHours *uint64  `json:"power_on_hours,omitempty"`
	Reallocated  *uint64  `json:"reallocated,omitempty"`
	WearPercent  *float64 `json:"wear_percent,omitempty"`
}

// Software is what is installed, at most MaxSoftware entries.
type Software struct {
	Software  []Package `json:"software"`
	Truncated bool      `json:"truncated,omitempty"`
}

type Package struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	// Source is dpkg, rpm, apk, pacman, brew, app, msi or registry.
	Source    string `json:"source"`
	Publisher string `json:"publisher,omitempty"`
}

// Updates is what the package manager's cache says is waiting. Nothing is
// fetched to learn it.
type Updates struct {
	// Source is apt, dnf, yum, zypper, pacman, apk, softwareupdate or windows_update.
	Source         string          `json:"source"`
	Pending        []PendingUpdate `json:"pending"`
	RebootRequired bool            `json:"reboot_required"`
	// LastCheckedAt is when the cache was last refreshed, when the system says.
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
	Truncated     bool       `json:"truncated,omitempty"`
}

type PendingUpdate struct {
	Name     string `json:"name"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Security bool   `json:"security"`
}

// Security is the protections the system has; each part only where the
// system has it (sip and gatekeeper on macOS, selinux and apparmor on Linux…).
type Security struct {
	Antivirus  []Antivirus `json:"antivirus"`
	SIP        *bool       `json:"sip,omitempty"`
	Gatekeeper *bool       `json:"gatekeeper,omitempty"`
	// SELinux is enforcing, permissive or disabled.
	SELinux     string `json:"selinux,omitempty"`
	AppArmor    *bool  `json:"apparmor,omitempty"`
	SecureBoot  *bool  `json:"secure_boot,omitempty"`
	AutoUpdates *bool  `json:"auto_updates,omitempty"`
}

type Antivirus struct {
	Name         string     `json:"name"`
	Enabled      bool       `json:"enabled"`
	UpToDate     *bool      `json:"up_to_date,omitempty"`
	SignaturesAt *time.Time `json:"signatures_at,omitempty"`
}

// Firewall is whether the computer filters what comes in.
type Firewall struct {
	Enabled bool `json:"enabled"`
	// Product is nftables, iptables, ufw, firewalld, pf, alf or windows.
	Product    string            `json:"product,omitempty"`
	Profiles   []FirewallProfile `json:"profiles,omitempty"`
	RulesCount *int              `json:"rules_count,omitempty"`
}

type FirewallProfile struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// DefaultInbound is allow or block.
	DefaultInbound string `json:"default_inbound,omitempty"`
}

// Encryption is whether each volume is encrypted.
type Encryption struct {
	Volumes []EncryptedVolume `json:"volumes"`
}

type EncryptedVolume struct {
	Volume string `json:"volume"`
	Mount  string `json:"mount,omitempty"`
	// System is the volume the system starts from.
	System    bool `json:"system,omitempty"`
	Encrypted bool `json:"encrypted"`
	// Method is luks, filevault, apfs or bitlocker.
	Method string `json:"method,omitempty"`
	// ProtectionOn is false while encryption is suspended (BitLocker).
	ProtectionOn *bool `json:"protection_on,omitempty"`
}

// Accounts is the computer's local accounts: collected only with inventory_personal.
type Accounts struct {
	Accounts []Account `json:"accounts"`
	// AdminsGroup is the group that makes an administrator (sudo, wheel, admin, Administrators).
	AdminsGroup string `json:"admins_group,omitempty"`
}

type Account struct {
	Name       string     `json:"name"`
	UID        string     `json:"uid,omitempty"`
	Admin      bool       `json:"admin"`
	Disabled   bool       `json:"disabled"`
	NoPassword bool       `json:"no_password"`
	LastLogin  *time.Time `json:"last_login,omitempty"`
	Shell      string     `json:"shell,omitempty"`
}

// Limits on what one kind carries.
const (
	TopProcesses = 50
	MaxSoftware  = 5000
	MaxPorts     = 1000
	MaxPending   = 1000
	// MaxData is the most one kind's JSON may weigh; past it the lists are cut and Truncated set.
	MaxData = 512 << 10
)
