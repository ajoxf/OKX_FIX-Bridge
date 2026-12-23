package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

// OKX's clock is 45 s behind this host: without the sync every signed
// request and WS login would be refused (OKX allows 30 s). The bridge
// syncs before logging in, trades, and reports the offset.
func TestClockSkewSyncedAtStart(t *testing.T) {
	fake, ep := newFake(t)
	fake.SetClockOffset(-45 * time.Second)
	cfg := testConfig(t)
	br := startBridge(t, cfg, ep)
	waitLinks(t, br)
	e := &env{fake: fake, br: br, cfg: cfg, hub: startHub(t, cfg)}
	if off := br.Clock.Offset(); off > -44*time.Second || off < -46*time.Second {
		t.Fatalf("offset = %s, want about -45s", off)
	}
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "live", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	xs := send(t, e, hubsim.Order{ClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("o1 = %+v", xs)
	}
}

// OKX's clock jumps 40 s ahead mid-run: expTime (1 s on our clock) has
// already passed on OKX's, so OKX drops the order and the bridge rejects
// it; after the resync orders fill again.
func TestClockSkewResync(t *testing.T) {
	e := tradeEnv(t)
	e.fake.SetClockOffset(40 * time.Second)
	xs := send(t, e, hubsim.Order{ClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "8" || e.fake.Expired() != 1 {
		t.Fatalf("o1 = %+v, expired %d", xs, e.fake.Expired())
	}
	if err := e.br.SyncClock(context.Background()); err != nil {
		t.Fatal(err)
	}
	xs = send(t, e, hubsim.Order{ClOrdID: "o2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("o2 = %+v", xs)
	}
}
