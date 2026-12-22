// Package protocol holds what the bridge and ViaVeritas say to each other: the
// events, their messages and acks, and the codes and limits both sides check.
// The API's DTOs and the portal's types have the same shapes.
package protocol

import (
	"encoding/json"
	"time"
)

// Events asked or sent between the bridge and ViaVeritas.
const (
	// EventPosture: bridge → API, one kind of posture as collected.
	EventPosture = "posture"
	// EventFiles: API → bridge, acked with FilesAnswer.
	EventFiles = "files"
	// EventTransfer: API → bridge, acked; the bridge moves a file to or from storage.
	EventTransfer = "transfer"
	// EventDiagnostic: API → bridge, acked.
	EventDiagnostic = "diagnostic"
	// EventRTCOffer: API → bridge, acked with RTCOfferAnswer.
	EventRTCOffer = "rtc_offer"
	// EventRTCCandidate goes both ways.
	EventRTCCandidate = "rtc_candidate"
	// EventRTCState: bridge → API.
	EventRTCState = "rtc_state"
	// EventRecordingURLs: bridge → API, acked with RecordingURLsAnswer.
	EventRecordingURLs = "recording_urls"
	// EventRecordingChunk: bridge → API, acked, once a chunk is uploaded.
	EventRecordingChunk = "recording_chunk"
	// EventStreamTail: API → bridge, acked with StreamTailAnswer.
	EventStreamTail = "stream_tail"
	// EventAITouch: API → bridge, not acked; an AI session's tool call restarts its shell's idle clock.
	EventAITouch = "ai_touch"
	// EventAIExtend: API → bridge, not acked; an AI session was extended, so its shell's window ends later.
	EventAIExtend = "ai_extend"
	// EventSettings: API → bridge, acked with SettingsAnswer; opens one of the computer's settings for the person signed in at it.
	EventSettings = "settings"
)

// Settings asks the bridge to open one of its computer's settings on the screen.
type Settings struct {
	Pane string `json:"pane"`
}

// SettingsAnswer acks Settings, or refuses it with a Code (CodeSettingsUnknown,
// CodeSettingsNobody, CodeSettingsFailed) and a Message.
type SettingsAnswer struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// The settings a bridge may be asked to open.
const (
	// SettingsFullDiskAccess: macOS's Full Disk Access list, with the bridge's program shown in Finder beside it.
	SettingsFullDiskAccess = "full_disk_access"
)

// Codes a Settings is refused with.
const (
	// CodeSettingsUnknown: there is no such setting, or not on this computer.
	CodeSettingsUnknown = "settings-unknown"
	// CodeSettingsNobody: nobody is signed in at the computer to see it.
	CodeSettingsNobody = "settings-nobody"
	// CodeSettingsFailed: the computer didn't open it.
	CodeSettingsFailed = "settings-failed"
)

// PostureKind is one part of the computer's posture, collected and sent on its own.
type PostureKind string

const (
	PostureProcesses  PostureKind = "processes"
	PostureSoftware   PostureKind = "software"
	PostureUpdates    PostureKind = "updates"
	PostureSecurity   PostureKind = "security"
	PostureFirewall   PostureKind = "firewall"
	PostureEncryption PostureKind = "encryption"
	PostureAccounts   PostureKind = "accounts"
	PostureSensors    PostureKind = "sensors"
	PostureDisks      PostureKind = "disks"
	PosturePorts      PostureKind = "ports"
)

// PostureKinds is every kind of posture.
var PostureKinds = []PostureKind{
	PostureProcesses, PostureSoftware, PostureUpdates, PostureSecurity, PostureFirewall,
	PostureEncryption, PostureAccounts, PostureSensors, PostureDisks, PosturePorts,
}

// PostureStatus is how a kind of posture stands. The API works it out; the bridge never sends one.
type PostureStatus string

const (
	PostureHealthy PostureStatus = "healthy"
	PostureWarning PostureStatus = "warning"
	PostureAtRisk  PostureStatus = "at_risk"
	PostureUnknown PostureStatus = "unknown"
)

// Posture is one kind of posture as collected. Hash is over Data, so an
// unchanged kind can be told apart without reading it.
type Posture struct {
	Kind        PostureKind     `json:"kind"`
	Hash        string          `json:"hash"`
	CollectedAt time.Time       `json:"collected_at"`
	Data        json.RawMessage `json:"data"`
}

