package remotefiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"bridge/internal/protocol"
)

func read(ctx context.Context, a protocol.ReadArgs) (*protocol.ReadResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	from := max(a.FromLine, 1)
	lines := a.MaxLines
	if lines <= 0 || lines > protocol.ReadMaxLines {
		lines = protocol.ReadMaxLines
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
	if looksBinary(head) {
		return nil, Refuse(protocol.CodeFileBinary, "The file is binary, not text.")
	}

	h := sha256.New()
	var (
		out     bytes.Buffer
		line    = 1
		last    = from + lines - 1
		full    bool // the byte cap stopped the content
		toLine  = from - 1
		size    int64
		endedNL = true
		buf     = make([]byte, 64<<10)
	)
	r := ctxReader{ctx, f}
	for {
		n, err := r.Read(buf)
		chunk := buf[:n]
		h.Write(chunk)
		size += int64(n)
		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, '\n')
			part := chunk
			if i >= 0 {
				part = chunk[:i+1]
			}
			chunk = chunk[len(part):]
			if line >= from && line <= last && !full {
				room := protocol.ReadMaxBytes - out.Len()
				switch {
				case len(part) <= room:
					out.Write(part)
					toLine = line
				case line == from:
					// A first line longer than the cap comes back cut, so a
					// read always moves on.
					out.WriteString(cutText(string(part), room))
					toLine = line
					full = true
				default:
					if toLine == line {
						out.Truncate(lineStart(out.Bytes()))
						toLine = line - 1
					}
					full = true
				}
			}
			endedNL = i >= 0
			if endedNL {
				line++
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	total := line - 1
	if !endedNL {
		total = line
	}
	if size == 0 {
		total = 0
	}
	if toLine > total {
		toLine = total
	}
	return &protocol.ReadResult{
		Path:       path,
		SHA256:     hex.EncodeToString(h.Sum(nil)),
		Size:       size,
		TotalLines: total,
		FromLine:   from,
		ToLine:     toLine,
		Content:    out.String(),
		Truncated:  full || toLine < total,
	}, nil
}

// lineStart is where the last, unfinished line of b begins.
func lineStart(b []byte) int {
	return bytes.LastIndexByte(b, '\n') + 1
}
