// Package recording records what the bridge's sessions show (terminals and
// commands opened with record), so a session that went direct is recorded
// too. Each session's output is cut into gzip chunks of at most
// protocol.RecordingChunkBytes of it or protocol.RecordingChunkAge, numbered
// from 0, and kept in a spool on disk until it is uploaded: the bridge asks
// ViaVeritas for presigned URLs (recording_urls), PUTs each chunk there, then
// says it did (recording_chunk), both asks through the gateway. The spool
// holds at most SpoolBytes for at most SpoolAge, the oldest dropped first; it
// outlives the session, the connection and the bridge's restarts.
package recording

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/safefs"
)

const (
	// SpoolBytes is the most the spool holds on disk, its chunks as stored.
	SpoolBytes = 64 << 20
	// SpoolAge is how long a chunk waits in the spool before it is dropped.
	SpoolAge = 24 * time.Hour

	askTimeout = 15 * time.Second
	putTimeout = 2 * time.Minute
	retryIn    = 30 * time.Second
	refusedFor = 5 * time.Minute
	idleCheck  = 10 * time.Minute
)

// Ask asks ViaVeritas and waits for its answer (gateway.Ask); an answer with
// an error is a *protocol.AnswerError.
type Ask func(ctx context.Context, event string, data any, timeout time.Duration) (json.RawMessage, error)

var (
	sessionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	chunkName   = regexp.MustCompile(`^([0-9]{1,10})-([0-9]{1,7})\.gz$`)
)

// chunk is one spooled chunk: its seq, the output it holds (raw bytes), its
// size on disk and when it was cut.
type chunk struct {
	session string
	seq     uint32
	raw     int
	size    int64
	at      time.Time
	path    string
}

// Spool keeps chunks on disk and uploads them.
type Spool struct {
	dir        string
	maxBytes   int64
	maxAge     time.Duration
	chunkBytes int
	chunkAge   time.Duration
	client     *http.Client
	now        func() time.Time

	mu      sync.Mutex
	chunks  map[string]map[uint32]*chunk
	total   int64
	stopped map[string]bool
	live    map[string]*Recorder
	retryAt map[string]time.Time
	// writing counts the chunks of each session being written: its folder
	// stays while any is.
	writing map[string]int
	wake    chan struct{}

	running sync.Mutex
}