// FilesRequest is a file operation. Args is the op's own (StatArgs, ReadArgs…);
// AsAI says an AI session asked for it. SessionID names what it belongs to: a
// member's files stream (AsAI false), whose account it runs as, or the AI
// session (its ai_shell's session_id).
type FilesRequest struct {
	Op        FileOp          `json:"op"`
	Args      json.RawMessage `json:"args"`
	AsAI      bool            `json:"as_ai"`
	SessionID string          `json:"session_id,omitempty"`
}

// FilesAnswer acks a FilesRequest: OK with the op's result, or a refusal's
// Code (CodeFileNotFound…) and Message.
type FilesAnswer struct {
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// TransferDirection is which way a transfer's bytes go.
type TransferDirection string

const (
	// TransferFromBridge: the bridge PUTs the file at Path to URL.
	TransferFromBridge TransferDirection = "from_bridge"
	// TransferToBridge: the bridge GETs URL into Path.
	TransferToBridge TransferDirection = "to_bridge"
)

// Transfer has the bridge move one file between Path and storage at a presigned
// URL, or from a URL someone gave. Size and SHA256, when given to_bridge, must
// be what arrives; Mode applies to_bridge, the replaced file's kept when empty.
type Transfer struct {
	ID        string            `json:"id"`
	Direction TransferDirection `json:"direction"`
	// Source is where URL points: TransferSourceStorage (ViaVeritas's
	// presigned URL) or TransferSourceLink (a URL someone gave, to_bridge only).
	Source       TransferSource `json:"source"`
	Path         string         `json:"path"`
	URL          string         `json:"url"`
	Size         int64          `json:"size,omitempty"`
	SHA256       string         `json:"sha256,omitempty"`
	ExpectSHA256 string         `json:"expect_sha256,omitempty"`
	Mode         string         `json:"mode,omitempty"`
	// SessionID is what the transfer belongs to, always given: a member's
	// files stream, or an AI session (its ai_shell's session_id).
	SessionID string `json:"session_id,omitempty"`
}

// TransferSource is what a Transfer's URL is.
type TransferSource string

const (
	TransferSourceStorage TransferSource = "storage"
	TransferSourceLink    TransferSource = "link"
)

// TransferAnswer acks a Transfer once the bytes are moved and checked: the
// file's Size and SHA256, or a refusal's Code and Message.
type TransferAnswer struct {
	OK     bool   `json:"ok"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	// Created: to_bridge made a new file rather than replacing one.
	Created bool   `json:"created,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// Diagnostic runs one of the diagnostics by name.
type Diagnostic struct {
	Name   string          `json:"name"`
	Params json.RawMessage `json:"params,omitempty"`
}

// DiagnosticAnswer acks a Diagnostic with its Result, or a refusal.
type DiagnosticAnswer struct {
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// Diagnostics a bridge may be asked to run; any other name is CodeDiagnosticUnknown.
const (
	DiagnosticInventoryCollect = "inventory.collect"
	DiagnosticPostureCollect   = "posture.collect"
	DiagnosticProcessSnapshot  = "process.snapshot"
	DiagnosticServiceStatus    = "service.status"
	DiagnosticUpdatesCheck     = "updates.check"
	DiagnosticAgentHealth      = "agent.health"
)

// RTCOffer is the browser's offer for a session's data channel, through the API.
type RTCOffer struct {
	SessionID string `json:"session_id"`
	SDP       string `json:"sdp"`
}

// RTCOfferAnswer acks an RTCOffer with the bridge's answer, or a refusal's
// Code (CodeRTCUnavailable, CodeRTCLimit, CodeRTCInvalid) and Message.
type RTCOfferAnswer struct {
	OK      bool   `json:"ok"`
	SDP     string `json:"sdp,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// Codes an RTCOffer or a StreamTail is refused with.
const (
	// CodeRTCUnavailable: the session isn't open on the bridge, or doesn't go direct.
	CodeRTCUnavailable = "unavailable"
	// CodeRTCLimit: the bridge holds as many peer connections as it may.
	CodeRTCLimit = "limit"
	// CodeRTCInvalid: the offer couldn't be read or answered.
	CodeRTCInvalid = "invalid"
)

// ICECandidate is a candidate as WebRTC writes it in JSON (RTCIceCandidateInit).
type ICECandidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

// RTCCandidate is one ICE candidate for a session's data channel; a nil
// Candidate (null) says that side has no more.
type RTCCandidate struct {
	SessionID string        `json:"session_id"`
	Candidate *ICECandidate `json:"candidate"`
}

// RTCStateName is how a session's data channel stands.
type RTCStateName string

const (
	RTCConnected RTCStateName = "connected"
	RTCFailed    RTCStateName = "failed"
	RTCClosed    RTCStateName = "closed"
)

// RTCState tells the API how a session's data channel stands.
type RTCState struct {
	SessionID string       `json:"session_id"`
	State     RTCStateName `json:"state"`
}

// RecordingURLsMax is the most URLs one RecordingURLs asks for.
const RecordingURLsMax = 16

// RecordingURLs asks for presigned PUT URLs for Count chunks of a P2P
// terminal's recording, numbered from FromSeq.
type RecordingURLs struct {
	SessionID string `json:"session_id"`
	FromSeq   uint32 `json:"from_seq"`
	Count     int    `json:"count"`
}

// RecordingURL is where chunk Seq goes.
type RecordingURL struct {
	Seq uint32 `json:"seq"`
	URL string `json:"url"`
}

// RecordingURLsAnswer acks RecordingURLs, or refuses them with Code
// (CodeRecordingStopped) and Message.
type RecordingURLsAnswer struct {
	OK      bool           `json:"ok"`
	URLs    []RecordingURL `json:"urls"`
	Code    string         `json:"code,omitempty"`
	Message string         `json:"message,omitempty"`
}

// RecordingChunk says chunk Seq of a session's recording is uploaded.
type RecordingChunk struct {
	SessionID string `json:"session_id"`
	Seq       uint32 `json:"seq"`
	Bytes     uint32 `json:"bytes"`
	SHA256    string `json:"sha256"`
}

// RecordingChunkAnswer acks a RecordingChunk, or refuses it with Code
// (CodeRecordingStopped) and Message.
type RecordingChunkAnswer struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// CodeRecordingStopped: the session's recording is past its cap or the
// organization's for the day; the bridge records no more of it.
const CodeRecordingStopped = "recording_stopped"

// StreamTail asks for the newest output of a stream that goes direct.
type StreamTail struct {
	ID string `json:"id"`
}

// StreamTailAnswer acks a StreamTail: D, the stream's newest output in base64
// (at most 64 KiB), and Seq, the seq of the piece after it; or a refusal.
type StreamTailAnswer struct {
	OK      bool   `json:"ok"`
	Seq     uint64 `json:"seq"`
	D       string `json:"d"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// A recording chunk is gzip of at most RecordingChunkBytes of output, or of
// RecordingChunkAge of it, whichever comes first.
const (
	RecordingChunkBytes = 256 << 10
	RecordingChunkAge   = 10 * time.Second
)

// FileGetParams are a file_get stream's params. Parent is the files stream
// it belongs to, opened by the same member.
type FileGetParams struct {
	Path   string `json:"path"`
	Parent string `json:"parent"`
}

// FilePutParams are a file_put stream's params: exactly Size bytes come,
// whose SHA-256 is SHA256; ExpectSHA256 is the replaced file's.
type FilePutParams struct {
	Path         string `json:"path"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	ExpectSHA256 string `json:"expect_sha256,omitempty"`
	Parent       string `json:"parent"`
}

// Codes a file operation, a transfer or a diagnostic is refused with: the
// API's error codes without their "bridge." prefix.
const (
	CodeFileNotFound      = "file-not-found"
	CodeFileSymlink       = "file-symlink"
	CodeFileChanged       = "file-changed"
	CodeFileExists        = "file-exists"
	CodeFileTooLarge      = "file-too-large"
	CodeFileBinary        = "file-binary"
	CodeFileAmbiguous     = "file-ambiguous"
	CodeFileNoMatch       = "file-no-match"
	CodeFileDenied        = "file-denied"
	CodeFileNotEmpty      = "file-not-empty"
	CodeFileCrossDevice   = "file-cross-device"
	CodeTransferExpired   = "transfer-expired"
	CodeTransferChecksum  = "transfer-checksum"
	CodeDiagnosticUnknown = "diagnostic-unknown"
)
