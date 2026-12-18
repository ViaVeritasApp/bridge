package fileops

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"

	"bridge/internal/streams"
)

// A file_get's bytes come from the helper in frames: their length, 4 bytes
// big-endian, then the bytes (streams.ChunkSize at most). A frame of no bytes
// ends them, and the helper's answer follows on a line of its own.

var errFrame = errors.New("the helper sent a frame larger than a chunk")

func writeFrame(w io.Writer, b []byte) error {
	buf := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err := w.Write(buf)
	return err
}

// frameWriter writes what it is given as frames, keeping the first error.
type frameWriter struct {
	w   io.Writer
	err error
}

func (f *frameWriter) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	total := 0
	for len(p) > 0 {
		n := min(len(p), streams.ChunkSize)
		if f.err = writeFrame(f.w, p[:n]); f.err != nil {
			return total, f.err
		}
		p, total = p[n:], total+n
	}
	return total, nil
}

// readFrames passes each frame's bytes to deliver until the frame that ends
// them, then answers the line that follows.
func readFrames(r *bufio.Reader, deliver func([]byte) error) ([]byte, error) {
	var head [4]byte
	buf := make([]byte, streams.ChunkSize)
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return nil, err
		}
		n := binary.BigEndian.Uint32(head[:])
		if n == 0 {
			break
		}
		if n > streams.ChunkSize {
			return nil, errFrame
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return nil, err
		}
		if err := deliver(buf[:n]); err != nil {
			return nil, err
		}
	}
	line, err := r.ReadSlice('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		return nil, err
	}
	return append([]byte(nil), line...), nil
}
