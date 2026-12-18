package orders

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

type src []okx.InstrumentSpec

func (s src) Instruments(_ context.Context, t string) ([]okx.InstrumentSpec, error) {
	var out []okx.InstrumentSpec
	for _, sp := range s {
		if sp.InstType == t {
			out = append(out, sp)
		}
	}
	return out, nil
}

type gw struct {
	mu   sync.Mutex
	sent []okx.OrderArgs
	err  error
}

func (g *gw) PlaceOrder(_ string, a okx.OrderArgs, _ time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	g.sent = append(g.sent, a)
	return nil
}

type rep struct{ got []ExecReport }

func (r *rep) Report(e ExecReport) { r.got = append(r.got, e) }
func (r *rep) last() ExecReport    { return r.got[len(r.got)-1] }

type prices map[string]decimal.Decimal

func (p prices) Mid(s string) (decimal.Decimal, bool) { v, ok := p[s]; return v, ok }

type lookup struct {
	u   okx.OrderUpdate
	err error
}

func (l *lookup) GetOrder(context.Context, string, string, string) (okx.OrderUpdate, error) {
	return l.u, l.err
}

type fixture struct {
	r   *Router
	gw  *gw
	rep *rep
	lk  *lookup
	now *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	specs := src{
		{InstID: "BTC-USDT", InstType: "SPOT", State: "live", TickSz: d("0.1"), LotSz: d("0.00000001"), MinSz: d("0.00001")},
		{InstID: "BTC-USDT-SWAP", InstType: "SWAP", State: "live", TickSz: d("0.1"), LotSz: d("0.01"), MinSz: d("0.01"), CtVal: d("0.01"), CtType: "linear"},
		{InstID: "ETH-USDT", InstType: "SPOT", State: "live", TickSz: d("0.01"), LotSz: d("0.000001"), MinSz: d("0.0001")},
	}
	cfg := []config.Instrument{
		{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SPOT", TdMode: "cash", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: true},
		{HubSymbol: "BTCUSD.perp", InstID: "BTC-USDT-SWAP", InstType: "SWAP", TdMode: "cross", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: true},
		{HubSymbol: "ETHUSD", InstID: "ETH-USDT", InstType: "SPOT", TdMode: "cash", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: false},
	}
	q := slog.New(slog.NewTextHandler(io.Discard, nil))
	is := instruments.New(specs, cfg, q)
	if err := is.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	ids, _ := okx.NewClOrdIDGen("BA", func() time.Time { return now })
	f := &fixture{gw: &gw{}, rep: &rep{}, lk: &lookup{err: okx.ErrOrderNotFound}, now: &now}
	f.r = New(Config{QueueSize: 100, AckTimeout: 500 * time.Millisecond, LookupWindow: 5 * time.Second, LookupEvery: 100 * time.Millisecond}, Deps{
		Instruments: is,
		Prices:      prices{"BTCUSD": d("50000"), "BTCUSD.perp": d("50000"), "ETHUSD": d("3000")},
		Gateways:    map[string]Gateway{"A": f.gw},
		PosMode:     func(string) string { return okx.PosModeNet },
		Lookup:      f.lk,
		Reporter:    f.rep,
		IDs:         ids,
		Log:         q,
		Now:         func() time.Time { return now },
	})
	return f
}

func (f *fixture) submit(n NewOrder) {
	if n.Session == "" {
		n.Session = "S"
	}
	f.r.onNew(n)
}

func ioc(clOrdID, sym, side string, qty, px string) NewOrder {
	s := byte(SideBuy)
	if side == "sell" {
		s = SideSell
	}
	return NewOrder{ClOrdID: clOrdID, Symbol: sym, Side: s, OrdType: '2', TIF: '3', Qty: d(qty), Price: d(px), OnBehalfOf: "B:123", Account: "book1"}
}

func (f *fixture) okxID() string { return f.gw.sent[len(f.gw.sent)-1].ClOrdID }

func (f *fixture) ack(ordID string) {
	f.r.onResponse(okx.OpResponse{ID: f.okxID(), Op: "order", Code: "0", Data: []okx.OpResult{{ClOrdID: f.okxID(), OrdID: ordID, SCode: "0"}}})
}

func TestRejects(t *testing.T) {
	cases := map[string]struct {
		n    NewOrder
		want string
	}{
		"unknown symbol":  {ioc("c1", "NOPE", "buy", "1", "50000"), "unknown symbol"},
		"trading off":     {ioc("c2", "ETHUSD", "buy", "1", "3000"), "trading disabled"},
		"too big":         {ioc("c3", "BTCUSD", "buy", "6", "50000"), "exceeds the limit"},
		"collar":          {ioc("c4", "BTCUSD", "buy", "1", "51000"), "from the OKX mid"},
		"zero qty":        {ioc("c5", "BTCUSD", "buy", "0", "50000"), "must be > 0"},
		"off lot (perp)":  {ioc("c6", "BTCUSD.perp", "buy", "0.000105", "50000"), "lot size"},
		"off tick":        {ioc("c7", "BTCUSD", "buy", "1", "50000.05"), "tick size"},
		"stop order":      {NewOrder{ClOrdID: "c8", Symbol: "BTCUSD", Side: SideBuy, OrdType: '3', TIF: '1', Qty: d("1"), Price: d("50000")}, "unsupported"},
		"bad side":        {NewOrder{ClOrdID: "c9", Symbol: "BTCUSD", Side: '5', OrdType: '2', TIF: '3', Qty: d("1"), Price: d("50000")}, "unsupported side"},
		"missing ClOrdID": {ioc("", "BTCUSD", "buy", "1", "50000"), "missing ClOrdID"},
	}
	for name, c := range cases {
		f := newFixture(t)
		f.submit(c.n)
		if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || !strings.Contains(f.rep.got[0].Text, c.want) {
			t.Errorf("%s: got %+v", name, f.rep.got)
		}
		if len(f.gw.sent) != 0 {
			t.Errorf("%s: order was sent to OKX", name)
		}
	}
}

func TestNoFreshPriceRejects(t *testing.T) {
	f := newFixture(t)
	f.r.d.Prices = prices{}
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "no fresh OKX price") {
		t.Fatalf("got %+v", f.rep.last())
	}
}