// Open is the spool in dir, with the chunks a run before left there.
func Open(dir string) (*Spool, error) {
	sp := &Spool{
		dir: dir, maxBytes: SpoolBytes, maxAge: SpoolAge,
		chunkBytes: protocol.RecordingChunkBytes, chunkAge: protocol.RecordingChunkAge,
		client: storageClient(), now: time.Now,
		chunks: map[string]map[uint32]*chunk{}, stopped: map[string]bool{},
		live: map[string]*Recorder{}, retryAt: map[string]time.Time{}, writing: map[string]int{}, wake: make(chan struct{}, 1),
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sessions, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range sessions {
		path := filepath.Join(dir, d.Name())
		if !d.IsDir() || !sessionName.MatchString(d.Name()) {
			_ = os.RemoveAll(path)
			continue
		}
		files, err := os.ReadDir(path)
		if err != nil {
			continue
		}
		for _, f := range files {
			fp := filepath.Join(path, f.Name())
			m := chunkName.FindStringSubmatch(f.Name())
			info, ierr := f.Info()
			if m == nil || ierr != nil || !info.Mode().IsRegular() {
				_ = os.RemoveAll(fp)
				continue
			}
			seq, _ := strconv.ParseUint(m[1], 10, 32)
			raw, _ := strconv.Atoi(m[2])
			sp.add(&chunk{session: d.Name(), seq: uint32(seq), raw: raw, size: info.Size(), at: info.ModTime(), path: fp})
		}
		if len(sp.chunks[d.Name()]) == 0 {
			_ = os.Remove(path)
		}
	}
	sp.mu.Lock()
	sp.enforce()
	n := sp.count()
	sp.mu.Unlock()
	if n > 0 {
		logx.Info("recording", "%d recorded chunks wait to be uploaded", n)
	}
	return sp, nil
}

// storageClient PUTs to storage through the bridge's proxy settings, as
// transfers do, without following a redirect away from the URL it was given.
func storageClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = time.Minute
	return &http.Client{Transport: tr, Timeout: putTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// add indexes a chunk; s.mu is held, or nothing else runs yet.
func (sp *Spool) add(c *chunk) {
	m := sp.chunks[c.session]
	if m == nil {
		m = map[uint32]*chunk{}
		sp.chunks[c.session] = m
	}
	if old := m[c.seq]; old != nil {
		sp.total -= old.size
	}
	m[c.seq] = c
	sp.total += c.size
}

// drop removes a chunk from the index and the disk; s.mu is held.
func (sp *Spool) drop(c *chunk) {
	m := sp.chunks[c.session]
	if m == nil || m[c.seq] != c {
		return
	}
	delete(m, c.seq)
	sp.total -= c.size
	_ = os.Remove(c.path)
	if len(m) == 0 {
		delete(sp.chunks, c.session)
		delete(sp.retryAt, c.session)
		if sp.writing[c.session] == 0 {
			_ = os.Remove(filepath.Join(sp.dir, c.session))
		}
	}
}

func (sp *Spool) count() int {
	n := 0
	for _, m := range sp.chunks {
		n += len(m)
	}
	return n
}

// enforce drops chunks past SpoolAge, then the oldest while the spool is past
// SpoolBytes; s.mu is held.
func (sp *Spool) enforce() {
	now := sp.now()
	var all []*chunk
	for _, m := range sp.chunks {
		for _, c := range m {
			all = append(all, c)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].at.Equal(all[j].at) {
			return all[i].at.Before(all[j].at)
		}
		if all[i].session != all[j].session {
			return all[i].session < all[j].session
		}
		return all[i].seq < all[j].seq
	})
	dropped := 0
	for _, c := range all {
		if now.Sub(c.at) <= sp.maxAge && sp.total <= sp.maxBytes {
			break
		}
		sp.drop(c)
		dropped++
	}
	if dropped > 0 {
		logx.Warn("recording", "%d recorded chunks were dropped unsent: the spool keeps %d MiB for %s at most", dropped, sp.maxBytes>>20, sp.maxAge)
	}
}

// Start records session id; nil when id can't name a folder of the spool.
func (sp *Spool) Start(id string) *Recorder {
	if !sessionName.MatchString(id) {
		logx.Warn("recording", "session %q can't be recorded: its id isn't one", id)
		return nil
	}
	r := &Recorder{sp: sp, id: id}
	sp.mu.Lock()
	sp.live[id] = r
	sp.mu.Unlock()
	return r
}

// store writes a chunk cut from session id's output into the spool.
func (sp *Spool) store(id string, seq uint32, data []byte) {
	sp.mu.Lock()
	stopped := sp.stopped[id]
	sp.mu.Unlock()
	if stopped {
		return
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(data)
	if err := w.Close(); err != nil {
		logx.Warn("recording", "chunk %d of %s couldn't be compressed: %v", seq, short(id), err)
		return
	}
	path, err := sp.write(id, fmt.Sprintf("%d-%d.gz", seq, len(data)), gz.Bytes())
	if err != nil {
		logx.Warn("recording", "chunk %d of %s couldn't be kept: %v", seq, short(id), err)
		return
	}
	sp.mu.Lock()
	if sp.stopped[id] {
		sp.mu.Unlock()
		_ = os.Remove(path)
		return
	}
	sp.add(&chunk{session: id, seq: seq, raw: len(data), size: int64(gz.Len()), at: sp.now(), path: path})
	sp.enforce()
	sp.mu.Unlock()
	select {
	case sp.wake <- struct{}{}:
	default:
	}
}

// write puts a file in session id's folder of the spool, whole or not at all,
// readable by this account alone.
func (sp *Spool) write(id, name string, b []byte) (string, error) {
	sp.mu.Lock()
	sp.writing[id]++
	sp.mu.Unlock()
	defer func() {
		sp.mu.Lock()
		if sp.writing[id]--; sp.writing[id] == 0 {
			delete(sp.writing, id)
		}
		sp.mu.Unlock()
	}()
	dir := filepath.Join(sp.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".chunk-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := f.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := safefs.Restrict(f); err != nil {
		return fail(err)
	}
	if _, err := f.Write(b); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	path := filepath.Join(dir, name)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

// stop ends session id's recording: ViaVeritas takes no more of it.
func (sp *Spool) stop(id string) {
	sp.mu.Lock()
	sp.stopped[id] = true
	for _, c := range sp.chunks[id] {
		sp.drop(c)
	}
	r := sp.live[id]
	sp.mu.Unlock()
	if r != nil {
		r.stop()
	}
	logx.Info("recording", "ViaVeritas stopped the recording of session %s: it is past what may be recorded", short(id))
}

func (sp *Spool) ended(r *Recorder) {
	sp.mu.Lock()
	if sp.live[r.id] == r {
		delete(sp.live, r.id)
	}
	sp.mu.Unlock()
}

// Run uploads what the spool holds while ctx lasts (one connection to the
// gateway), and what comes into it meanwhile. One runs at a time.
func (sp *Spool) Run(ctx context.Context, ask Ask) {
	sp.running.Lock()
	defer sp.running.Unlock()
	for ctx.Err() == nil {
		sp.mu.Lock()
		sp.enforce()
		id, batch, wait := sp.next()
		sp.mu.Unlock()
		if id == "" {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-sp.wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		sp.upload(ctx, ask, id, batch)
	}
}

// next is the session whose chunk is oldest, of those not waiting to try
// again, with the run of chunks that follow its first (RecordingURLsMax at
// most); else how long until one may be tried; s.mu is held.
func (sp *Spool) next() (string, []*chunk, time.Duration) {
	now := sp.now()
	wait := idleCheck
	var best string
	var bestAt time.Time
	for id, m := range sp.chunks {
		if at, ok := sp.retryAt[id]; ok && at.After(now) {
			wait = min(wait, at.Sub(now))
			continue
		}
		for _, c := range m {
			if best == "" || c.at.Before(bestAt) {
				best, bestAt = id, c.at
			}
		}
	}
	if best == "" {
		return "", nil, wait
	}
	m := sp.chunks[best]
	first := uint32(0)
	set := false
	for seq := range m {
		if !set || seq < first {
			first, set = seq, true
		}
	}
	var batch []*chunk
	for seq := first; len(batch) < protocol.RecordingURLsMax; seq++ {
		c := m[seq]
		if c == nil {
			break
		}
		batch = append(batch, c)
	}
	return best, batch, 0
}

func (sp *Spool) later(id string, d time.Duration) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.retryAt[id] = sp.now().Add(d)
}

// upload sends one run of session id's chunks. When the connection goes
// meanwhile, the next connection tries again at once.
func (sp *Spool) upload(ctx context.Context, ask Ask, id string, batch []*chunk) {
	later := func(d time.Duration) {
		if ctx.Err() == nil {
			sp.later(id, d)
		}
	}
	sp.send(ctx, ask, id, batch, later)
}

func (sp *Spool) done(c *chunk) {
	sp.mu.Lock()
	sp.drop(c)
	sp.mu.Unlock()
}

// failed waits as an ask's failure says: the wait a retry gave, refusedFor
// after a refusal, retryIn when no answer came.
func failed(later func(time.Duration), err error) {
	var answer *protocol.AnswerError
	switch {
	case errors.As(err, &answer) && answer.Retry():
		later(max(answer.After, time.Second))
	case errors.As(err, &answer):
		later(refusedFor)
	default:
		later(retryIn)
	}
}

func (sp *Spool) send(ctx context.Context, ask Ask, id string, batch []*chunk, later func(time.Duration)) {
	raw, err := ask(ctx, protocol.EventRecordingURLs, protocol.RecordingURLs{SessionID: id, FromSeq: batch[0].seq, Count: len(batch)}, askTimeout)
	if err != nil {
		failed(later, err)
		return
	}
	var a protocol.RecordingURLsAnswer
	if json.Unmarshal(raw, &a) != nil {
		later(refusedFor)
		return
	}
	if !a.OK {
		if a.Code == protocol.CodeRecordingStopped {
			sp.stop(id)
			return
		}
		logx.Warn("recording", "ViaVeritas gave no place for session %s's chunks (%s): trying again later", short(id), a.Code)
		later(refusedFor)
		return
	}
	urls := map[uint32]string{}
	for _, u := range a.URLs {
		urls[u.Seq] = u.URL
	}
	for _, c := range batch {
		url, ok := urls[c.seq]
		if !ok {
			later(refusedFor)
			return
		}
		data, err := os.ReadFile(c.path)
		if err != nil {
			sp.done(c)
			continue
		}
		sum := sha256.Sum256(data)
		if err := sp.put(ctx, url, data); err != nil {
			if ctx.Err() == nil {
				logx.Warn("recording", "chunk %d of session %s wasn't uploaded: %v", c.seq, short(id), err)
			}
			later(retryIn)
			return
		}
		raw, err := ask(ctx, protocol.EventRecordingChunk, protocol.RecordingChunk{SessionID: id, Seq: c.seq, Bytes: uint32(c.raw), SHA256: hex.EncodeToString(sum[:])}, askTimeout)
		if err != nil {
			failed(later, err)
			return
		}
		var ca protocol.RecordingChunkAnswer
		_ = json.Unmarshal(raw, &ca)
		switch {
		case ca.OK:
			sp.done(c)
		case ca.Code == protocol.CodeRecordingStopped:
			sp.stop(id)
			return
		default:
			logx.Warn("recording", "ViaVeritas didn't take chunk %d of session %s (%s): trying again later", c.seq, short(id), ca.Code)
			later(refusedFor)
			return
		}
	}
}

var errStatus = errors.New("storage refused the chunk")

// put PUTs a chunk to the URL as it was given, with only the headers storage signs.
func (sp *Spool) put(ctx context.Context, url string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return errors.New("a chunk goes to an https address only")
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", "application/gzip")
	for _, h := range strings.Split(req.URL.Query().Get("X-Goog-SignedHeaders"), ";") {
		if strings.EqualFold(strings.TrimSpace(h), "x-goog-content-length-range") {
			req.Header.Set("x-goog-content-length-range", "0,"+strconv.Itoa(len(data)))
		}
	}
	resp, err := sp.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w (status %d)", errStatus, resp.StatusCode)
	}
	return nil
}

// Recorder cuts one session's output into chunks (a streams.Tap).
type Recorder struct {
	sp *Spool
	id string

	mu      sync.Mutex
	buf     []byte
	gen     int
	timer   *time.Timer
	seq     uint32
	stopped bool
	closed  bool
}

// Write takes output in order, cutting a chunk whenever one is full.
func (r *Recorder) Write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.closed {
		return
	}
	for len(p) > 0 {
		if len(r.buf) == 0 {
			r.gen++
			gen := r.gen
			r.timer = time.AfterFunc(r.sp.chunkAge, func() { r.aged(gen) })
		}
		n := min(len(p), r.sp.chunkBytes-len(r.buf))
		r.buf = append(r.buf, p[:n]...)
		p = p[n:]
		if len(r.buf) >= r.sp.chunkBytes {
			r.cut()
		}
	}
}

func (r *Recorder) aged(gen int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen == r.gen && len(r.buf) > 0 && !r.stopped {
		r.cut()
	}
}

// cut spools what is buffered as the next chunk; r.mu is held.
func (r *Recorder) cut() {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	data := r.buf
	r.buf = nil
	seq := r.seq
	r.seq++
	r.sp.store(r.id, seq, data)
}

// Close cuts what is left: the session ended.
func (r *Recorder) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		if len(r.buf) > 0 && !r.stopped {
			r.cut()
		}
		if r.timer != nil {
			r.timer.Stop()
		}
	}
	r.mu.Unlock()
	r.sp.ended(r)
}

func (r *Recorder) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.buf = nil
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
