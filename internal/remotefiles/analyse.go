package remotefiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"bridge/internal/protocol"
)

const (
	// entropyBytes: entropy is worked out over the start of a larger file.
	entropyBytes    = 16 << 20
	interpreterMax  = 255
	lcCodeSignature = 0x1d
)

func analyse(ctx context.Context, a protocol.AnalyseArgs) (*protocol.AnalyseResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head, err := sniff(f)
	if err != nil {
		return nil, err
	}

	h := sha256.New()
	var (
		counts  [256]int64
		counted int64
		size    int64
		buf     = make([]byte, 64<<10)
	)
	r := ctxReader{ctx, f}
	for {
		n, err := r.Read(buf)
		h.Write(buf[:n])
		size += int64(n)
		for _, b := range buf[:min(int64(n), entropyBytes-counted)] {
			counts[b]++
		}
		counted = min(counted+int64(n), entropyBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	res := &protocol.AnalyseResult{
		Path:    path,
		Size:    size,
		SHA256:  hex.EncodeToString(h.Sum(nil)),
		Entropy: entropy(counts[:], counted),
	}
	res.Kind = kindOf(f, head, res)
	return res, nil
}

func entropy(counts []int64, total int64) float64 {
	if total == 0 {
		return 0
	}
	var e float64
	for _, c := range counts {
		if c > 0 {
			p := float64(c) / float64(total)
			e -= p * math.Log2(p)
		}
	}
	return math.Round(e*10000) / 10000
}

// kindOf tells what the file is from its first bytes, filling in what the
// executable formats say about themselves. A file the parsers choke on is
// "binary".
func kindOf(f *os.File, head []byte, res *protocol.AnalyseResult) (kind protocol.AnalyseKind) {
	defer func() {
		if recover() != nil {
			res.Arch, res.Interpreter, res.Imports, res.Signed = "", "", nil, nil
			kind = protocol.KindBinary
		}
	}()
	switch {
	case bytes.HasPrefix(head, []byte("\x7fELF")):
		if analyseELF(f, res) {
			return protocol.KindELF
		}
	case bytes.HasPrefix(head, []byte("MZ")):
		if analysePE(f, res) {
			return protocol.KindPE
		}
	case isMachO(head):
		if analyseMachO(f, res) {
			return protocol.KindMachO
		}
	case bytes.HasPrefix(head, []byte("#!")):
		line, _, _ := bytes.Cut(head[2:], []byte("\n"))
		res.Interpreter = cutText(strings.TrimSpace(string(line)), interpreterMax)
		return protocol.KindScript
	case isArchive(head):
		return protocol.KindArchive
	case !looksBinary(head):
		return protocol.KindText
	}
	return protocol.KindBinary
}

func isMachO(head []byte) bool {
	if len(head) < 4 {
		return false
	}
	switch binary.BigEndian.Uint32(head) {
	case macho.Magic32, macho.Magic64, macho.MagicFat, 0xcefaedfe, 0xcffaedfe:
		return true
	}
	return false
}

func isArchive(head []byte) bool {
	for _, magic := range []string{
		"PK\x03\x04", "PK\x05\x06", // zip, jar, apk, docx…
		"\x1f\x8b",           // gzip
		"BZh",                // bzip2
		"\xfd7zXZ\x00",       // xz
		"\x28\xb5\x2f\xfd",   // zstd
		"7z\xbc\xaf\x27\x1c", // 7-Zip
		"Rar!\x1a\x07",       // RAR
		"!<arch>\n",          // ar, .deb
		"MSCF",               // cabinet
		"\xed\xab\xee\xdb",   // rpm
		"xar!",               // xar, .pkg
		"\x04\x22\x4d\x18",   // lz4
	} {
		if bytes.HasPrefix(head, []byte(magic)) {
			return true
		}
	}
	return len(head) >= 262 && string(head[257:262]) == "ustar"
}

func analyseELF(f *os.File, res *protocol.AnalyseResult) bool {
	e, err := elf.NewFile(f)
	if err != nil {
		return false
	}
	res.Arch = elfArch(e)
	for _, p := range e.Progs {
		if p.Type == elf.PT_INTERP {
			b := make([]byte, min(p.Filesz, interpreterMax+1))
			n, _ := p.ReadAt(b, 0)
			res.Interpreter = cutText(string(bytes.TrimRight(b[:n], "\x00")), interpreterMax)
		}
	}
	libs, _ := e.ImportedLibraries()
	syms, _ := e.ImportedSymbols()
	names := make([]string, 0, len(syms))
	for _, s := range syms {
		names = append(names, symbolAt(s.Name, s.Library))
	}
	res.Imports = imports(libs, names)
	return true
}

func elfArch(e *elf.File) string {
	switch e.Machine {
	case elf.EM_X86_64:
		return "amd64"
	case elf.EM_386:
		return "386"
	case elf.EM_AARCH64:
		return "arm64"
	case elf.EM_ARM:
		return "arm"
	case elf.EM_RISCV:
		if e.Class == elf.ELFCLASS64 {
			return "riscv64"
		}
		return "riscv32"
	case elf.EM_PPC64:
		if e.Data == elf.ELFDATA2LSB {
			return "ppc64le"
		}
		return "ppc64"
	case elf.EM_S390:
		return "s390x"
	case elf.EM_LOONGARCH:
		return "loong64"
	case elf.EM_MIPS:
		return "mips"
	}
	return strings.ToLower(strings.TrimPrefix(e.Machine.String(), "EM_"))
}

func analysePE(f *os.File, res *protocol.AnalyseResult) bool {
	p, err := pe.NewFile(f)
	if err != nil {
		return false
	}
	switch p.Machine {
	case pe.IMAGE_FILE_MACHINE_AMD64:
		res.Arch = "amd64"
	case pe.IMAGE_FILE_MACHINE_I386:
		res.Arch = "386"
	case pe.IMAGE_FILE_MACHINE_ARM64:
		res.Arch = "arm64"
	case pe.IMAGE_FILE_MACHINE_ARMNT, pe.IMAGE_FILE_MACHINE_ARM:
		res.Arch = "arm"
	default:
		res.Arch = fmt.Sprintf("0x%04x", p.Machine)
	}
	var security pe.DataDirectory
	switch h := p.OptionalHeader.(type) {
	case *pe.OptionalHeader32:
		if len(h.DataDirectory) > pe.IMAGE_DIRECTORY_ENTRY_SECURITY {
			security = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
		}
	case *pe.OptionalHeader64:
		if len(h.DataDirectory) > pe.IMAGE_DIRECTORY_ENTRY_SECURITY {
			security = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
		}
	}
	signed := security.Size > 0 && security.VirtualAddress > 0
	res.Signed = &signed
	// debug/pe answers imports as "symbol:library".
	syms, _ := p.ImportedSymbols()
	var libs, names []string
	seen := map[string]bool{}
	for _, s := range syms {
		name, lib, _ := strings.Cut(s, ":")
		if lib != "" && !seen[strings.ToLower(lib)] {
			seen[strings.ToLower(lib)] = true
			libs = append(libs, lib)
		}
		names = append(names, symbolAt(name, lib))
	}
	res.Imports = imports(libs, names)
	return true
}

func analyseMachO(f *os.File, res *protocol.AnalyseResult) bool {
	var files []*macho.File
	if fat, err := macho.NewFatFile(f); err == nil {
		for _, a := range fat.Arches {
			files = append(files, a.File)
		}
	} else if m, err := macho.NewFile(f); err == nil {
		files = []*macho.File{m}
	} else {
		return false
	}
	if len(files) == 0 {
		return false
	}
	var arches, libs, names []string
	signed := true
	seen := map[string]bool{}
	for _, m := range files {
		arches = append(arches, machoArch(m.Cpu))
		if !machoSigned(m) {
			signed = false
		}
		ls, _ := m.ImportedLibraries()
		for _, l := range ls {
			if !seen[l] {
				seen[l] = true
				libs = append(libs, l)
			}
		}
		ss, _ := m.ImportedSymbols()
		for _, s := range ss {
			if !seen["\x00"+s] {
				seen["\x00"+s] = true
				names = append(names, s)
			}
		}
	}
	res.Arch = strings.Join(arches, ",")
	res.Signed = &signed
	res.Imports = imports(libs, names)
	return true
}

func machoArch(c macho.Cpu) string {
	switch c {
	case macho.CpuAmd64:
		return "amd64"
	case macho.CpuArm64:
		return "arm64"
	case macho.Cpu386:
		return "386"
	case macho.CpuArm:
		return "arm"
	case macho.CpuPpc:
		return "ppc"
	case macho.CpuPpc64:
		return "ppc64"
	}
	return strings.ToLower(strings.TrimPrefix(c.String(), "Cpu"))
}

func machoSigned(m *macho.File) bool {
	for _, l := range m.Loads {
		raw := l.Raw()
		if len(raw) >= 4 && m.ByteOrder.Uint32(raw) == lcCodeSignature {
			return true
		}
	}
	return false
}

func symbolAt(name, lib string) string {
	if lib == "" {
		return name
	}
	return name + "@" + lib
}

// imports is the libraries, then the symbols, AnalyseMaxImports at most.
func imports(libs, syms []string) []string {
	all := append(append([]string{}, libs...), syms...)
	if len(all) > protocol.AnalyseMaxImports {
		all = all[:protocol.AnalyseMaxImports]
	}
	if len(all) == 0 {
		return nil
	}
	return all
}
