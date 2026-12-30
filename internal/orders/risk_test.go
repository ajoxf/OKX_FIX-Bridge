package orders

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

func lastText(f *fixture) string { return f.rep.last().Text }

// sends reports whether submitting n reached OKX.
func (f *fixture) sends(n NewOrder) bool {
	before := len(f.gw.sent)
	f.submit(n)
	return len(f.gw.sent) == before+1
}

func TestRouteByClientAndSymbol(t *testing.T) {
	f := newFixture(t)
	gwB := &gw{}
	f.r.d.Gateways["B"] = gwB
	f.r.risk.cfg.Routes = []config.Route{{OnBehalfOf: "B:9", Symbol: "BTCUSD", Account: "B"}, {OnBehalfOf: "B:8", Account: "B"}}
	o := ioc("c1", "BTCUSD", "buy", "0.1", "50000")
	o.OnBehalfOf = "B:9"
	f.submit(o)
	o = ioc("c2", "BTCUSD", "buy", "0.1", "50000") // client B:123: default account
	f.submit(o)
	o = ioc("c3", "BTCUSD.perp", "buy", "0.1", "50000")
	o.OnBehalfOf = "B:8"
	f.submit(o)
	if len(gwB.sent) != 2 || len(f.gw.sent) != 1 {
		t.Fatalf("account B got %d, A got %d", len(gwB.sent), len(f.gw.sent))
	}
	refs := map[string]string{}
	for id, o := range f.r.byOKX {
		refs[o.in.ClOrdID] = o.account
		_ = id
	}
	if refs["c1"] != "B" || refs["c2"] != "A" || refs["c3"] != "B" {
		t.Fatalf("accounts = %v", refs)
	}
}

func TestKillSwitches(t *testing.T) {
	f := newFixture(t)
	j := &memJournal{}
	f.r.d.Journal = j
	id := f.restingOrder(t) // o1 BTCUSD client B:1
	f.submit(gtc("o2", "0.1", "49980"))
	f.ack("501")

	f.r.setKill(KillSwitch{Scope: "client", Value: "B:1", On: true, Reason: "client dispute", By: "risk-desk"})
	if len(f.gw.cancels) != 2 {
		t.Fatalf("cancels = %+v", f.gw.cancels)
	}
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "canceled", CancelSource: "1"})
	if l := f.rep.last(); l.ExecType != ExecCanceled || !strings.Contains(l.Text, "kill switch client:B:1: client dispute") {
		t.Fatalf("cancel = %+v", l)
	}
	f.submit(gtc("o3", "0.1", "49980"))
	if !strings.Contains(lastText(f), "kill switch client:B:1 is on (client dispute)") {
		t.Fatalf("new order = %+v", f.rep.last())
	}
	// Other clients still trade; a symbol switch stops them too.
	if !f.sends(ioc("x1", "BTCUSD", "buy", "0.1", "50000")) {
		t.Fatalf("other client blocked: %+v", f.rep.last())
	}
	f.r.setKill(KillSwitch{Scope: "symbol", Value: "BTCUSD", On: true})
	f.submit(ioc("x2", "BTCUSD", "buy", "0.1", "50000"))
	if !strings.Contains(lastText(f), "kill switch symbol:BTCUSD is on") {
		t.Fatalf("symbol switch = %+v", f.rep.last())
	}
	if !f.sends(ioc("x3", "BTCUSD.perp", "buy", "0.1", "50000")) {
		t.Fatalf("other symbol blocked: %+v", f.rep.last())
	}
	f.r.setKill(KillSwitch{Scope: "symbol", Value: "BTCUSD"}) // off
	if !f.sends(ioc("x4", "BTCUSD", "buy", "0.1", "50000")) {
		t.Fatalf("after switch off: %+v", f.rep.last())
	}

	// Kill switches survive a failover (journal replay).
	_, _ = j.Append(jKill, KillSwitch{Scope: "global", On: true, Reason: "drill"})
	b, _ := replayInto(t, j.recs)
	if ks := b.r.KillSwitches(); len(ks) != 2 {
		t.Fatalf("after replay: %+v", ks)
	}
}

func TestAccountKillSwitch(t *testing.T) {
	f := newFixture(t)
	gwB := &gw{}
	f.r.d.Gateways["B"] = gwB
	f.r.risk.cfg.Routes = []config.Route{{Symbol: "BTCUSD.perp", Account: "B"}}
	if _, err := f.r.SetKillSwitch(KillSwitch{Scope: "account", Value: "nope", On: true}); err == nil {
		t.Fatal("unknown account accepted")
	}
	f.submit(gtc("a1", "0.1", "49980")) // BTCUSD -> account A, resting
	f.ack("501")
	f.r.setKill(KillSwitch{Scope: "account", Value: "A", On: true, Reason: "exchange disabled"})
	if len(f.gw.cancels) != 1 {
		t.Fatalf("cancels = %+v", f.gw.cancels)
	}
	f.submit(ioc("a2", "BTCUSD", "buy", "0.1", "50000"))
	if !strings.Contains(lastText(f), "kill switch account:A is on (exchange disabled)") {
		t.Fatalf("account A open: %+v", f.rep.last())
	}
	f.submit(ioc("b1", "BTCUSD.perp", "buy", "0.1", "50000"))
	if len(gwB.sent) != 1 {
		t.Fatalf("account B blocked: %+v", f.rep.last())
	}
}

