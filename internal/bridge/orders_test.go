package bridge

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

// tradeEnv is an env with live market data for BTCUSD and BTCUSD.perp, so
// orders pass the fresh-price check.
func tradeEnv(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD", "BTCUSD.perp"); err != nil {
		t.Fatal(err)
	}
	for _, sym := range []string{"BTCUSD", "BTCUSD.perp"} {
		waitQuote(t, e.hub, 5*time.Second, "live "+sym, func(q hubsim.Quote) bool { return q.Symbol == sym && len(q.Bids) > 0 })
	}
	return e
}

// execsUntilFinal collects reports for clOrdID until OrdStatus 2, 4 or 8.
func execsUntilFinal(t *testing.T, hub *hubsim.Client, clOrdID string) []hubsim.Exec {
	t.Helper()
	var got []hubsim.Exec
	deadline := time.After(8 * time.Second)
	for {
		select {
		case x := <-hub.Execs:
			if x.ClOrdID != clOrdID {
				continue
			}
			got = append(got, x)
			if x.OrdStatus == "2" || x.OrdStatus == "4" || x.OrdStatus == "8" {
				return got
			}
		case <-deadline:
			t.Fatalf("no final report for %s; got %+v", clOrdID, got)
		}
	}
}

func execTypes(xs []hubsim.Exec) string {
	var b strings.Builder
	for _, x := range xs {
		b.WriteString(x.ExecType)
	}
	return b.String()
}

func send(t *testing.T, e *env, o hubsim.Order) []hubsim.Exec {
	t.Helper()
	if o.Account == "" {
		o.Account = "book1"
	}
	if err := e.hub.SendOrder("trade", o); err != nil {
		t.Fatal(err)
	}
	return execsUntilFinal(t, e.hub, o.ClOrdID)
}

func TestOrderIOCFullFill(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.5", Price: "50000.1", OnBehalfOf: "B:42"})
	if execTypes(xs) != "0F" {
		t.Fatalf("exec types = %s: %+v", execTypes(xs), xs)
	}
	f := xs[1]
	if f.OrdStatus != "2" || f.CumQty != "0.5" || f.LeavesQty != "0" || f.LastPx != "50000.1" || f.LastQty != "0.5" || f.DeliverTo != "B:42" {
		t.Fatalf("fill = %+v", f)
	}
	if xs[0].OrderID == "" || xs[0].OrderID != f.OrderID {
		t.Fatalf("OKX ordId not carried: %+v", xs)
	}
}

func TestOrderIOCPartialThenCanceled(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "1", Price: "50000.1"})
	if execTypes(xs) != "0F4" {
		t.Fatalf("exec types = %s: %+v", execTypes(xs), xs)
	}
	// A spot buy goes to OKX with its fee added (DEVIATIONS #50): OKX's 0.75
	// is reported scaled back to the client, never more than the account got.
	part := decimal.RequireFromString(xs[1].LastQty)
	if part.GreaterThan(decimal.RequireFromString("0.75").Mul(decimal.RequireFromString("0.999"))) || part.LessThan(decimal.RequireFromString("0.749")) ||
		xs[1].OrdStatus != "1" || !part.Add(decimal.RequireFromString(xs[1].LeavesQty)).Equal(decimal.NewFromInt(1)) {
		t.Fatalf("partial = %+v", xs[1])
	}
	if c := xs[2]; c.CumQty != xs[1].LastQty || c.LeavesQty != "0" || !strings.Contains(c.Text, "IOC") {
		t.Fatalf("cancel = %+v", c)
	}
}

func TestOrderIOCNoLiquidity(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o3", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "1", Price: "50000"})
	if execTypes(xs) != "04" || xs[1].CumQty != "0" || !strings.Contains(xs[1].Text, "IOC order: unfilled part cancelled") {
		t.Fatalf("got %+v", xs)
	}
}