func TestDuplicateClOrdID(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if len(f.gw.sent) != 1 || f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "duplicate") {
		t.Fatalf("sent=%d reports=%+v", len(f.gw.sent), f.rep.got)
	}
}

func TestIOCPartialThenCanceled(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if a := f.gw.sent[0]; a.OrdType != "ioc" || a.Sz != "1.00000000" || a.Px != "50000.0" {
		t.Fatalf("args = %+v", a)
	}
	f.ack("111")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "partially_filled", AccFillSz: "0.3", FillSz: "0.3", FillPx: "49999.9", AvgPx: "49999.9", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "canceled", AccFillSz: "0.3", AvgPx: "49999.9", CancelSource: "17"})

	if len(f.rep.got) != 3 {
		t.Fatalf("reports: %+v", f.rep.got)
	}
	n, tr, c := f.rep.got[0], f.rep.got[1], f.rep.got[2]
	if n.ExecType != ExecNew || n.OrderID != "111" || n.OnBehalfOf != "B:123" {
		t.Errorf("new = %+v", n)
	}
	if tr.ExecType != ExecTrade || tr.OrdStatus != StatusPartial || tr.LastQty != "0.3" || tr.LastPx != "49999.9" || tr.CumQty != "0.3" || tr.LeavesQty != "0.7" {
		t.Errorf("trade = %+v", tr)
	}
	if c.ExecType != ExecCanceled || c.CumQty != "0.3" || c.LeavesQty != "0" || !strings.Contains(c.Text, "IOC") {
		t.Errorf("cancel = %+v", c)
	}
}

func TestFOKNoFill(t *testing.T) {
	f := newFixture(t)
	n := ioc("c1", "BTCUSD", "sell", "2", "50000")
	n.TIF = '4'
	f.submit(n)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "9", State: "canceled", AccFillSz: "0", CancelSourceReason: "FOK order not fully filled"})
	if len(f.rep.got) != 2 || f.rep.got[1].ExecType != ExecCanceled || f.rep.got[1].CumQty != "0" || !strings.HasPrefix(f.rep.got[1].Text, "FOK order") {
		t.Fatalf("got %+v", f.rep.got)
	}
	f.ack("9") // late ack after the final state: no extra report
	if len(f.rep.got) != 2 {
		t.Fatalf("late ack produced a report: %+v", f.rep.last())
	}
}