func TestClientLimits(t *testing.T) {
	f := newFixture(t)
	f.r.risk.cfg.Defaults = config.ClientLimits{MaxOrderNotional: d("30000"), NotionalPerMinute: d("100000"), OrdersPerSecond: 4}
	f.submit(ioc("n1", "BTCUSD", "buy", "1", "50000")) // 50,000 > 30,000
	if !strings.Contains(lastText(f), "client limit: order notional 50000.00 exceeds 30000") {
		t.Fatalf("got %+v", f.rep.last())
	}
	for i := 0; i < 2; i++ {
		f.submit(ioc(fmt.Sprintf("m%d", i), "BTCUSD", "buy", "0.5", "50000")) // 25,000 each
	}
	*f.now = f.now.Add(time.Second)
	for i := 2; i < 5; i++ {
		f.submit(ioc(fmt.Sprintf("m%d", i), "BTCUSD", "buy", "0.5", "50000"))
	}
	if len(f.gw.sent) != 4 || !strings.Contains(lastText(f), "notional per minute would be 125000.00") {
		t.Fatalf("sent %d, last %+v", len(f.gw.sent), f.rep.last())
	}
	*f.now = f.now.Add(61 * time.Second)
	for i := 0; i < 6; i++ {
		f.submit(ioc(fmt.Sprintf("r%d", i), "BTCUSD", "buy", "0.01", "50000"))
	}
	if !strings.Contains(lastText(f), "more than 4 orders per second") {
		t.Fatalf("rate: %+v", f.rep.last())
	}
	// Per-client override.
	f.r.risk.cfg.Clients = map[string]config.ClientLimits{"B:7": {MaxOrderNotional: d("100000")}}
	o := ioc("big", "BTCUSD", "buy", "1", "50000")
	o.OnBehalfOf = "B:7"
	if !f.sends(o) {
		t.Fatalf("override ignored: %+v", f.rep.last())
	}
}

func snapshot(f *fixture, btc, perpContracts, freeMargin string) {
	f.r.risk.snaps["A"] = AccountSnapshot{Account: "A", Time: *f.now, FreeMargin: d(freeMargin),
		Cash: map[string]decimal.Decimal{"BTC": d(btc)}, Contracts: map[string]decimal.Decimal{"BTC-USDT-SWAP": d(perpContracts)}}
}

func TestNetPositionAndMargin(t *testing.T) {
	f := newFixture(t)
	f.r.d.RequireAccountState = true
	f.submit(gtc("u1", "0.1", "49990"))
	if !strings.Contains(lastText(f), "position and margin unknown") {
		t.Fatalf("without account state: %+v", f.rep.last())
	}
	f.r.risk.cfg.Instruments = map[string]InstLimits{
		"BTCUSD":      {Trading: true, MaxOrderQty: d("5"), MaxNetPosition: d("2"), PriceCollarPct: d("1")},
		"BTCUSD.perp": {Trading: true, MaxOrderQty: d("5"), MaxNetPosition: d("0.5"), PriceCollarPct: d("1")},
	}
	f.r.risk.cfg.Floors = map[string]decimal.Decimal{"A": d("1000")}
	snapshot(f, "1.5", "-30", "5000") // perp: -30 contracts x 0.01 = -0.3 BTC
	*f.now = f.now.Add(time.Millisecond)

	f.submit(gtc("p1", "0.4", "49990")) // 1.5 + 0.4 = 1.9 <= 2
	f.ack("600")
	f.submit(gtc("p2", "0.2", "49990")) // 1.5 + 0.4 working + 0.2 = 2.1 > 2
	if !strings.Contains(lastText(f), "net position limit: BTCUSD long could reach 2.1 on A (limit 2)") {
		t.Fatalf("p2: %+v", f.rep.last())
	}
	f.submit(ioc("s1", "BTCUSD.perp", "sell", "0.3", "50000")) // -0.3 - 0.3 = -0.6 < -0.5
	if !strings.Contains(lastText(f), "short could reach -0.6") {
		t.Fatalf("s1: %+v", f.rep.last())
	}
	if !f.sends(ioc("b1", "BTCUSD.perp", "buy", "0.3", "50000")) { // reduces the short
		t.Fatalf("b1: %+v", f.rep.last())
	}
	// A fill after the snapshot moves the position: p1 fills 0.4 -> 1.9.
	id := f.gw.sent[0].ClOrdID
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "600", State: "filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", TradeID: "z1"})
	if pv := f.r.position("A", f.r.byOKX[id].ent); !pv.Position.Equal(d("1.9")) || !pv.WorkingBuy.IsZero() {
		t.Fatalf("position = %+v", pv)
	}
	f.submit(gtc("p3", "0.2", "49990"))
	if !strings.Contains(lastText(f), "could reach 2.1") {
		t.Fatalf("p3: %+v", f.rep.last())
	}
	// Free margin below the floor stops new orders on the account.
	snapshot(f, "1.5", "0", "900")
	f.submit(ioc("m1", "BTCUSD.perp", "buy", "0.1", "50000"))
	if !strings.Contains(lastText(f), "free margin 900.00 is below the floor 1000") {
		t.Fatalf("floor: %+v", f.rep.last())
	}
	// Stale account data fails closed.
	*f.now = f.now.Add(2 * time.Minute)
	f.submit(ioc("m2", "BTCUSD.perp", "buy", "0.1", "50000"))
	if !strings.Contains(lastText(f), "unknown or stale") {
		t.Fatalf("stale: %+v", f.rep.last())
	}
}

