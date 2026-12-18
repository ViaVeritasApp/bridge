package protocol

import "time"

// FileOp is a file operation a FilesRequest names. Paths are absolute, and no
// operation follows a symbolic link.
type FileOp string

const (
	FileStat    FileOp = "stat"
	FileList    FileOp = "list"
	FileRead    FileOp = "read"
	FileFind    FileOp = "find"
	FileGrep    FileOp = "grep"
	FileAnalyse FileOp = "analyse"
	FileEdit    FileOp = "edit"
	FileWrite   FileOp = "write"
	FilePut     FileOp = "put"
	FileFetch   FileOp = "fetch"
	// The members' file browser's own: an AI session's are refused (CodeFileDenied).
	FileRoots  FileOp = "roots"
	FileMkdir  FileOp = "mkdir"
	FileMove   FileOp = "move"
	FileDelete FileOp = "delete"
)

// Limits of the file operations.
const (
	// StatHashBytes: stat hashes a file only up to this size.
	StatHashBytes = 64 << 20
	ListMax       = 1000

	ReadMaxLines = 2000
	ReadMaxBytes = 192 << 10

	FindMaxDepth        = 20
	FindDefaultDepth    = 8
	FindMaxResults      = 500
	FindDefaultResults  = 200
	FindMaxEntries      = 50_000
	FindTimeout         = 10 * time.Second
	GrepMaxMatches      = 500
	GrepDefaultMatches  = 100
	GrepMaxFiles        = 20_000
	GrepMaxContext      = 5
	AnalyseMaxImports   = 200
	WriteMaxInlineBytes = 48 << 10
	PutMaxBytes         = 500 << 20
	// FetchInlineTextBytes: a fetched text file up to this size comes back inline too.
	FetchInlineTextBytes = 32 << 10
)

// FileType is what a path is.
type FileType string

const (
	TypeFile    FileType = "file"
	TypeDir     FileType = "dir"
	TypeSymlink FileType = "symlink"
	TypeOther   FileType = "other"
)

type StatArgs struct {
	Path string `json:"path"`
}

// StatResult describes a path; a symbolic link is reported, never followed.
// Mode is octal ("0644"); SHA256 is there for a file up to StatHashBytes.
type StatResult struct {
	Path       string    `json:"path"`
	Type       FileType  `json:"type"`
	Size       int64     `json:"size"`
	Mode       string    `json:"mode"`
	Owner      string    `json:"owner"`
	Group      string    `json:"group"`
	MTime      time.Time `json:"mtime"`
	LinkTarget string    `json:"link_target,omitempty"`
	SHA256     string    `json:"sha256,omitempty"`
}

// ListArgs lists a folder; only members list, an AI session doesn't.
type ListArgs struct {
	Path string `json:"path"`
	Max  int    `json:"max,omitempty"`
}

type ListEntry struct {
	Name  string    `json:"name"`
	Type  FileType  `json:"type"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Mode  string    `json:"mode"`
}

type ListResult struct {
	Entries   []ListEntry `json:"entries"`
	Truncated bool        `json:"truncated"`
}

// ReadArgs reads a text file by lines, from FromLine (1 first).
type ReadArgs struct {
	Path     string `json:"path"`
	FromLine int    `json:"from_line,omitempty"`
	MaxLines int    `json:"max_lines,omitempty"`
}

type ReadResult struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	TotalLines int    `json:"total_lines"`
	FromLine   int    `json:"from_line"`
	ToLine     int    `json:"to_line"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
}

// FindArgs finds paths under Root; Type is TypeFile or TypeDir.
type FindArgs struct {
	Root                  string   `json:"root"`
	Name                  string   `json:"name,omitempty"`
	Type                  FileType `json:"type,omitempty"`
	MaxDepth              int      `json:"max_depth,omitempty"`
	ModifiedWithinMinutes *int     `json:"modified_within_minutes,omitempty"`
	MaxResults            int      `json:"max_results,omitempty"`
}

