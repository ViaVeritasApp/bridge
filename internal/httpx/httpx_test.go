package httpx

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

const (
	testKey    = "bridge-token-secret"
	testUserID = "0b3f4c2e-9a1d-4e5f-8c6b-1d2e3f4a5b6c"
)

// signFor produces the HMAC the API would issue, so happy-path tests don't
// hand-roll the expected hex.
func signFor(path, expires, userID, key string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(path + "|" + expires + "|" + userID))
	return hex.EncodeToString(m.Sum(nil))
}

func TestVerifyHMAC_HappyPath(t *testing.T) {
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	sig := signFor("/patients/scan.pdf", expires, testUserID, testKey)
	if err := VerifyHMAC("/patients/scan.pdf", expires, sig, testUserID, testKey); err != nil {
		t.Fatalf("VerifyHMAC: %v", err)
	}
}

func TestVerifyHMAC_ExpiredReturnsErrSigExpired(t *testing.T) {
	expires := strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10)
	sig := signFor("/p.pdf", expires, testUserID, testKey)
	err := VerifyHMAC("/p.pdf", expires, sig, testUserID, testKey)
	if !errors.Is(err, ErrSigExpired) {
		t.Errorf("expired: got %v, want ErrSigExpired", err)
	}
}

func TestVerifyHMAC_ForgedReturnsErrSigInvalid(t *testing.T) {
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	// Sign with a different key, then try to validate with the real one.
	bad := signFor("/p.pdf", expires, testUserID, "other-key")
	err := VerifyHMAC("/p.pdf", expires, bad, testUserID, testKey)
	if !errors.Is(err, ErrSigInvalid) {
		t.Errorf("forged: got %v, want ErrSigInvalid", err)
	}
}

func TestVerifyHMAC_AnyInputTamperRejected(t *testing.T) {
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	sig := signFor("/orig.pdf", expires, testUserID, testKey)

	// Each row mutates one signed input; the verifier must reject all of them.
	cases := []struct {
		name, path, expires, userID string
	}{
		{"path swap", "/other.pdf", expires, testUserID},
		{"expires swap", "/orig.pdf", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10), testUserID},
		{"user swap", "/orig.pdf", expires, "9c12aa00-0000-4000-8000-000000000001"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := VerifyHMAC(c.path, c.expires, sig, c.userID, testKey); !errors.Is(err, ErrSigInvalid) {
				t.Errorf("got %v, want ErrSigInvalid", err)
			}
		})
	}
}

// The message is path|expires|user: with expires digits and the user an id, a
// link for a file named "a|<later>|<id>" can't serve as one for "a" that lives longer.
func TestVerifyHMAC_RefusesAmbiguousOrFarExpiries(t *testing.T) {
	far := strconv.FormatInt(time.Now().Add(MaxLinkLife+time.Minute).Unix(), 10)
	if err := VerifyHMAC("/p.pdf", far, signFor("/p.pdf", far, testUserID, testKey), testUserID, testKey); !errors.Is(err, ErrSigInvalid) {
		t.Errorf("an expiry past an hour and a quarter ahead: got %v, want ErrSigInvalid", err)
	}
	slow := strconv.FormatInt(time.Now().Add(time.Hour+14*time.Minute).Unix(), 10)
	if err := VerifyHMAC("/p.pdf", slow, signFor("/p.pdf", slow, testUserID, testKey), testUserID, testKey); err != nil {
		t.Errorf("an hour's link read by a clock 14 minutes slow: %v", err)
	}

	soon := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	later := strconv.FormatInt(time.Now().Add(30*24*time.Hour).Unix(), 10)
	crafted := "/Scans/a|" + later
	sig := signFor(crafted, soon, testUserID, testKey)
	if err := VerifyHMAC("/Scans/a", later, sig, soon+"|"+testUserID, testKey); !errors.Is(err, ErrSigInvalid) {
		t.Errorf("a crafted name's link reused for another path: got %v, want ErrSigInvalid", err)
	}
	if err := VerifyHMAC(crafted, soon, sig, testUserID, testKey); err != nil {
		t.Errorf("the crafted name's own link: %v", err)
	}
}

func TestVerifyHMAC_MalformedInputs(t *testing.T) {
	cases := []struct{ path, expires, sig, userID, key, name string }{
		{"", "1", "ab", testUserID, testKey, "empty path"},
		{"/p", "", "ab", testUserID, testKey, "empty expires"},
		{"/p", "1", "", testUserID, testKey, "empty sig"},
		{"/p", "1", "ab", "", testKey, "empty userID"},
		{"/p", "1", "ab", testUserID, "", "empty key"},
		{"/p", "not-a-number", "ab", testUserID, testKey, "non-numeric expires"},
		{"/p", "1", "not-hex-zz", testUserID, testKey, "non-hex sig"},
		{"/p", "+1", "ab", testUserID, testKey, "signed expires"},
		{"/p", " 1", "ab", testUserID, testKey, "spaced expires"},
		{"/p", "1", "ab", "user_123", testKey, "user id that isn't an id"},
		{"/p", "1", "ab", testUserID + "|1", testKey, "user id holding |"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := VerifyHMAC(c.path, c.expires, c.sig, c.userID, c.key); !errors.Is(err, ErrSigInvalid) {
				t.Errorf("got %v, want ErrSigInvalid", err)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	answer := func(v string) *http.Response {
		r := &http.Response{Header: http.Header{}}
		if v != "" {
			r.Header.Set("Retry-After", v)
		}
		return r
	}
	for _, tc := range []struct {
		name, header string
		want         time.Duration
	}{
		{"seconds", "17", 17 * time.Second},
		{"zero", "0", 0},
		{"missing", "", DefaultRetryAfter},
		{"garbage", "soon", DefaultRetryAfter},
		{"negative", "-5", DefaultRetryAfter},
		{"too long", "86400", MaxRetryAfter},
		{"overflowing", "9223372036854775807", MaxRetryAfter},
		{"date passed", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat), 0},
	} {
		if got := RetryAfter(answer(tc.header)); got != tc.want {
			t.Errorf("%s: RetryAfter(%q) = %s, want %s", tc.name, tc.header, got, tc.want)
		}
	}

	at := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	if got := RetryAfter(answer(at)); got < 85*time.Second || got > 90*time.Second {
		t.Errorf("date: RetryAfter(%q) = %s, want about 90s", at, got)
	}
}