func TestHotReloadInstrumentLimits(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.r.Run(ctx)
	f.r.SetRisk(RiskConfig{Instruments: map[string]InstLimits{"BTCUSD": {Trading: false, MaxOrderQty: d("5"), MaxNetPosition: d("20"), PriceCollarPct: d("1")}}})
	done := make(chan struct{})
	f.r.do(func() {
		f.r.onNew(NewOrder{Session: "S", ClOrdID: "h1", Symbol: "BTCUSD", Side: SideBuy, OrdType: '2', TIF: '3', Qty: d("0.1"), Price: d("50000")})
		close(done)
	})
	<-done
	var text string
	f.r.do(func() { text = f.rep.last().Text })
	if !strings.Contains(text, "trading disabled") {
		t.Fatalf("got %q", text)
	}
}

func TestPositionsShowOKXFiguresAndDust(t *testing.T) {
	f := newFixture(t)
	f.r.risk.snaps["A"] = AccountSnapshot{Account: "A", Time: *f.now, FreeMargin: d("1000"),
		Cash:      map[string]decimal.Decimal{"BTC": d("0.5"), "ETH": d("0.00001")},
		Contracts: map[string]decimal.Decimal{"BTC-USDT-SWAP": d("-20")},
		SpotAvgPx: map[string]decimal.Decimal{"BTC": d("48631.2")}, SpotUpl: map[string]decimal.Decimal{"BTC": d("12.5")},
		PosAvgPx: map[string]decimal.Decimal{"BTC-USDT-SWAP": d("48650.1")}, PosUpl: map[string]decimal.Decimal{"BTC-USDT-SWAP": d("-3.1")}}
	got := map[string]PositionView{}
	for _, e := range f.r.d.Instruments.All() {
		got[e.Config.HubSymbol] = f.r.position("A", e)
	}
	if p := got["BTCUSD"]; p.Type != "Spot" || !p.Position.Equal(d("0.5")) || !p.AvgPx.Equal(d("48631.2")) || !p.UPL.Equal(d("12.5")) || p.Dust {
		t.Fatalf("spot %+v", p)
	}
	if p := got["BTCUSD.perp"]; p.Type != "Perp" || !p.Position.Equal(d("-0.2")) || !p.AvgPx.Equal(d("48650.1")) || !p.UPL.Equal(d("-3.1")) {
		t.Fatalf("perp %+v", p)
	}
	if p := got["ETHUSD"]; !p.Dust {
		t.Fatalf("eth below the minimum not dust: %+v", p)
	}
}

// Only what is open is listed: a spot coin once, no flat or dust rows.
func TestPositionsListOnlyOpen(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.r.Run(ctx)
	f.r.do(func() {
		f.r.risk.snaps["A"] = AccountSnapshot{Account: "A", Time: *f.now, FreeMargin: d("1000"),
			Cash:      map[string]decimal.Decimal{"BTC": d("0.5"), "ETH": d("0.00001"), "USDT": d("52.29")},
			Contracts: map[string]decimal.Decimal{"BTC-USDT-SWAP": d("0")},
			SpotAvgPx: map[string]decimal.Decimal{"BTC": d("48548.415429002554")}}
	})
	got := f.r.Positions()
	if len(got) != 1 || got[0].Symbol != "BTCUSD" || !got[0].Position.Equal(d("0.5")) || got[0].AvgPx.String() != "48548.4" {
		t.Fatalf("positions = %+v", got)
	}
	// Flat everywhere: nothing listed.
	f.r.do(func() { f.r.risk.snaps["A"].Cash["BTC"] = d("0") })
	if got := f.r.Positions(); len(got) != 0 {
		t.Fatalf("flat account lists %+v", got)
	}
}
