package pair

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClaimRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"expired code", http.StatusNotFound, `{"status_code":404,"message":"code invalid or expired","extra":null,"message_code":"bridge.pairing-code-invalid","code":"bridge.pairing-code-invalid"}`, ErrCodeInvalid},
		{"throttled", http.StatusTooManyRequests, `{"status_code":429,"message":"Too many requests","message_code":"general.too-many-requests"}`, ErrTooManyAttempts},
		{"throttled without a body", http.StatusTooManyRequests, ``, ErrTooManyAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bridges/claim" {
					t.Errorf("path = %s", r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			if _, _, err := Claim(srv.URL, "ABCD1234", ""); !errors.Is(err, tc.want) {
				t.Errorf("Claim = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestClaimOtherFailureKeepsTheAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"bridges quota exceeded","message_code":"auth.insufficient-quota"}`))
	}))
	defer srv.Close()

	_, _, err := Claim(srv.URL, "ABCD1234", "")
	if err == nil || errors.Is(err, ErrCodeInvalid) || errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("Claim = %v, want the API's own refusal", err)
	}
	if !strings.Contains(err.Error(), "HTTP 409") || !strings.Contains(err.Error(), "bridges quota exceeded") {
		t.Errorf("Claim = %v, want the status and the API's message", err)
	}
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.MessageCode != MessageQuotaFull {
		t.Errorf("Claim = %#v, want a RefusedError with %s", err, MessageQuotaFull)
	}
}

func TestClaimedGateway(t *testing.T) {
	for _, tc := range []struct{ api, raw, want string }{
		{"https://api.viaveritas.app", "wss://bridges.viaveritas.app/", "wss://bridges.viaveritas.app"},
		{"https://api.viaveritas.app", "ws://bridges.viaveritas.app", ""},
		{"http://localhost:3000", "ws://localhost:8090", "ws://localhost:8090"},
		{"https://api.viaveritas.app", "https://bridges.viaveritas.app", ""},
		{"https://api.viaveritas.app", "", ""},
	} {
		if got := claimedGateway(tc.api, tc.raw); got != tc.want {
			t.Errorf("claimedGateway(%q, %q) = %q, want %q", tc.api, tc.raw, got, tc.want)
		}
	}
}
