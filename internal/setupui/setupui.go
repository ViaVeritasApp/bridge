// Package setupui serves a local-only web wizard that walks a non-technical
// operator through setup (choose a data folder, install the service, pair with
// ViaVeritas). Privileged steps re-execute this elevated binary's own
// subcommands; it binds 127.0.0.1 only, and only the browser it opened gets
// in: every request needs the session cookie that browser traded the key it
// was opened with for, and every API call the token in the page too.
package setupui

import (
	"context"
	_ "embed"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bridge/internal/logx"
	"bridge/internal/netx"
	"bridge/internal/platform"
)

//go:embed index.html
var indexHTML string

// Serve starts the setup web server, opens the operator's browser at it, and
// blocks until ctx is cancelled (Ctrl+C) or the server stops, then until an
// action still running ends. The caller must do the elevation check first.
//
// The address the browser opens carries a key that works once. It reaches the
// browser through a page in a folder only the operator may read, never on a
// command line, which every account on the computer can read.
func Serve(ctx context.Context, hooks Hooks) error {
	ln, err := netx.ListenRandom("127.0.0.1", 7700, 7799)
	if err != nil {
		return fmt.Errorf("pick setup port: %w", err)
	}
	base := "http://" + ln.Addr().String() + "/"
	key := newToken()
	start := base + "start?key=" + key

	// Cancellable so the page (via /api/bye or the idle watchdog on tab close)
	// can stop the server too, not just the caller's Ctrl+C.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	token := newToken()
	s := &srv{token: token, session: newToken(), key: key, page: strings.ReplaceAll(indexHTML, "__CSRF__", token), stop: cancel, hooks: hooks}
	httpSrv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	go s.watchdog(ctx)

	logx.Ok("setup", "setup wizard ready on %s", base)
	fmt.Printf("\n  ViaVeritas Bridge setup is running.\n  Open this address in a browser if it didn't open automatically (it works once):\n\n      %s\n\n  Press Ctrl+C here when you're done.\n\n", start)
	if page, err := redirectPage(start); err != nil {
		logx.Warn("setup", "couldn't open the browser: %v", err)
	} else {
		s.keyMu.Lock()
		s.redirect = page
		s.keyMu.Unlock()
		defer s.forgetRedirect()
		platform.Current().OpenBrowser(page)
	}

	err = httpSrv.Serve(ln)
	s.drain()
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// routes are the page, the key's trade, and the API, every call of it guarded.
func (s *srv) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/start", s.handleStart)
	mux.HandleFunc("/api/status", s.guard(s.handleStatus))
	mux.HandleFunc("/api/browse", s.guard(s.handleBrowse))
	mux.HandleFunc("/api/mkdir", s.guard(s.handleMkdir))
	mux.HandleFunc("/api/preview", s.guard(s.handlePreview))
	mux.HandleFunc("/api/resync", s.guard(s.handleResync))
	mux.HandleFunc("/api/configure", s.guard(s.handleConfigure))
	mux.HandleFunc("/api/install", s.guard(s.handleInstall))
	mux.HandleFunc("/api/uninstall", s.guard(s.handleUninstall))
	mux.HandleFunc("/api/pair", s.guard(s.handlePair))
	mux.HandleFunc("/api/logs", s.guard(s.handleLogs))
	mux.HandleFunc("/api/folders/add", s.guard(s.handleFolderAdd))
	mux.HandleFunc("/api/folders/rename", s.guard(s.handleFolderRename))
	mux.HandleFunc("/api/folders/remove", s.guard(s.handleFolderRemove))
	mux.HandleFunc("/api/restart", s.guard(s.handleRestart))
	mux.HandleFunc("/api/remote", s.guard(s.handleRemote))
	mux.HandleFunc("/api/features", s.guard(s.handleFeature))
	mux.HandleFunc("/api/pause", s.guard(s.handlePause))
	mux.HandleFunc("/api/sessions/end", s.guard(s.handleSessionEnd))
	mux.HandleFunc("/api/updates/now", s.guard(s.handleUpdateNow))
	mux.HandleFunc("/api/sessions/run-as", s.guard(s.handleRunAs))
	mux.HandleFunc("/api/sessions/notices", s.guard(s.handleNotices))
	mux.HandleFunc("/api/logs/add", s.guard(s.handleLogAdd))
	mux.HandleFunc("/api/logs/remove", s.guard(s.handleLogRemove))
	mux.HandleFunc("/api/ping", s.guard(s.handlePing))
	// The close beacon can't set a header: it sends the token as its body.
	mux.HandleFunc("/api/bye", s.loopback(s.handleBye))
	return mux
}

