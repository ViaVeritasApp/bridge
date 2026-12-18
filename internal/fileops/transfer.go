package fileops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"bridge/internal/protocol"
	"bridge/internal/remotefiles"
)

// maxRedirects a URL someone gave may take, each to https. A presigned URL
// from storage is used as it is.
const maxRedirects = 3

var (
	errPrivate          = errors.New("the address is on this computer or its private network, which a transfer from a link may not reach")
	errNoRedirect       = errors.New("storage answered with a redirect")
	errTooManyRedirects = fmt.Errorf("the address redirected more than %d times", maxRedirects)
	errRedirectNotHTTPS = errors.New("the address redirected away from https")
)

// transport is how the helper reaches storage: the bridge's proxy settings
// (from the environment, as everywhere in the bridge) and the system's
// authorities. Compression stays off so the bytes are the stored ones,
// whatever the server would rather send.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true
	t.ResponseHeaderTimeout = time.Minute
	return t
}

// transferClient is storage's client, or with given, the client for a URL
// someone gave: it may redirect, and it reaches no address of this computer
// or its private network. That one dials directly, never through a proxy,
// so the address checked is the address connected to.
func transferClient(given bool) *http.Client {
	follow := given
	tr := transport()
	if given {
		tr.Proxy = nil
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, ControlContext: refusePrivate}
		tr.DialContext = d.DialContext
	}
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		switch {
		case !follow:
			return errNoRedirect
		case len(via) > maxRedirects:
			return errTooManyRedirects
		case req.URL.Scheme != "https":
			return errRedirectNotHTTPS
		}
		return nil
	}}
}

func transferRefusal(code, message string) protocol.TransferAnswer {
	return protocol.TransferAnswer{Code: code, Message: message}
}

// runTransfer moves one file between t.Path and t.URL, then answers its size
// and SHA-256.
func runTransfer(ctx context.Context, t protocol.Transfer) protocol.TransferAnswer {
	if t.Path == "" {
		return transferRefusal(codeInvalid, "the transfer names no file")
	}
	if u, err := url.Parse(t.URL); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return transferRefusal(codeInvalid, "a transfer goes to an https address only")
	}
	switch {
	case t.Source != protocol.TransferSourceStorage && t.Source != protocol.TransferSourceLink:
		return transferRefusal(codeInvalid, fmt.Sprintf("there is no transfer source %q", t.Source))
	case t.Direction == protocol.TransferFromBridge && t.Source != protocol.TransferSourceStorage:
		return transferRefusal(codeInvalid, "a file is sent to storage only")
	case t.Direction == protocol.TransferFromBridge:
		return upload(ctx, t)
	case t.Direction == protocol.TransferToBridge:
		return download(ctx, t)
	}
	return transferRefusal(codeInvalid, fmt.Sprintf("there is no transfer direction %q", t.Direction))
}

// upload PUTs the file at t.Path to its presigned URL, with its length and no
// header of its own, so nothing falls outside what storage signed.
func upload(ctx context.Context, t protocol.Transfer) protocol.TransferAnswer {
	src, err := remotefiles.OpenSource(t.Path)
	if err != nil {
		code, msg := refusalOf(err)
		return transferRefusal(code, msg)
	}
	defer src.Close()
	sent := &checkedReader{r: src, h: sha256.New(), limit: src.Size}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, t.URL, sent)
	if err != nil {
		return transferRefusal(codeInvalid, "the transfer's address couldn't be read")
	}
	req.ContentLength = src.Size
	if src.Size == 0 {
		req.Body = http.NoBody
	}
	signHeaders(req, src.Size)
	resp, err := transferClient(false).Do(req)
	if err != nil {
		return requestFailed(ctx, err)
	}
	defer drain(resp)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusRefusal(resp, true)
	}
	if sent.n != src.Size || !strings.EqualFold(hex.EncodeToString(sent.h.Sum(nil)), src.SHA256) {
		return transferRefusal(protocol.CodeFileChanged, "the file changed while it was sent")
	}
	return protocol.TransferAnswer{OK: true, Size: src.Size, SHA256: strings.ToLower(src.SHA256)}
}

