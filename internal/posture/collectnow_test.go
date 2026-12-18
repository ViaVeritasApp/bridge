package posture

import (
	"context"
	"errors"
	"slices"
	"testing"

	"bridge/internal/protocol"
)

func TestCollectNow(t *testing.T) {
	product := "pf"
	c, sw, sock := testCollector(true, false, map[protocol.PostureKind]CollectFunc{
		protocol.PostureFirewall: func(context.Context, bool) (any, error) { return &Firewall{Enabled: true, Product: product}, nil },
		protocol.PostureSecurity: func(context.Context, bool) (any, error) { return nil, ErrUnavailable },
		protocol.PostureAccounts: func(context.Context, bool) (any, error) { return &Accounts{Accounts: []Account{{Name: "alice"}}}, nil },
		protocol.PostureUpdates:  func(context.Context, bool) (any, error) { return nil, errors.New("apt is locked") },
	})
	ctx := context.Background()
	asked := []protocol.PostureKind{protocol.PostureFirewall, protocol.PostureSecurity, protocol.PostureAccounts, protocol.PostureUpdates, protocol.PostureDisks}
	want := []protocol.PostureCollectedKind{
		{Kind: protocol.PostureFirewall, Sent: true},
		{Kind: protocol.PostureSecurity, Unavailable: true},
		{Kind: protocol.PostureAccounts, Unavailable: true}, // names people, and personal is off
		{Kind: protocol.PostureUpdates, Unavailable: true},
		{Kind: protocol.PostureDisks, Unavailable: true}, // no collector for it
	}
	if got := c.CollectNow(ctx, asked); !slices.Equal(got, want) {
		t.Fatalf("first:\n got %+v\nwant %+v", got, want)
	}
	if got := sock.take(); len(got) != 1 || got[0].Kind != protocol.PostureFirewall {
		t.Fatalf("sent %v", kinds(got))
	}

	if got := c.CollectNow(ctx, []protocol.PostureKind{protocol.PostureFirewall}); !slices.Equal(got, []protocol.PostureCollectedKind{{Kind: protocol.PostureFirewall, Unchanged: true}}) {
		t.Fatalf("again: %+v", got)
	}
	if got := sock.take(); len(got) != 0 {
		t.Fatalf("an unchanged kind went: %v", kinds(got))
	}

	product = "alf"
	sock.down = true
	if got := c.CollectNow(ctx, []protocol.PostureKind{protocol.PostureFirewall}); !slices.Equal(got, []protocol.PostureCollectedKind{{Kind: protocol.PostureFirewall}}) {
		t.Fatalf("socket down: %+v", got)
	}
	sock.down = false

	sw.set(true, true)
	got := c.CollectNow(ctx, []protocol.PostureKind{protocol.PostureAccounts})
	if !slices.Equal(got, []protocol.PostureCollectedKind{{Kind: protocol.PostureAccounts, Sent: true}}) {
		t.Fatalf("accounts with personal on: %+v", got)
	}

	sw.set(false, true)
	c.Changed()
	sock.take()
	got = c.CollectNow(ctx, []protocol.PostureKind{protocol.PostureFirewall})
	if !slices.Equal(got, []protocol.PostureCollectedKind{{Kind: protocol.PostureFirewall, Unavailable: true}}) || len(sock.take()) != 0 {
		t.Fatalf("inventory off: %+v", got)
	}
}

func TestCollectNowEveryKind(t *testing.T) {
	c, _, _ := testCollector(true, true, map[protocol.PostureKind]CollectFunc{})
	got := c.CollectNow(context.Background(), nil)
	if len(got) != len(protocol.PostureKinds) {
		t.Fatalf("%d kinds, want %d", len(got), len(protocol.PostureKinds))
	}
	for _, k := range protocol.PostureKinds {
		if !slices.ContainsFunc(got, func(g protocol.PostureCollectedKind) bool { return g.Kind == k && g.Unavailable }) {
			t.Fatalf("%s missing from %+v", k, got)
		}
	}
}

func TestRead(t *testing.T) {
	updates := &Updates{Source: "apt", Pending: []PendingUpdate{{Name: "openssl", To: "3.0.2"}}}
	c, sw, sock := testCollector(true, false, map[protocol.PostureKind]CollectFunc{
		protocol.PostureUpdates: func(context.Context, bool) (any, error) { return updates, nil },
	})
	got, err := c.Read(context.Background(), protocol.PostureUpdates)
	if err != nil || got != updates {
		t.Fatalf("read %v %v", got, err)
	}
	if len(sock.take()) != 0 {
		t.Fatal("reading sent it")
	}
	sw.set(false, false)
	if _, err := c.Read(context.Background(), protocol.PostureUpdates); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("inventory off: %v", err)
	}
}
