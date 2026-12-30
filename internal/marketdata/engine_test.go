package marketdata

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

type staticSource []okx.InstrumentSpec

func (s staticSource) Instruments(_ context.Context, t string) ([]okx.InstrumentSpec, error) {
	var out []okx.InstrumentSpec
	for _, sp := range s {
		if sp.InstType == t {
			out = append(out, sp)
		}
	}
	return out, nil
}

type sink struct {
	mu   sync.Mutex
	pubs []Snapshot
}

func (s *sink) Publish(_ Subscription, snap Snapshot) {
	s.mu.Lock()
	s.pubs = append(s.pubs, snap)
	s.mu.Unlock()
}
func (s *sink) all() []Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Snapshot(nil), s.pubs...)
}
func (s *sink) last() Snapshot { a := s.all(); return a[len(a)-1] }

func newTestEngine(t *testing.T) (*Engine, *sink, *time.Time) {
	t.Helper()
	src := staticSource{
		{InstID: "BTC-USDT", InstType: "SPOT", State: "live", TickSz: d("0.1"), LotSz: d("0.00000001"), MinSz: d("0.00001")},
		{InstID: "BTC-USDT-SWAP", InstType: "SWAP", State: "live", TickSz: d("0.1"), LotSz: d("0.01"), MinSz: d("0.01"), CtVal: d("0.01"), CtType: "linear"},
		{InstID: "XRP-USDT", InstType: "SPOT", State: "live", TickSz: d("0.0001"), LotSz: d("0.000001"), MinSz: d("1")},
	}
	cfg := []config.Instrument{
		{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SPOT", LotMultiplier: d("1"), MarketData: true},
		{HubSymbol: "BTCUSD.perp", InstID: "BTC-USDT-SWAP", InstType: "SWAP", LotMultiplier: d("1"), MarketData: true},
		{HubSymbol: "XRPUSD", InstID: "XRP-USDT", InstType: "SPOT", LotMultiplier: d("1000"), MarketData: false},
	}
	is := instruments.New(src, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := is.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	sk := &sink{}
	e := New(Config{Depth: 5, Throttle: 100 * time.Millisecond, StaleAfter: 2 * time.Second}, is, sk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Unix(1_700_000_000, 0)
	e.now = func() time.Time { return now }
	return e, sk, &now
}

func book(inst string, ts int64, seq int64, bid, bsz, ask, asz string) okx.Book {
	return okx.Book{InstID: inst, SeqID: seq, Ts: time.UnixMilli(ts),
		Bids: []okx.Level{{Px: d(bid), Sz: d(bsz)}}, Asks: []okx.Level{{Px: d(ask), Sz: d(asz)}}}
}

func TestSubscribeErrors(t *testing.T) {
	e, _, _ := newTestEngine(t)
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "NOPE"}); !errors.Is(err, ErrUnknownSymbol) {
		t.Errorf("unknown: %v", err)
	}
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "2", HubSymbol: "XRPUSD"}); !errors.Is(err, ErrDisabled) {
		t.Errorf("disabled: %v", err)
	}
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "3", HubSymbol: "BTCUSD"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "3", HubSymbol: "BTCUSD"}); !errors.Is(err, ErrDuplicateReq) {
		t.Errorf("duplicate: %v", err)
	}
	// One request may cover several symbols.
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "3", HubSymbol: "BTCUSD.perp"}); err != nil {
		t.Errorf("multi-symbol request: %v", err)
	}
	if !e.Unsubscribe("s", "3") || len(e.syms) != 0 {
		t.Errorf("unsubscribe by MDReqID must remove every symbol, left %d", len(e.syms))
	}
}