// download GETs t.URL into t.Path. With a SHA-256 the size and SHA-256 are
// known and must match; without, only PutMaxBytes holds. A URL someone gave
// may redirect, and never reaches this computer or its private network.
func download(ctx context.Context, t protocol.Transfer) protocol.TransferAnswer {
	fromStorage := t.Source == protocol.TransferSourceStorage
	known := t.SHA256 != ""
	limit, tooLarge := int64(protocol.PutMaxBytes), protocol.CodeFileTooLarge
	if known {
		limit, tooLarge = t.Size, protocol.CodeTransferChecksum
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return transferRefusal(codeInvalid, "the transfer's address couldn't be read")
	}
	resp, err := transferClient(!fromStorage).Do(req)
	if err != nil {
		return requestFailed(ctx, err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return statusRefusal(resp, fromStorage)
	}
	if resp.ContentLength > limit {
		return transferRefusal(tooLarge, sizeMessage(known))
	}
	if known && resp.ContentLength >= 0 && resp.ContentLength != t.Size {
		return transferRefusal(protocol.CodeTransferChecksum, "what arrived isn't the size it should be")
	}
	body := &checkedReader{r: resp.Body, h: sha256.New(), limit: limit, tooLarge: tooLarge, sized: known, sha256: t.SHA256}
	target := remotefiles.Target{Path: t.Path, ExpectSHA256: t.ExpectSHA256, Mode: t.Mode}
	if known {
		target.Size, target.SHA256 = t.Size, strings.ToLower(t.SHA256)
	}
	result, err := remotefiles.Receive(ctx, target, body)
	if body.refusal != nil {
		return transferRefusal(body.refusal.Code, body.refusal.Message)
	}
	if err != nil {
		// Receive answers a refusal of the file's as a *remotefiles.Error, and
		// what broke reading the download as it is.
		var re *remotefiles.Error
		if errors.As(err, &re) && ctx.Err() == nil {
			return transferRefusal(re.Code, re.Message)
		}
		return requestFailed(ctx, err)
	}
	return protocol.TransferAnswer{OK: true, Size: result.Size, SHA256: result.SHA256, Created: result.Created}
}

func sizeMessage(known bool) string {
	if known {
		return "what arrived isn't the size it should be"
	}
	return fmt.Sprintf("the file is over %d MiB", protocol.PutMaxBytes>>20)
}

// requestFailed is why a request got no answer, or its body broke off: the
// file's own refusal (it changed while it was sent) as it is.
func requestFailed(ctx context.Context, err error) protocol.TransferAnswer {
	var re *remotefiles.Error
	var ne net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return transferRefusal(codeTimeout, "the transfer took too long, so it was stopped")
	case ctx.Err() != nil:
		return transferRefusal(codeError, "the transfer was stopped")
	case errors.As(err, &re):
		return transferRefusal(re.Code, re.Message)
	case errors.As(err, &ne) && ne.Timeout():
		return transferRefusal(codeTimeout, "storage stopped answering")
	case errors.Is(err, errPrivate):
		return transferRefusal(protocol.CodeFileDenied, errPrivate.Error())
	case errors.Is(err, errRedirectNotHTTPS):
		return transferRefusal(codeInvalid, errRedirectNotHTTPS.Error())
	case errors.Is(err, errTooManyRedirects):
		return transferRefusal(codeError, errTooManyRedirects.Error())
	case errors.Is(err, errNoRedirect):
		return transferRefusal(codeError, errNoRedirect.Error())
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return transferRefusal(codeError, "the connection to storage failed: "+err.Error())
}

// statusRefusal is a transfer refused by storage, or by the address someone
// gave. Storage refuses an expired link with 403 (S3, R2), or 400 saying so.
func statusRefusal(resp *http.Response, fromStorage bool) protocol.TransferAnswer {
	if fromStorage {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return transferRefusal(protocol.CodeTransferExpired, "the transfer's link has expired")
		case http.StatusBadRequest, http.StatusUnauthorized:
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			if strings.Contains(strings.ToLower(string(snippet)), "expired") {
				return transferRefusal(protocol.CodeTransferExpired, "the transfer's link has expired")
			}
		}
		return transferRefusal(codeError, "storage answered "+resp.Status)
	}
	return transferRefusal(codeError, "the address answered "+resp.Status)
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// checkedReader passes bytes on while it counts and hashes them. Past limit,
// or at the end when they aren't the size and SHA-256 they should be, it fails
// the read with a refusal, so the file is never put in place.
type checkedReader struct {
	r        io.Reader
	h        hash.Hash
	n        int64
	limit    int64
	tooLarge string
	sized    bool
	sha256   string
	refusal  *remotefiles.Error
}

func (c *checkedReader) Read(p []byte) (int, error) {
	if c.refusal != nil {
		return 0, c.refusal
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.h.Write(p[:n])
	if c.limit >= 0 && c.n > c.limit && c.tooLarge != "" {
		c.refusal = remotefiles.Refuse(c.tooLarge, sizeMessage(c.tooLarge == protocol.CodeTransferChecksum))
		return 0, c.refusal
	}
	if errors.Is(err, io.EOF) {
		switch {
		case c.sized && c.n != c.limit:
			c.refusal = remotefiles.Refuse(protocol.CodeTransferChecksum, "what arrived isn't the size it should be")
		case c.sha256 != "" && !strings.EqualFold(hex.EncodeToString(c.h.Sum(nil)), c.sha256):
			c.refusal = remotefiles.Refuse(protocol.CodeTransferChecksum, "what arrived isn't the file it should be: its SHA-256 differs")
		}
		if c.refusal != nil {
			return n, c.refusal
		}
	}
	return n, err
}

// signHeaders are the headers storage signs into a PUT link: S3 and GCS sign
// the content type, and GCS the length range when the link names it.
func signHeaders(req *http.Request, size int64) {
	req.Header.Set("Content-Type", "application/octet-stream")
	for _, h := range strings.Split(req.URL.Query().Get("X-Goog-SignedHeaders"), ";") {
		if strings.EqualFold(strings.TrimSpace(h), "x-goog-content-length-range") {
			req.Header.Set("x-goog-content-length-range", "0,"+strconv.FormatInt(size, 10))
		}
	}
}

// cgnat is the carrier-grade NAT range (RFC 6598), and thisNetwork 0.0.0.0/8:
// neither is public.
var (
	cgnat       = netip.MustParsePrefix("100.64.0.0/10")
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
)

// public reports whether ip is an address on the internet: not loopback,
// link-local (the cloud's metadata services among them), unspecified,
// multicast, or private (RFC 1918, unique local, CGNAT).
var public = func(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() &&
		!ip.IsInterfaceLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified() && !ip.IsPrivate() &&
		!cgnat.Contains(ip) && !thisNetwork.Contains(ip)
}

// refusePrivate checks the address a connection is about to be made to, once
// the name is resolved: every redirect's too, as each dials anew.
func refusePrivate(_ context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !public(ap.Addr()) {
		return errPrivate
	}
	return nil
}