type FindMatch struct {
	Path  string    `json:"path"`
	Type  FileType  `json:"type"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// FindResult: Scanned is how many entries were looked at.
type FindResult struct {
	Matches   []FindMatch `json:"matches"`
	Truncated bool        `json:"truncated"`
	Scanned   int         `json:"scanned"`
}

// GrepArgs searches files under Root for Pattern (RE2 syntax).
type GrepArgs struct {
	Root       string `json:"root"`
	Pattern    string `json:"pattern"`
	Glob       string `json:"glob,omitempty"`
	IgnoreCase bool   `json:"ignore_case"`
	Context    int    `json:"context"`
	MaxMatches int    `json:"max_matches,omitempty"`
}

// GrepMatch is one matching line, with up to Context lines before and after it.
type GrepMatch struct {
	Path   string   `json:"path"`
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

type GrepResult struct {
	Matches      []GrepMatch `json:"matches"`
	Truncated    bool        `json:"truncated"`
	FilesScanned int         `json:"files_scanned"`
}

// AnalyseKind is what analyse takes a file for.
type AnalyseKind string

const (
	KindELF     AnalyseKind = "elf"
	KindPE      AnalyseKind = "pe"
	KindMachO   AnalyseKind = "macho"
	KindScript  AnalyseKind = "script"
	KindText    AnalyseKind = "text"
	KindArchive AnalyseKind = "archive"
	KindBinary  AnalyseKind = "binary"
)

type AnalyseArgs struct {
	Path string `json:"path"`
}

// AnalyseResult: Imports holds up to AnalyseMaxImports; Signed is left out
// where the file's kind has no signature to check.
type AnalyseResult struct {
	Path        string      `json:"path"`
	Size        int64       `json:"size"`
	SHA256      string      `json:"sha256"`
	Kind        AnalyseKind `json:"kind"`
	Entropy     float64     `json:"entropy"`
	Arch        string      `json:"arch,omitempty"`
	Interpreter string      `json:"interpreter,omitempty"`
	Imports     []string    `json:"imports,omitempty"`
	Signed      *bool       `json:"signed,omitempty"`
}

// EditArgs replaces OldText with NewText in a file whose SHA-256 is still
// ExpectSHA256: once (CodeFileAmbiguous when it occurs more than once) or
// everywhere with ReplaceAll.
type EditArgs struct {
	Path         string `json:"path"`
	OldText      string `json:"old_text"`
	NewText      string `json:"new_text"`
	ExpectSHA256 string `json:"expect_sha256"`
	ReplaceAll   bool   `json:"replace_all"`
}

type EditResult struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Diff   string `json:"diff"`
}

// WriteArgs writes Content (up to WriteMaxInlineBytes) to a file;
// ExpectSHA256 is required when the file exists.
type WriteArgs struct {
	Path         string `json:"path"`
	Content      string `json:"content"`
	ExpectSHA256 string `json:"expect_sha256,omitempty"`
	CreateDirs   bool   `json:"create_dirs"`
	Mode         string `json:"mode,omitempty"`
}

type WriteResult struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Created bool   `json:"created"`
	Diff    string `json:"diff,omitempty"`
}

// PutSource is where a put's bytes come from: exactly one of inline content,
// a file in Files, an https URL, or an upload made to a transfer. Content is a
// pointer because an empty file is content too.
type PutSource struct {
	Content    *string `json:"content,omitempty"`
	FileID     string  `json:"file_id,omitempty"`
	URL        string  `json:"url,omitempty"`
	TransferID string  `json:"transfer_id,omitempty"`
}

// One reports whether exactly one source is given.
func (s PutSource) One() bool {
	n := 0
	for _, set := range []bool{s.Content != nil, s.FileID != "", s.URL != "", s.TransferID != ""} {
		if set {
			n++
		}
	}
	return n == 1
}

// PutArgs places a file of up to PutMaxBytes at Path.
type PutArgs struct {
	Path         string    `json:"path"`
	Source       PutSource `json:"source"`
	ExpectSHA256 string    `json:"expect_sha256,omitempty"`
	Mode         string    `json:"mode,omitempty"`
}

type PutResult struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Created bool   `json:"created"`
}

type FetchArgs struct {
	Path string `json:"path"`
}

// FetchResult: Text is the file's content when it is text of up to
// FetchInlineTextBytes; a pointer because an empty file is text too.
type FetchResult struct {
	TransferID string    `json:"transfer_id"`
	URL        string    `json:"url"`
	ExpiresAt  time.Time `json:"expires_at"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	Text       *string   `json:"text,omitempty"`
}

type RootsArgs struct{}

// RootsResult: Home is the account's home folder, null when it has none;
// Roots are "/" on macOS and Linux, the drives that exist on Windows ("C:\\").
type RootsResult struct {
	Home  *string  `json:"home"`
	Roots []string `json:"roots"`
}

// MkdirArgs makes one folder; its parent must exist.
type MkdirArgs struct {
	Path string `json:"path"`
}

type MkdirResult struct {
	Path string `json:"path"`
}

// MoveArgs renames From to To, never over something there
// (CodeFileExists), never to another volume (CodeFileCrossDevice); a
// symbolic link moves as itself.
type MoveArgs struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type MoveResult struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// DeleteArgs deletes a file, a symbolic link as itself, or an empty folder
// (CodeFileNotEmpty for one with anything in it).
type DeleteArgs struct {
	Path string `json:"path"`
}

type DeleteResult struct {
	Path string `json:"path"`
}
