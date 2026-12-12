package heartbeat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/httpx"
)

func drainNudges(t *testing.T) {
	t.Helper()
	drain := func() {
		select {
		case <-nudges:
		default:
		}
	}
	drain()
	t.Cleanup(drain)
}

func TestSendReadsRetryAfterOn429(t *testing.T) {
	config.SetPath(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPath("") })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	a := Send(context.Background(), config.Defaults(), srv.Client(), srv.URL, nil)
	if a.OK || a.RetryAfter != 12*time.Second {
		t.Fatalf("Send = %+v, want not OK with RetryAfter 12s", a)
	}
}

func TestSendOtherFailureAsksNoWait(t *testing.T) {
	config.SetPath(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPath("") })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	if a := Send(context.Background(), config.Defaults(), srv.Client(), srv.URL, nil); a.OK || a.RetryAfter != 0 {
		t.Fatalf("Send = %+v, want not OK and no wait", a)
	}
}

func TestPaceKeepsMinGapAfterANudge(t *testing.T) {
	drainNudges(t)
	sent := time.Now().Add(-MinGap + 200*time.Millisecond)
	Nudge()
	start := time.Now()
	if !Pace(context.Background(), sent, Answer{OK: true}) {
		t.Fatal("Pace = false")
	}
	if took := time.Since(start); took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("Pace took %s, want about 200ms (the rest of MinGap)", took)
	}
}

func TestPaceGoesAtOnceOnANudgeLongAfter(t *testing.T) {
	drainNudges(t)
	Nudge()
	start := time.Now()
	if !Pace(context.Background(), time.Now().Add(-time.Minute), Answer{OK: true}) {
		t.Fatal("Pace = false")
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("Pace took %s, want no wait", took)
	}
}

func TestPaceWaitsRetryAfterWhateverNudges(t *testing.T) {
	drainNudges(t)
	Nudge()
	start := time.Now()
	if !Pace(context.Background(), time.Now().Add(-time.Minute), Answer{RetryAfter: 250 * time.Millisecond}) {
		t.Fatal("Pace = false")
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("Pace took %s, want the 250ms asked for despite the nudge", took)
	}
}

func TestPaceStopsWithItsContext(t *testing.T) {
	drainNudges(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if Pace(ctx, time.Now(), Answer{OK: true}) {
		t.Error("Pace = true after its context ended")
	}
	Nudge()
	if Pace(ctx, time.Now(), Answer{OK: true}) {
		t.Error("Pace = true after its context ended, within MinGap of a nudge")
	}
}

func TestSetSyncResultKeepsTheOutcomeOverARateLimit(t *testing.T) {
	t.Cleanup(func() { SetSyncResult(nil) })
	failed := errors.New("sync rejected: HTTP 500")
	SetSyncResult(nil)
	if !SetSyncResult(failed) {
		t.Fatal("a new failure should count as a change")
	}
	if SetSyncResult(&httpx.RateLimited{Wait: time.Minute}) {
		t.Error("a 429 counted as a change")
	}
	if got := SyncResult(); got != failed {
		t.Errorf("SyncResult = %v, want the failure before the 429", got)
	}
	SetSyncResult(nil)
	SetSyncResult(&httpx.RateLimited{Wait: time.Minute})
	if got := SyncResult(); got != nil {
		t.Errorf("SyncResult = %v, want nil kept over the 429", got)
	}
}
