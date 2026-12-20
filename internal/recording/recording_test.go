package recording

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/protocol"
)

func open(t *testing.T, dir string) *Spool {
	t.Helper()
	sp, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func gunzip(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (sp *Spool) seqs(id string) map[uint32]*chunk {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	out := map[uint32]*chunk{}
	for k, v := range sp.chunks[id] {
		out[k] = v
	}
	return out
}

func TestChunksAreCutBySize(t *testing.T) {
	sp := open(t, t.TempDir())
	sp.chunkBytes, sp.chunkAge = 10, time.Hour
	r := sp.Start("s1")
	r.Write([]byte("0123456789abcdefghij"))
	r.Write([]byte("klmno"))
	if got := sp.seqs("s1"); len(got) != 2 {
		t.Fatalf("%d chunks before the close", len(got))
	}
	r.Close()
	got := sp.seqs("s1")
	want := []string{"0123456789", "abcdefghij", "klmno"}
	if len(got) != len(want) {
		t.Fatalf("%d chunks", len(got))
	}
	for i, w := range want {
		c := got[uint32(i)]
		if c == nil || c.raw != len(w) || gunzip(t, c.path) != w {
			t.Fatalf("chunk %d = %+v", i, c)
		}
		if filepath.Base(c.path) != strings.Join([]string{strconv.Itoa(i), strconv.Itoa(len(w))}, "-")+".gz" {
			t.Fatalf("chunk %d named %s", i, c.path)
		}
		if runtime.GOOS != "windows" {
			if info, _ := os.Stat(c.path); info.Mode().Perm() != 0o600 {
				t.Fatalf("chunk %d mode %v", i, info.Mode())
			}
		}
	}
	r.Write([]byte("after the close"))
	if len(sp.seqs("s1")) != 3 {
		t.Fatal("recorded after the close")
	}
}

func TestChunksAreCutByAge(t *testing.T) {
	sp := open(t, t.TempDir())
	sp.chunkBytes, sp.chunkAge = 1<<20, 50*time.Millisecond
	r := sp.Start("s2")
	r.Write([]byte("abc"))
	deadline := time.Now().Add(2 * time.Second)
	for len(sp.seqs("s2")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no chunk cut by age")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.Write([]byte("de"))
	r.Close()
	got := sp.seqs("s2")
	if len(got) != 2 || gunzip(t, got[0].path) != "abc" || gunzip(t, got[1].path) != "de" {
		t.Fatalf("chunks %+v", got)
	}
}

func TestSpoolLimits(t *testing.T) {
	sp := open(t, t.TempDir())
	clock := time.Now()
	sp.now = func() time.Time { return clock }
	for i := 0; i < 4; i++ {
		sp.store("a", uint32(i), bytes.Repeat([]byte{byte(i)}, 100))
		clock = clock.Add(time.Minute)
	}
	one := sp.seqs("a")[0].size
	sp.mu.Lock()
	sp.maxBytes = 2 * one
	sp.enforce()
	sp.mu.Unlock()
	if got := sp.seqs("a"); len(got) != 2 || got[2] == nil || got[3] == nil {
		t.Fatalf("kept %v: the oldest go first", got)
	}
	if _, err := os.Stat(filepath.Join(sp.dir, "a", "0-100.gz")); !os.IsNotExist(err) {
		t.Fatalf("a dropped chunk is still on disk: %v", err)
	}
	clock = clock.Add(SpoolAge)
	sp.mu.Lock()
	sp.enforce()
	sp.mu.Unlock()
	if got := sp.seqs("a"); len(got) != 0 {
		t.Fatalf("kept %d past a day", len(got))
	}
	if _, err := os.Stat(filepath.Join(sp.dir, "a")); !os.IsNotExist(err) {
		t.Fatal("an empty session's folder stays")
	}
}

// fakeAPI answers recording_urls and recording_chunk as ViaVeritas does, with
// storage behind a TLS server.
type fakeAPI struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	puts    map[string][]byte
	chunks  []protocol.RecordingChunk
	stopped string
	asked   []protocol.RecordingURLs
}

func newAPI(t *testing.T) *fakeAPI {
	a := &fakeAPI{t: t, puts: map[string][]byte{}}
	a.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.Header.Get("Content-Type") != "application/gzip" || r.URL.Query().Get("sig") != "a b" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		b, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		a.puts[r.URL.Path] = b
		a.mu.Unlock()
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeAPI) ask(_ context.Context, event string, data any, _ time.Duration) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch event {
	case protocol.EventRecordingURLs:
		m := data.(protocol.RecordingURLs)
		a.asked = append(a.asked, m)
		if m.SessionID == a.stopped {
			return json.Marshal(protocol.RecordingURLsAnswer{Code: protocol.CodeRecordingStopped})
		}
		ans := protocol.RecordingURLsAnswer{OK: true}
		for i := 0; i < m.Count; i++ {
			seq := m.FromSeq + uint32(i)
			ans.URLs = append(ans.URLs, protocol.RecordingURL{Seq: seq, URL: a.srv.URL + "/" + m.SessionID + "/" + strconv.Itoa(int(seq)) + ".gz?sig=a%20b"})
		}
		return json.Marshal(ans)
	case protocol.EventRecordingChunk:
		m := data.(protocol.RecordingChunk)
		a.chunks = append(a.chunks, m)
		return json.Marshal(protocol.RecordingChunkAnswer{OK: true})
	}
	a.t.Fatalf("unexpected %s", event)
	return nil, nil
}

func runUntil(t *testing.T, sp *Spool, ask Ask, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { sp.Run(ctx, ask); close(stopped) }()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("not done in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-stopped
}

// What a run before spooled is uploaded once the socket is up: PUT to the URL
// as given, then said with its raw size and the gzip's SHA-256.
func TestSpoolIsUploadedAfterARestart(t *testing.T) {
	dir := t.TempDir()
	first := open(t, dir)
	first.chunkBytes = 4
	r := first.Start("sess")
	r.Write([]byte("abcdefgh"))
	r.Write([]byte("ij"))
	r.Close()
	_ = os.WriteFile(filepath.Join(dir, "sess", ".chunk-123"), []byte("half"), 0o600)

	sp := open(t, dir)
	if got := sp.seqs("sess"); len(got) != 3 {
		t.Fatalf("read back %d chunks", len(got))
	}
	if _, err := os.Stat(filepath.Join(dir, "sess", ".chunk-123")); !os.IsNotExist(err) {
		t.Fatal("a half-written chunk stays")
	}
	api := newAPI(t)
	sp.client = api.srv.Client()
	runUntil(t, sp, api.ask, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.chunks) == 3
	})
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.asked) != 1 || api.asked[0].FromSeq != 0 || api.asked[0].Count != 3 {
		t.Fatalf("asked %+v", api.asked)
	}
	want := []string{"abcd", "efgh", "ij"}
	for i, c := range api.chunks {
		body := api.puts["/sess/"+strconv.Itoa(i)+".gz"]
		sum := sha256.Sum256(body)
		z, _ := gzip.NewReader(bytes.NewReader(body))
		raw, _ := io.ReadAll(z)
		if c.Seq != uint32(i) || c.SessionID != "sess" || int(c.Bytes) != len(want[i]) || c.SHA256 != hex.EncodeToString(sum[:]) || string(raw) != want[i] {
			t.Fatalf("chunk %d: %+v, %q", i, c, raw)
		}
	}
	if len(sp.seqs("sess")) != 0 {
		t.Fatal("uploaded chunks stay in the spool")
	}
	if _, err := os.Stat(filepath.Join(dir, "sess")); !os.IsNotExist(err) {
		t.Fatal("the session's folder stays")
	}
}