func TestFirstSnapshotIsStaleUntilDataArrives(t *testing.T) {
	e, sk, now := newTestEngine(t)
	var subscribed []string
	e.OnSubscribe = func(ids ...string) { subscribed = append(subscribed, ids...) }
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	if len(subscribed) != 1 || subscribed[0] != "BTC-USDT" {
		t.Fatalf("feed not started: %v", subscribed)
	}
	if !sk.last().Stale {
		t.Fatal("first snapshot without data must be stale (empty)")
	}
	e.OnBook("A", book("BTC-USDT", now.UnixMilli(), 1, "50000", "1.5", "50000.1", "2"))
	e.flush()
	s := sk.last()
	if s.Stale || s.Bids[0].Px != "50000.0" || s.Bids[0].Qty != "1.5" || s.Asks[0].Px != "50000.1" {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestDualFeedArbitration(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	ts := now.UnixMilli()
	e.OnBook("A", book("BTC-USDT", ts, 10, "1", "1", "2", "1"))
	e.OnBook("B", book("BTC-USDT", ts, 10, "1", "1", "2", "1"))     // same update via B: duplicate
	e.OnBook("B", book("BTC-USDT", ts-5, 9, "0.5", "1", "2", "1"))  // older: dropped
	e.OnBook("B", book("BTC-USDT", ts+1, 11, "1.1", "1", "2", "1")) // newer via B: kept
	if st := e.Stats(); st.Duplicates != 2 {
		t.Fatalf("duplicates = %d", st.Duplicates)
	}
	*now = now.Add(100 * time.Millisecond)
	e.flush()
	if s := sk.last(); s.Bids[0].Px != "1.1" {
		t.Fatalf("expected newest book, got %+v", s)
	}
}

func TestSwapSizesConvertedToBaseUnits(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD.perp"})
	e.OnBook("A", book("BTC-USDT-SWAP", now.UnixMilli(), 1, "50000", "250", "50000.1", "3")) // contracts
	e.flush()
	s := sk.last()
	if s.Bids[0].Qty != "2.5" || s.Asks[0].Qty != "0.03" {
		t.Fatalf("sizes not in BTC: %+v", s)
	}
}

func TestThrottleLatestValueWins(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	n0 := len(sk.all())
	for i := int64(1); i <= 50; i++ {
		e.OnBook("A", book("BTC-USDT", now.UnixMilli()+i, i, "100", "1", "100.1", "1"))
	}
	e.OnBook("A", book("BTC-USDT", now.UnixMilli()+99, 99, "101", "1", "101.1", "1"))
	// The first update went out at once; the rest wait for the interval.
	if got := len(sk.all()) - n0; got != 1 || sk.last().Bids[0].Px != "100.0" {
		t.Fatalf("leading update: %d snapshots, last %+v", got, sk.last())
	}
	*now = now.Add(50 * time.Millisecond)
	e.flush() // interval not up: held
	if got := len(sk.all()) - n0; got != 1 {
		t.Fatalf("sent before the interval: %d", got)
	}
	*now = now.Add(50 * time.Millisecond)
	e.flush()
	e.flush() // nothing new: no extra publish
	if got := len(sk.all()) - n0; got != 2 {
		t.Fatalf("published %d snapshots, want 2 (leading + latest)", got)
	}
	if sk.last().Bids[0].Px != "101.0" {
		t.Fatalf("latest value lost: %+v", sk.last())
	}
}

func TestStalePullAndRecovery(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	e.OnBook("A", book("BTC-USDT", now.UnixMilli(), 1, "100", "1", "100.1", "1"))
	e.flush()
	if sk.last().Stale {
		t.Fatal("should be live")
	}
	*now = now.Add(2500 * time.Millisecond) // silence > StaleAfter
	e.flush()
	if !sk.last().Stale || len(sk.last().Bids) != 0 {
		t.Fatalf("price not pulled: %+v", sk.last())
	}
	n := len(sk.all())
	e.flush()
	if len(sk.all()) != n {
		t.Fatal("stale pull must be sent once, not every tick")
	}
	e.OnBook("B", book("BTC-USDT", now.UnixMilli(), 2, "100", "1", "100.1", "1"))
	e.flush()
	if sk.last().Stale {
		t.Fatal("price not restored after fresh data")
	}
	if e.Stats().StalePulls != 1 {
		t.Fatalf("stale pulls = %d", e.Stats().StalePulls)
	}
}

func TestCrossedBookIgnored(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	e.OnBook("A", book("BTC-USDT", now.UnixMilli(), 1, "100", "1", "100.1", "1"))
	e.OnBook("A", book("BTC-USDT", now.UnixMilli()+1, 2, "101", "1", "100.1", "1"))
	e.flush()
	if sk.last().Bids[0].Px != "100.0" || e.Stats().Crossed != 1 {
		t.Fatalf("crossed book leaked: %+v", sk.last())
	}
}

func TestUnsubscribeStopsFeedOnLastSubscriber(t *testing.T) {
	e, _, _ := newTestEngine(t)
	var stopped []string
	e.OnUnsubscribe = func(ids ...string) { stopped = append(stopped, ids...) }
	_ = e.Subscribe(Subscription{Session: "s1", MDReqID: "1", HubSymbol: "BTCUSD"})
	_ = e.Subscribe(Subscription{Session: "s2", MDReqID: "1", HubSymbol: "BTCUSD"})
	e.Unsubscribe("s1", "1")
	if len(stopped) != 0 {
		t.Fatal("feed stopped while a subscriber remains")
	}
	e.DropSession("s2")
	if len(stopped) != 1 || stopped[0] != "BTC-USDT" {
		t.Fatalf("feed not stopped: %v", stopped)
	}
}

func TestDepthTrim(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD", Depth: 1})
	b := okx.Book{InstID: "BTC-USDT", Ts: time.UnixMilli(now.UnixMilli()),
		Bids: []okx.Level{{Px: d("100"), Sz: d("1")}, {Px: d("99.9"), Sz: d("2")}},
		Asks: []okx.Level{{Px: d("100.1"), Sz: d("1")}, {Px: d("100.2"), Sz: d("2")}}}
	e.OnBook("A", b)
	e.flush()
	if s := sk.last(); len(s.Bids) != 1 || len(s.Asks) != 1 {
		t.Fatalf("depth not trimmed: %+v", s)
	}
}

func TestQuoteLatency(t *testing.T) {
	e, _, now := newTestEngine(t)
	e.Offset = func() time.Duration { return 5 * time.Millisecond } // OKX clock 5 ms ahead
	if err := e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"}); err != nil {
		t.Fatal(err)
	}
	// OKX stamped the book 20 ms before it arrived (local now + 5 ms offset).
	// Nothing sent recently: it goes out at once.
	e.OnBook("A", book("BTC-USDT", now.Add(5*time.Millisecond-20*time.Millisecond).UnixMilli(), 1, "100", "1", "101", "1"))
	q := e.Quotes()[0]
	if q.OKXToNexusMs != 20 || q.NexusToFIXMs != 0 || q.LastSent.IsZero() {
		t.Fatalf("latency: %+v", q)
	}
	// The next one, 10 ms later, waits for the 100 ms interval: 90 ms.
	*now = now.Add(10 * time.Millisecond)
	e.OnBook("A", book("BTC-USDT", now.Add(5*time.Millisecond).UnixMilli(), 2, "100", "1", "101.5", "1"))
	*now = now.Add(90 * time.Millisecond)
	e.flush()
	if q := e.Quotes()[0]; q.NexusToFIXMs != 90 || q.NexusToFIXAvgMs <= 0 || q.UpdatesPerSec <= 0 {
		t.Fatalf("held update: %+v", q)
	}
	// A clock behind OKX's book time shows 0, never negative.
	e.OnBook("A", book("BTC-USDT", now.Add(time.Second).UnixMilli(), 3, "100", "1", "101", "1"))
	if q := e.Quotes()[0]; q.OKXToNexusMs != 0 {
		t.Fatalf("negative delay shown: %v", q.OKXToNexusMs)
	}
	*now = now.Add(11 * time.Second)
	if q := e.Quotes()[0]; q.UpdatesPerSec != 0 {
		t.Fatalf("rate after 11 s silence: %v", q.UpdatesPerSec)
	}
}

func TestWatchFollowsPricesWithoutSubscriber(t *testing.T) {
	e, sk, now := newTestEngine(t)
	var started, stopped []string
	e.OnSubscribe = func(ids ...string) { started = append(started, ids...) }
	e.OnUnsubscribe = func(ids ...string) { stopped = append(stopped, ids...) }

	e.Watch("BTCUSD", "XRPUSD", "NOPE") // XRPUSD has market data off; NOPE unknown
	if len(started) != 1 || started[0] != "BTC-USDT" {
		t.Fatalf("watch started %v", started)
	}
	e.OnBook("A", book("BTC-USDT", now.UnixMilli(), 1, "100", "1", "101", "1"))
	*now = now.Add(150 * time.Millisecond)
	e.flush()
	if len(sk.all()) != 0 {
		t.Fatal("published with no subscriber")
	}
	q := e.Quotes()
	if len(q) != 1 || !q[0].Watched || q[0].State != "live" || q[0].Bid != "100" || q[0].OKXUpdatesPerSec == 0 {
		t.Fatalf("watched quote: %+v", q)
	}
	if _, ok := e.Mid("BTCUSD"); !ok {
		t.Fatal("no mid for a watched symbol")
	}

	// A FIX subscriber comes and goes: the feed stays while watched.
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	e.DropSession("s")
	if len(stopped) != 0 || len(e.Quotes()) != 1 {
		t.Fatalf("watched feed stopped: %v", stopped)
	}

	// Taken off the list: stops, unless a subscriber still has it.
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "2", HubSymbol: "BTCUSD"})
	e.Watch()
	if len(stopped) != 0 {
		t.Fatal("feed stopped while subscribed")
	}
	e.DropSession("s")
	if len(stopped) != 1 || stopped[0] != "BTC-USDT" || len(e.Quotes()) != 0 {
		t.Fatalf("not stopped after unwatch: %v", stopped)
	}
	e.Watch("BTCUSD")
	e.Watch()
	if len(stopped) != 2 {
		t.Fatalf("unwatched with no subscriber not stopped: %v", stopped)
	}
}

func TestLeadingEdgeAfterQuietPeriod(t *testing.T) {
	e, sk, now := newTestEngine(t)
	_ = e.Subscribe(Subscription{Session: "s", MDReqID: "1", HubSymbol: "BTCUSD"})
	for i := int64(1); i <= 5; i++ {
		*now = now.Add(200 * time.Millisecond) // slower than the 100 ms cap
		n := len(sk.all())
		e.OnBook("A", book("BTC-USDT", now.UnixMilli(), i, "100", "1", "100.1", "1"))
		if len(sk.all()) != n+1 {
			t.Fatalf("update %d not sent at once", i)
		}
	}
	if q := e.Quotes()[0]; q.NexusToFIXMs != 0 {
		t.Fatalf("delay on quiet market: %v", q.NexusToFIXMs)
	}
	// Watched symbols without a subscriber send nothing.
	e.DropSession("s")
	e.Watch("BTCUSD")
	n := len(sk.all())
	*now = now.Add(time.Second)
	e.OnBook("A", book("BTC-USDT", now.UnixMilli(), 9, "100", "1", "100.1", "1"))
	e.flush()
	if len(sk.all()) != n {
		t.Fatal("published with no subscriber")
	}
}