func TestDuplicateAndOutOfOrderPushes(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	id := f.okxID()
	t1 := okx.OrderUpdate{ClOrdID: id, OrdID: "1", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"}
	t2 := okx.OrderUpdate{ClOrdID: id, OrdID: "1", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "49999.9", AvgPx: "49999.96", TradeID: "t2"}
	// Link B delivers t2 first, then both links deliver everything again.
	for _, u := range []okx.OrderUpdate{t2, t1, t2, t1} {
		f.r.onUpdate(u)
	}
	sum := decimal.Zero
	trades := 0
	for _, e := range f.rep.got {
		if e.ExecType == ExecTrade {
			trades++
			sum = sum.Add(d(e.LastQty))
		}
	}
	if !sum.Equal(d("1")) || f.rep.last().OrdStatus != StatusFilled || f.rep.last().CumQty != "1" {
		t.Fatalf("LastQty sum=%s trades=%d last=%+v", sum, trades, f.rep.last())
	}
}

func TestOKXRejectResponse(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.r.onResponse(okx.OpResponse{ID: f.okxID(), Op: "order", Code: "1", Msg: "", Data: []okx.OpResult{{ClOrdID: f.okxID(), SCode: "51008", SMsg: "Order failed. Insufficient balance"}}})
	if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || f.rep.got[0].Text != "OKX 51008: Order failed. Insufficient balance" {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestSwapUnits(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD.perp", "buy", "0.5", "50000"))
	if a := f.gw.sent[0]; a.Sz != "50.00" || a.TdMode != "cross" {
		t.Fatalf("args = %+v", a)
	}
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "1", State: "filled", AccFillSz: "50", FillSz: "50", FillPx: "50000", AvgPx: "50000", TradeID: "x"})
	if l := f.rep.last(); l.LastQty != "0.5" || l.CumQty != "0.5" || l.OrdStatus != StatusFilled {
		t.Fatalf("got %+v", l)
	}
}

// drainLookup runs ack checks and feeds the lookup result back.
func (f *fixture) drainLookup(t *testing.T) {
	t.Helper()
	f.r.checkAcks(context.Background())
	select {
	case e := <-f.r.ev:
		f.r.handle(context.Background(), e)
	case <-time.After(2 * time.Second):
		t.Fatal("no lookup result")
	}
}

func TestLostAckResolvedByLookup(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.lk.err = nil
	f.lk.u = okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "77", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "50000", AvgPx: "50000", TradeID: "t9"}
	*f.now = f.now.Add(600 * time.Millisecond)
	f.drainLookup(t)
	if len(f.rep.got) != 2 || f.rep.got[0].ExecType != ExecNew || f.rep.got[1].OrdStatus != StatusFilled || f.rep.got[1].OrderID != "77" {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestLostOrderRejectedAfterWindow(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	*f.now = f.now.Add(600 * time.Millisecond)
	f.drainLookup(t) // not found yet, inside the window: nothing reported
	if len(f.rep.got) != 0 {
		t.Fatalf("reported too early: %+v", f.rep.got)
	}
	*f.now = f.now.Add(5 * time.Second)
	f.drainLookup(t)
	if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || !strings.Contains(f.rep.got[0].Text, "no record") {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestLookupErrorNeverGuesses(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.lk.err = errors.New("network down")
	*f.now = f.now.Add(10 * time.Second)
	f.drainLookup(t)
	if len(f.rep.got) != 0 {
		t.Fatalf("state guessed while OKX unreachable: %+v", f.rep.got)
	}
}

func TestLinkDownRejectsAndUncertainWaits(t *testing.T) {
	f := newFixture(t)
	f.gw.err = okx.ErrNotReady
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "not available") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.gw.err = okx.ErrSendUncertain
	f.submit(ioc("c2", "BTCUSD", "buy", "1", "50000"))
	if len(f.rep.got) != 1 {
		t.Fatalf("uncertain send must not be reported yet: %+v", f.rep.got)
	}
}

func TestBackPressure(t *testing.T) {
	f := newFixture(t)
	f.r = New(Config{QueueSize: 1}, f.r.d)
	f.r.Submit(ioc("c1", "BTCUSD", "buy", "1", "50000")) // fills the queue (Run not started)
	f.r.Submit(ioc("c2", "BTCUSD", "buy", "1", "50000"))
	if len(f.rep.got) != 1 || f.rep.got[0].ClOrdID != "c2" || !strings.Contains(f.rep.got[0].Text, "queue full") {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestUnexplainedUpdateCounted(t *testing.T) {
	f := newFixture(t)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: "manual", State: "filled"})
	if f.r.stats.Unexplained != 1 || len(f.rep.got) != 0 {
		t.Fatalf("stats=%+v reports=%v", f.r.stats, f.rep.got)
	}
}

func TestLiveTestCap(t *testing.T) {
	f := newFixture(t)
	f.r.d.LiveTest = &LiveTestCap{MaxNotional: d("100"), Symbols: map[string]bool{"BTCUSD": true}}
	f.submit(ioc("c1", "BTCUSD", "buy", "0.01", "50000")) // 500 > 100
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "max_order_notional") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.submit(ioc("c2", "BTCUSD.perp", "buy", "0.001", "50000"))
	if !strings.Contains(f.rep.last().Text, "not in live_test.symbols") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.submit(ioc("c3", "BTCUSD", "buy", "0.001", "50000")) // 50 <= 100
	if len(f.gw.sent) != 1 {
		t.Fatalf("small live-test order was not sent: %+v", f.rep.got)
	}
}
