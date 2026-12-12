// Package files serves the bridge's files to the CRM over the local network and
// opens every path the API names inside its synced folder.
//
//	GET /files?path&expires&user_id&sig[&download=1]   HMAC-signed URL from the API
//
// Changes (moves, renames, deletes) never come over HTTP: the API sends them on
// the bridge's socket, after checking the member's access (internal/commands).
//
// Path safety: every path goes through Open, which takes only paths as Files
// writes them and reaches the file through its folder's root (os.Root), so no
// "..", link or junction leads out of it.
package files

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"bridge/internal/config"
	"bridge/internal/httpx"
	"bridge/internal/platform"
	"bridge/internal/utils"
	"bridge/internal/watch"
)

// ErrUnclean is a path not written as Files writes them: "/" and names joined
// by single slashes, none "." or "..", no backslash or control character.
var ErrUnclean = errors.New("not a path as Files writes them")

// ErrUnavailable is a synced folder that can't be opened now, or no longer
// leads where it did.
var ErrUnavailable = errors.New("its synced folder can't be read now")

// Place is where a path as Files has it lies: its synced folder, opened as the
// root everything in it is reached through, and the path inside it.
type Place struct {
	Folder config.Folder
	Root   *os.Root
	// Inner is the path inside the folder, "." for the folder itself.
	Inner string
}

func (p Place) Close() error { return p.Root.Close() }

// Open locates p (`/Scans/2026/a.pdf`) in its synced folder and opens that
// folder (config.OpenRoot). The caller closes it.
func Open(cfg config.Config, p string) (Place, error) {
	if !utils.CleanPath(p) || p == "/" {
		return Place{}, fmt.Errorf("%w: %q", ErrUnclean, p)
	}
	folder, inner, err := cfg.SplitPath(p)
	if err != nil {
		return Place{}, err
	}
	root, err := cfg.OpenRoot(folder)
	if err != nil {
		return Place{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	at := "."
	if inner != "/" {
		at = filepath.FromSlash(strings.TrimPrefix(inner, "/"))
	}
	return Place{Folder: folder, Root: root, Inner: at}, nil
}

// downloads bounds the files served at once.
var downloads = make(chan struct{}, 16)

// HandleGet streams ?path=… after validating the API-signed HMAC
// (path|expires|user_id, keyed by the bridge's signing key), exposing index
// metadata as X-Bridge-* headers. Only a file the scan synced is served, at
// the path it synced it under, and only while it is still that file. With
// download=1, and always for a type a browser would run, the browser saves it
// under its name rather than showing it.
func HandleGet(w http.ResponseWriter, r *http.Request, cfg config.Config) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	rel := q.Get("path")
	expires := q.Get("expires")
	sig := q.Get("sig")
	userID := q.Get("user_id")
	if rel == "" || expires == "" || sig == "" || userID == "" {
		writeJSONError(w, http.StatusUnauthorized, "missing signed-URL parameters (path, expires, user_id, sig)")
		return
	}
	c := config.LoadOr(cfg)
	if !c.Effective(config.FeatureFiles) {
		writeJSONError(w, http.StatusForbidden, "files are switched off for this bridge")
		return
	}
	if c.SigningKey == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "no signing key yet; it arrives with the next heartbeat")
		return
	}
	if err := httpx.VerifyHMAC(rel, expires, sig, userID, c.SigningKey); err != nil {
		if errors.Is(err, httpx.ErrSigExpired) {
			writeJSONError(w, http.StatusGone, "signed URL expired")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "signed URL invalid")
		return
	}
	if !utils.CleanPath(rel) || rel == "/" {
		writeJSONError(w, http.StatusBadRequest, "the path isn't one Files writes")
		return
	}
	fileIno, _, apiFileID, _, _, indexed := watch.LookupIndex(rel)
	if !indexed {
		writeJSONError(w, http.StatusNotFound, "no such file")
		return
	}

	select {
	case downloads <- struct{}{}:
		defer func() { <-downloads }()
	default:
		w.Header().Set("Retry-After", "2")
		writeJSONError(w, http.StatusServiceUnavailable, "too many downloads at once; try again in a moment")
		return
	}

	place, err := Open(c, rel)
	switch {
	case errors.Is(err, config.ErrUnknownFolder):
		writeJSONError(w, http.StatusNotFound, "no such file")
		return
	case errors.Is(err, ErrUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "the file's folder can't be read now")
		return
	case err != nil:
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer place.Close()
	f, err := place.Root.OpenFile(place.Inner, os.O_RDONLY|readFlags, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "no such file")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "the file can't be opened")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeJSONError(w, http.StatusNotFound, "no such file")
		return
	}
	if runtime.GOOS != "windows" {
		if n, err := platform.Links(f); err != nil || n > 1 {
			writeJSONError(w, http.StatusForbidden, "the file has other names (hard links) and isn't served")
			return
		}
	}
	if id, err := platform.IDOf(f); err != nil || watch.Identity(place.Folder, id) != fileIno {
		if err == nil {
			watch.Recheck(rel, fileIno)
		}
		writeJSONError(w, http.StatusConflict, "the file changed since it was synced; try again once the bridge has synced it")
		return
	}

	mimeType := utils.MIMEByExt(rel)
	name := path.Base(rel)
	h := w.Header()
	h.Set("Content-Type", mimeType)
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Bridge-Path", rel)
	h.Set("X-Bridge-Name", name)
	h.Set("X-Bridge-Filetype", mimeType)
	h.Set("X-Bridge-Device-File-Ino", fileIno)
	if apiFileID != "" {
		h.Set("X-Bridge-File-Id", apiFileID)
	}
	if q.Get("download") == "1" || Active(mimeType) {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	// http.ServeContent handles Range/If-Modified-Since/Content-Length for us.
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// Active is true for a type a browser runs, or shows as a page of its own
// that can run something: HTML, XHTML, SVG, XML and scripts.
func Active(contentType string) bool {
	t, _, _ := strings.Cut(contentType, ";")
	t = strings.ToLower(strings.TrimSpace(t))
	switch {
	case t == "text/html", t == "application/xhtml+xml", t == "image/svg+xml":
		return true
	case strings.HasSuffix(t, "/xml"), strings.HasSuffix(t, "+xml"):
		return true
	case strings.Contains(t, "script"):
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