// recording_stopped drops what is spooled and records no more of the session.
func TestRecordingStopped(t *testing.T) {
	sp := open(t, t.TempDir())
	sp.chunkBytes = 4
	api := newAPI(t)
	api.stopped = "gone"
	sp.client = api.srv.Client()
	r := sp.Start("gone")
	r.Write([]byte("abcdefgh"))
	runUntil(t, sp, api.ask, func() bool { return len(sp.seqs("gone")) == 0 })
	r.Write([]byte("more and more"))
	r.Close()
	if len(sp.seqs("gone")) != 0 {
		t.Fatal("recorded after recording_stopped")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.puts) != 0 || len(api.chunks) != 0 {
		t.Fatalf("uploaded %d, said %d", len(api.puts), len(api.chunks))
	}
}

// An ask the gateway answered retry waits as long as it said; one it refused
// (invalid) waits as a refusal does; one with no answer, as before.
func TestGatewayAnswersWait(t *testing.T) {
	for _, c := range []struct {
		err  error
		want time.Duration
	}{
		{&protocol.AnswerError{Code: protocol.ErrRetry, After: 7 * time.Second}, 7 * time.Second},
		{&protocol.AnswerError{Code: protocol.ErrInvalid}, refusedFor},
		{errors.New("recording_urls: no answer in 15s"), retryIn},
	} {
		sp := open(t, t.TempDir())
		sp.chunkBytes = 4
		at := time.Now()
		sp.now = func() time.Time { return at }
		sp.Start("s").Write([]byte("abcd"))
		ask := func(context.Context, string, any, time.Duration) (json.RawMessage, error) { return nil, c.err }
		runUntil(t, sp, ask, func() bool {
			sp.mu.Lock()
			defer sp.mu.Unlock()
			return !sp.retryAt["s"].IsZero()
		})
		sp.mu.Lock()
		got := sp.retryAt["s"].Sub(at)
		sp.mu.Unlock()
		if got != c.want {
			t.Errorf("%v: waits %s, want %s", c.err, got, c.want)
		}
		if len(sp.seqs("s")) != 1 {
			t.Errorf("%v: the chunk wasn't kept", c.err)
		}
	}
}

