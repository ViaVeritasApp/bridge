package setupui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newSession(t *testing.T) (*srv, *httptest.Server, *atomic.Bool) {
	t.Helper()
	var stopped atomic.Bool
	s := &srv{token: "page-token", session: "session-value", key: "the-key", page: "<html>page-token</html>", stop: func() { stopped.Store(true) }}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return s, ts, &stopped
}

func call(t *testing.T, method, url string, body string, header map[string]string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// Only the browser opened with the key gets in, once; the page and every call
// then need the cookie it got for it.
func TestTheKeyOpensThePageOnce(t *testing.T) {
	s, ts, _ := newSession(t)
	dir := t.TempDir()
	s.redirect = filepath.Join(dir, "setup.html")
	if err := os.WriteFile(s.redirect, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if res, body := call(t, "GET", ts.URL+"/", "", nil, nil); res.StatusCode != http.StatusForbidden || strings.Contains(body, "page-token") {
		t.Fatalf("the page without the cookie: %d %q", res.StatusCode, body)
	}
	if res, _ := call(t, "GET", ts.URL+"/start?key=guess", "", nil, nil); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Fatalf("a wrong key: %d %v", res.StatusCode, res.Cookies())
	}

	res, body := call(t, "GET", ts.URL+"/start?key=the-key", "", nil, nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `url=/`) {
		t.Fatalf("the key: %d %q", res.StatusCode, body)
	}
	var cookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || cookie.Value != "session-value" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("the cookie: %+v", cookie)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the page holding the key is still there")
	}

	if res, _ := call(t, "GET", ts.URL+"/start?key=the-key", "", nil, nil); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Fatalf("the key a second time: %d", res.StatusCode)
	}
	if res, body := call(t, "GET", ts.URL+"/", "", nil, cookie); res.StatusCode != http.StatusOK || !strings.Contains(body, "page-token") {
		t.Fatalf("the page with the cookie: %d %q", res.StatusCode, body)
	}
	other := &http.Cookie{Name: sessionCookie, Value: "guess"}
	if res, _ := call(t, "GET", ts.URL+"/", "", nil, other); res.StatusCode != http.StatusForbidden {
		t.Fatalf("the page with another cookie: %d", res.StatusCode)
	}
}

func TestPingAndByeNeedTheSession(t *testing.T) {
	s, ts, stopped := newSession(t)
	cookie := &http.Cookie{Name: sessionCookie, Value: "session-value"}
	token := map[string]string{"X-CSRF": "page-token"}

	for _, c := range []struct {
		header map[string]string
		cookie *http.Cookie
		want   int
	}{
		{token, nil, http.StatusForbidden},
		{nil, cookie, http.StatusForbidden},
		{map[string]string{"X-CSRF": "guess"}, cookie, http.StatusForbidden},
		{token, cookie, http.StatusNoContent},
	} {
		if res, _ := call(t, "POST", ts.URL+"/api/ping", "", c.header, c.cookie); res.StatusCode != c.want {
			t.Errorf("ping %v %v: %d, want %d", c.header, c.cookie, res.StatusCode, c.want)
		}
	}
	if !s.seen.Load() {
		t.Error("the page's ping wasn't counted")
	}

	for _, c := range []struct {
		body   string
		cookie *http.Cookie
	}{
		{"page-token", nil},
		{"", cookie},
		{"guess", cookie},
	} {
		if res, _ := call(t, "POST", ts.URL+"/api/bye", c.body, nil, c.cookie); res.StatusCode != http.StatusForbidden || stopped.Load() {
			t.Fatalf("bye %q %v: %d, stopped %v", c.body, c.cookie, res.StatusCode, stopped.Load())
		}
	}
	if res, _ := call(t, "POST", ts.URL+"/api/bye", "page-token", nil, cookie); res.StatusCode != http.StatusNoContent || !stopped.Load() {
		t.Fatalf("the page's bye: %d, stopped %v", res.StatusCode, stopped.Load())
	}
}

func TestEveryCallNeedsTheSession(t *testing.T) {
	_, ts, _ := newSession(t)
	if res, _ := call(t, "GET", ts.URL+"/api/status", "", map[string]string{"X-CSRF": "page-token"}, nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("status without the cookie: %d", res.StatusCode)
	}
	if res, _ := call(t, "GET", ts.URL+"/api/status", "", map[string]string{"X-CSRF": "page-token", "Sec-Fetch-Site": "cross-site"}, &http.Cookie{Name: sessionCookie, Value: "session-value"}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("status from another site: %d", res.StatusCode)
	}
}

func TestTheRedirectPageIsTheOperatorsAlone(t *testing.T) {
	page, err := redirectPage("http://127.0.0.1:7701/start?key=abc&x=<y>")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(page))
	b, _ := os.ReadFile(page)
	if !strings.Contains(string(b), `url=http://127.0.0.1:7701/start?key=abc&amp;x=&lt;y&gt;"`) {
		t.Fatalf("the page: %s", b)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for path, want := range map[string]os.FileMode{page: 0o600, filepath.Dir(page): 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

func TestNoActionStartsOnceTheSetupCloses(t *testing.T) {
	s := &srv{}
	if !s.begin() {
		t.Fatal("an action was refused before the setup closed")
	}
	closed := make(chan struct{})
	go func() {
		s.drain()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("the setup closed with an action still running")
	case <-time.After(50 * time.Millisecond):
	}
	s.actions.Done()
	<-closed

	w := httptest.NewRecorder()
	s.runSelf(w, httptest.NewRequest(http.MethodPost, "/api/configure", nil), "version")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("an action after the setup closed: %d, want 503", w.Code)
	}
}

// The screen's session notices switch is the page's alone: the session's
// cookie and the page's token, and a body that says on or off.
func TestTheNoticesSwitchNeedsTheSession(t *testing.T) {
	_, ts, _ := newSession(t)
	cookie := &http.Cookie{Name: sessionCookie, Value: "session-value"}
	for _, c := range []struct {
		header map[string]string
		cookie *http.Cookie
	}{
		{map[string]string{"X-CSRF": "page-token"}, nil},
		{map[string]string{"X-CSRF": "guess"}, cookie},
		{map[string]string{"X-CSRF": "page-token", "Sec-Fetch-Site": "cross-site"}, cookie},
	} {
		if res, _ := call(t, "POST", ts.URL+"/api/sessions/notices", `{"on":false}`, c.header, c.cookie); res.StatusCode != http.StatusForbidden {
			t.Errorf("notices with %v, cookie %v: %d", c.header, c.cookie != nil, res.StatusCode)
		}
	}
	if res, _ := call(t, "POST", ts.URL+"/api/sessions/notices", `not json`, map[string]string{"X-CSRF": "page-token"}, cookie); res.StatusCode != http.StatusBadRequest {
		t.Errorf("notices with a body that isn't JSON: %d", res.StatusCode)
	}
}
