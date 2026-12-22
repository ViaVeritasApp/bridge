package config

// RunAs says, in heartbeats and the health check, which kind of account
// terminals, commands and file sessions from ViaVeritas run as: always the
// bridge's own.
type RunAs string

const (
	// RunAsUser: the bridge runs as an ordinary account.
	RunAsUser RunAs = "user"
	// RunAsSystem: the bridge runs as the computer's administrator: root, or SYSTEM on Windows.
	RunAsSystem RunAs = "system"
)

// SessionNotices reports whether this computer's screen says when ViaVeritas
// opens a terminal or runs a command: on until someone here switches it off.
func (c Config) SessionNotices() bool { return !c.HideSessionNotices }