// A refused PUT keeps the chunk for a later try.
func TestFailedUploadIsKept(t *testing.T) {
	sp := open(t, t.TempDir())
	sp.chunkBytes = 4
	api := newAPI(t)
	sp.client = &http.Client{} // doesn't trust the test server's certificate
	sp.Start("s").Write([]byte("abcd"))
	runUntil(t, sp, api.ask, func() bool {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return !sp.retryAt["s"].IsZero()
	})
	if len(sp.seqs("s")) != 1 {
		t.Fatal("a chunk that wasn't uploaded was dropped")
	}
}

func TestStartRefusesIdsThatArentOnes(t *testing.T) {
	sp := open(t, t.TempDir())
	for _, id := range []string{"", "../x", "a/b", strings.Repeat("a", 65)} {
		if sp.Start(id) != nil {
			t.Fatalf("started %q", id)
		}
	}
}

// A session's last chunk dropped while another is written leaves its folder
// in place: the chunk written is kept.
func TestChunkWrittenAsTheLastOneGoes(t *testing.T) {
	sp := open(t, t.TempDir())
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := uint32(0); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			c := &chunk{session: "s", seq: 1 << 20, path: filepath.Join(sp.dir, "s", "gone")}
			sp.mu.Lock()
			sp.add(c)
			sp.drop(c)
			sp.mu.Unlock()
		}
	})
	failed := 0
	for i := range 2000 {
		path, err := sp.write("s", strconv.Itoa(i)+".gz", []byte("x"))
		if err != nil {
			failed++
			continue
		}
		_ = os.Remove(path)
	}
	close(stop)
	wg.Wait()
	if failed > 0 {
		t.Fatalf("%d of 2000 chunks weren't kept", failed)
	}
}