func TestOrderFOKKilled(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o4", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "4", Qty: "1", Price: "50000.1"})
	if execTypes(xs) != "04" || xs[1].CumQty != "0" || !strings.Contains(xs[1].Text, "FOK") {
		t.Fatalf("got %+v", xs)
	}
}

// OKX (since 2026-08-20): a post-only order that would take liquidity is
// pushed only as "canceled" (cancelSource 31), with no "live" first. Nexus
// reports it as canceled with OKX's reason and nothing filled.
func TestOrderPostOnlyWouldCross(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "po1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", ExecInst: "6", Qty: "0.1", Price: "50000.1"})
	last := xs[len(xs)-1]
	if last.ExecType != "4" || last.OrdStatus != "4" || last.CumQty != "0" || !strings.Contains(last.Text, "post-only") ||
		!strings.Contains(last.Text, "cancelSource 31") {
		t.Fatalf("got %s %+v", execTypes(xs), xs)
	}
	for _, x := range xs {
		if x.ExecType == "F" {
			t.Fatalf("post-only order filled: %+v", xs)
		}
	}
	if n := e.br.Orders.Stats().Open; n != 0 {
		t.Fatalf("%d orders still working", n)
	}
}

func TestOrderGTCRests(t *testing.T) {
	e := tradeEnv(t)
	if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: "o5", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "1", Price: "49990"}); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-e.hub.Execs:
		if x.ClOrdID != "o5" || x.ExecType != "0" || x.LeavesQty != "1" {
			t.Fatalf("got %+v", x)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no New for resting order")
	}
	select {
	case x := <-e.hub.Execs:
		t.Fatalf("resting order got another report: %+v", x)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestOrderWorkingFarFromMarket: a GTC buy 10% below the market (an MT5
// pending order) passes the collar, rests at OKX and is listed as working.
func TestOrderWorkingFarFromMarket(t *testing.T) {
	e := tradeEnv(t)
	if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: "w1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "1", Price: "45000"}); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-e.hub.Execs:
		if x.ClOrdID != "w1" || x.ExecType != "0" || x.LeavesQty != "1" {
			t.Fatalf("got %+v", x)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no New for the working order")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		open := e.br.Orders.OpenOrders()
		if len(open) == 1 && open[0].ClOrdID == "w1" && e.fake.OpenOrders() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("working order not listed: %+v", open)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestOrderMarketSell(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o6", Symbol: "BTCUSD", Side: "2", OrdType: "1", Qty: "0.5"})
	if execTypes(xs) != "0F" || xs[1].LastPx != "50000" || xs[1].CumQty != "0.5" {
		t.Fatalf("got %+v", xs)
	}
}

func TestOrderPerpContracts(t *testing.T) {
	e := tradeEnv(t)
	xs := send(t, e, hubsim.Order{ClOrdID: "o7", Symbol: "BTCUSD.perp", Side: "1", OrdType: "2", TIF: "3", Qty: "0.02", Price: "50010.5"})
	if execTypes(xs) != "0F" || xs[1].LastQty != "0.02" {
		t.Fatalf("got %+v", xs)
	}
}

func TestOrderOKXReject(t *testing.T) {
	e := tradeEnv(t)
	e.fake.RejectOrders("51008", "Order failed. Insufficient USDT balance in account")
	xs := send(t, e, hubsim.Order{ClOrdID: "o8", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.5", Price: "50000.1"})
	if execTypes(xs) != "8" || !strings.Contains(xs[0].Text, "51008") {
		t.Fatalf("got %+v", xs)
	}
}

func TestOrderLostIsRejectedAfterLookupWindow(t *testing.T) {
	e := tradeEnv(t)
	e.fake.LoseOrders(true)
	start := time.Now()
	xs := send(t, e, hubsim.Order{ClOrdID: "o9", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.5", Price: "50000.1"})
	if execTypes(xs) != "8" || !strings.Contains(xs[0].Text, "no record") {
		t.Fatalf("got %+v", xs)
	}
	if time.Since(start) < e.cfg.Orders.LookupWindow.Duration {
		t.Fatalf("rejected before the lookup window ended")
	}
}

func TestOrderAckLostButFillsPushed(t *testing.T) {
	e := tradeEnv(t)
	e.fake.DropAcks(true)
	xs := send(t, e, hubsim.Order{ClOrdID: "o10", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.5", Price: "50000.1"})
	if execTypes(xs) != "0F" || xs[1].CumQty != "0.5" {
		t.Fatalf("got %+v", xs)
	}
}

func TestOrderRejectsBeforeOKX(t *testing.T) {
	e := tradeEnv(t)
	cases := []struct {
		o    hubsim.Order
		want string
	}{
		{hubsim.Order{ClOrdID: "r1", Symbol: "ETHUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "1", Price: "3000"}, "no fresh OKX price"},
		{hubsim.Order{ClOrdID: "r2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "1", Price: "60000"}, "collar"},
		{hubsim.Order{ClOrdID: "r3", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "50", Price: "50000.1"}, "exceeds the limit"},
	}
	for _, c := range cases {
		xs := send(t, e, c.o)
		if execTypes(xs) != "8" || !strings.Contains(xs[0].Text, c.want) {
			t.Errorf("%s: got %+v", c.o.ClOrdID, xs)
		}
	}
	// Duplicate of an accepted order's ClOrdID.
	send(t, e, hubsim.Order{ClOrdID: "dup", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	xs := send(t, e, hubsim.Order{ClOrdID: "dup", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if execTypes(xs) != "8" || !strings.Contains(xs[0].Text, "duplicate") {
		t.Fatalf("duplicate: %+v", xs)
	}
}

// In OKX multi-currency margin, spot goes as cross margin: market buys as an
// IOC at mid + collar, market sells as market in the coin. Cash spot orders
// would be refused there (51000 tdMode).
func TestSpotOrdersInMultiCurrencyAccount(t *testing.T) {
	fake, ep := newFake(t)
	fake.AcctLv = "3"
	fake.PriceBandPct = "0.2" // OKX's band, tighter than the 1% collar: buys above it are refused (51137)
	cfg := testConfig(t)
	br := startBridge(t, cfg, ep)
	e := &env{fake: fake, br: br, cfg: cfg}
	waitLinks(t, br)
	waitFor(t, "OKX price band read", func() bool { _, ok := br.bands.buyLimit("BTC-USDT"); return ok })
	e.hub = startHub(t, cfg)
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "live BTCUSD", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })

	buy := send(t, e, hubsim.Order{ClOrdID: "mb", Symbol: "BTCUSD", Side: "1", OrdType: "1", TIF: "1", Qty: "0.1", Price: "50000.1"})
	if x := buy[len(buy)-1]; x.OrdStatus != "2" || x.CumQty != "0.1" {
		t.Fatalf("market buy: %+v", buy)
	}
	sell := send(t, e, hubsim.Order{ClOrdID: "ms", Symbol: "BTCUSD", Side: "2", OrdType: "1", TIF: "1", Qty: "0.1", Price: "50000"})
	if x := sell[len(sell)-1]; x.OrdStatus != "2" || x.CumQty != "0.1" {
		t.Fatalf("market sell: %+v", sell)
	}

	// A working limit order (MT5 pending at a price) rests at OKX and in
	// Nexus until cancelled.
	if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: "wl", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "0.1", Price: "49900", Account: "book1"}); err != nil {
		t.Fatal(err)
	}
	waitExec(t, e.hub, "wl", "0")
	if open := br.Orders.OpenOrders(); len(open) != 1 || open[0].ClOrdID != "wl" {
		t.Fatalf("working orders in Nexus: %+v", open)
	}
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "wl-c", OrigClOrdID: "wl", Symbol: "BTCUSD", Side: "1", Qty: "0.1", Account: "book1"}); err != nil {
		t.Fatal(err)
	}
	waitExec(t, e.hub, "wl-c", "4")
	waitFor(t, "no working orders", func() bool { return len(br.Orders.OpenOrders()) == 0 })
}
