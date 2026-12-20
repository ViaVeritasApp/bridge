package heartbeat

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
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

func paired(t *testing.T) config.Config {
	t.Helper()
	config.SetPath(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPath("") })
	cfg := config.Defaults()
	cfg.BridgeID, cfg.ClientID, cfg.ClientSecret = "b", "id", "secret"
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The answer of frames.json's heartbeat_answer example, with what else it may carry, is taken in.
func TestApplyTakesTheAnswer(t *testing.T) {
	cfg := paired(t)
	data := json.RawMessage(`{"allowed_origin":["https://portal-dev.viaveritas.app","https://localhost","capacitor://localhost"],"portal_features":{"files":false},"ice_servers":[{"urls":["stun:stun.viaveritas.app:3478"]}],"signing_key":"k1","update":{"version":"1.4.0","asset":"a","url":"https://x/a","sums_url":"https://x/s","signature_url":"https://x/g"}}`)
	a := Apply(cfg, data)
	if !a.OK || a.Update == nil || a.Update.Version != "1.4.0" {
		t.Fatalf("Apply = %+v", a)
	}
	got := config.LoadOrDefaults()
	if got.SigningKey != "k1" || len(got.AllowedOrigin) != 3 || got.PortalAllows(config.FeatureFiles) || got.LastHeartbeatAt == "" {
		t.Fatalf("config after the answer: %+v", got)
	}
	if ice := ICEServers(); !slices.Equal(ice, []string{"stun:stun.viaveritas.app:3478"}) {
		t.Fatalf("ICE servers %v", ice)
	}
}

func TestApplyLeavesAsideTheAnswerOfAnotherPairing(t *testing.T) {
	cfg := paired(t)
	cfg.ClientID = "someone-before"
	Apply(cfg, json.RawMessage(`{"signing_key":"k2"}`))
	if got := config.LoadOrDefaults(); got.SigningKey != "" {
		t.Fatalf("the answer to another pairing was kept: %q", got.SigningKey)
	}
}

func TestBodyIsTheHeartbeat(t *testing.T) {
	cfg := paired(t)
	t.Cleanup(func() { SetSyncResult(nil) })
	SetSyncResult(errors.New("sync rejected: HTTP 500"))
	b, err := json.Marshal(Body(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["protocol"] != float64(config.Protocol) || m["sync_error"] != "sync rejected: HTTP 500" || m["features"] == nil || m["capabilities"] == nil {
		t.Fatalf("body %s", b)
	}
	if config.Protocol != 4 {
		t.Fatalf("protocol %d", config.Protocol)
	}
}

func TestPaceKeepsMinGapAfterANudge(t *testing.T) {
	drainNudges(t)
	sent := time.Now().Add(-MinGap + 200*time.Millisecond)
	Nudge()
	start := time.Now()
	if !Pace(context.Background(), sent, Answer{OK: true}, Interval) {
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
	if !Pace(context.Background(), time.Now().Add(-time.Minute), Answer{OK: true}, Interval) {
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
	if !Pace(context.Background(), time.Now().Add(-time.Minute), Answer{RetryAfter: 250 * time.Millisecond}, Interval) {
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
	if Pace(ctx, time.Now(), Answer{OK: true}, Interval) {
		t.Error("Pace = true after its context ended")
	}
	Nudge()
	if Pace(ctx, time.Now(), Answer{OK: true}, Interval) {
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

func TestParseICEServers(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want []string
		ok   bool
	}{
		{`["stun:stun.viaveritas.app:3478"]`, []string{"stun:stun.viaveritas.app:3478"}, true},
		{`[{"urls":["stun:a:3478","turn:b:3478"]},{"urls":"stun:c:3478"}]`, []string{"stun:a:3478", "stun:c:3478"}, true},
		{`["stun:a:3478","stun:a:3478","turns:x"]`, []string{"stun:a:3478"}, true},
		{`[]`, []string{}, true},
		{`"stun:a"`, nil, false},
	} {
		got, ok := parseICEServers(json.RawMessage(c.raw))
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("%s = %q, %v", c.raw, got, ok)
		}
	}
}