// redirectPage writes a page that sends the browser on to url, in a folder of
// its own that only the operator may open, and answers its path.
func redirectPage(url string) (string, error) {
	dir, err := os.MkdirTemp(platform.InvokerTempDir(), "bridge-setup-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "setup.html")
	page := `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=` + html.EscapeString(url) + `"><title>ViaVeritas Bridge setup</title>`
	if err := os.WriteFile(path, []byte(page), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	for _, p := range []string{path, dir} {
		if err := platform.GiveToInvoker(p); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return path, nil
}

type srv struct {
	// token is in the page and comes back with every API call; session is the
	// cookie the browser gets for the key it was opened with, once.
	token   string
	session string
	page    string
	stop    context.CancelFunc

	keyMu    sync.Mutex
	key      string
	redirect string

	// actions are the commands running for the page, waited for before Serve
	// returns; none starts once closing is set.
	actionsMu sync.Mutex
	closing   bool
	actions   sync.WaitGroup

	// Browser-page liveness. seen flips true on the first /api/ping; the
	// watchdog only acts once it has, so a server whose browser never connected
	// stays up (Ctrl+C still works).
	seen     atomic.Bool
	lastSeen atomic.Int64 // UnixNano of the most recent ping
	hooks    Hooks
	index    indexCount
}

// begin counts an action starting, false once the setup is closing.
func (s *srv) begin() bool {
	s.actionsMu.Lock()
	defer s.actionsMu.Unlock()
	if s.closing {
		return false
	}
	s.actions.Add(1)
	return true
}

// drain refuses new actions and waits for those running.
func (s *srv) drain() {
	s.actionsMu.Lock()
	s.closing = true
	s.actionsMu.Unlock()
	s.actions.Wait()
}

const pageCSP = "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

const startPage = `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/"><title>ViaVeritas Bridge setup</title><a href="/">Continue to the setup</a>`

const notYoursText = "This setup page opens only from the address the setup printed when it started, and only once. Start the setup again to open it.\n"

// handleStart trades the key the browser was opened with, once, for the
// session cookie. The request comes from a file or another program, so the
// cookie isn't sent on a redirect from it: the page's own navigation to / carries it.
func (s *srv) handleStart(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r) || !hostAllowed(r) {
		http.Error(w, "local access only", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.takeKey(r.URL.Query().Get("key")) {
		http.Error(w, notYoursText, http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s.session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	_, _ = io.WriteString(w, startPage)
}

// takeKey reports whether key is the one the browser was opened with, and
// forgets it, so it opens the page once.
func (s *srv) takeKey(key string) bool {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.key == "" || !equal(key, s.key) {
		return false
	}
	s.key = ""
	s.removeRedirect()
	return true
}

func (s *srv) forgetRedirect() {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	s.removeRedirect()
}

func (s *srv) removeRedirect() {
	if s.redirect != "" {
		_ = os.RemoveAll(filepath.Dir(s.redirect))
		s.redirect = ""
	}
}

func (s *srv) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// Host-pin the page so a DNS-rebinding origin can't read the embedded CSRF token.
	if !isLoopback(r) || !hostAllowed(r) {
		http.Error(w, "local access only", http.StatusForbidden)
		return
	}
	if !s.hasSession(r) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, notYoursText, http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// The page is self-contained: nothing from elsewhere loads, and no other page frames it.
	w.Header().Set("Content-Security-Policy", pageCSP)
	_, _ = w.Write([]byte(s.page))
}

func (s *srv) handlePing(w http.ResponseWriter, _ *http.Request) {
	s.seen.Store(true)
	s.lastSeen.Store(time.Now().UnixNano())
	w.WriteHeader(http.StatusNoContent)
}

func (s *srv) handleBye(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 256))
	if !s.hasSession(r) || !equal(strings.TrimSpace(string(body)), s.token) {
		http.Error(w, "invalid session", http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	logx.Info("setup", "setup page closed; stopping the setup server")
	if s.stop != nil {
		s.stop()
	}
}

// watchdog stops the server when the page goes silent (tab closed, close beacon
// missed). Only fires after at least one ping, so it never shuts a server whose
// browser hasn't connected yet.
func (s *srv) watchdog(ctx context.Context) {
	const idle = 60 * time.Second
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !s.seen.Load() {
				continue
			}
			last := s.lastSeen.Load()
			if last > 0 && time.Since(time.Unix(0, last)) > idle {
				logx.Info("setup", "no browser heartbeat for %s; stopping the setup server", idle)
				if s.stop != nil {
					s.stop()
				}
				return
			}
		}
	}
}
