package bridge

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/console"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/marketdata"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// The live-test kit as shipped (deploy/livetest/bridge.json: caps, symbols,
// sessions), with FXCubic connected the way it will be: its ONEZERO
// provider on the FXCUBIC_Q / FXCUBIC_T sessions, FIX 4.4, password only,
// 115 override on. Only the secret store, ports and directories differ.
// Data must flow OKX -> Nexus -> FXCubic and back for every order type.
func TestLiveKitFXCubicEndToEnd(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/livetest/bridge.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Secrets = config.SecretsConfig{Provider: "env"}
	cfg.FIX.DataDictionary = "../../spec/ONEZERO44.xml"
	cfg.FIX.StoreDir, cfg.FIX.LogDir = t.TempDir(), t.TempDir()
	cfg.Admin.Listen = "127.0.0.1:0"
	var fq, ft config.FIXSession
	for i := range cfg.FIX.Sessions {
		cfg.FIX.Sessions[i].Port = freePort(t)
		switch cfg.FIX.Sessions[i].TargetCompID {
		case "FXCUBIC_Q":
			fq = cfg.FIX.Sessions[i]
		case "FXCUBIC_T":
			ft = cfg.FIX.Sessions[i]
		}
	}
	if fq.Dialect != config.DialectOneZero || ft.Dialect != config.DialectOneZero {
		t.Fatalf("the kit's FXCubic sessions must be in the oneZero format: %q %q", fq.Dialect, ft.Dialect)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	dsn := os.Getenv("OKXBRIDGE_TEST_PG_DSN") // fills stored without a journal, when set
	started := time.Now().Add(-time.Second)
	sec := secrets.EnvStore{Lookup: func(k string) (string, bool) {
		if k == secrets.EnvName("db/bridge") && dsn != "" {
			return dsn, true
		}
		v, ok := map[string]string{
			secrets.EnvName("fix/okx_live_q"):                "q",
			secrets.EnvName("fix/okx_live_t"):                "t",
			secrets.EnvName("fix/fxcubic_q"):                 "fq-pw",
			secrets.EnvName("fix/fxcubic_t"):                 "ft-pw",
			secrets.EnvName("okx/live-test") + "_API_KEY":    okxfake.FakeAPIKey,
			secrets.EnvName("okx/live-test") + "_SECRET_KEY": okxfake.FakeSecret,
			secrets.EnvName("okx/live-test") + "_PASSPHRASE": okxfake.FakePassphrase,
		}[k]
		return v, ok
	}}

	fake, ep := newFake(t)
	// A USDT-only sub-account, as the guide asks.
	fake.SetCash(okxfake.FakeAPIKey, "BTC", "0")
	fake.SetCash(okxfake.FakeAPIKey, "USDT", "300")
	fake.SetMargin(okxfake.FakeAPIKey, "300", "", "0")
	fake.SetBook("XAU-USDT-SWAP", []okxfake.Level{{"2600.00", "50"}}, []okxfake.Level{{"2600.10", "40"}})

	br, err := Start(t.Context(), Options{Config: cfg, Secrets: sec, Logger: quiet(), Endpoints: ep, MemoryStore: true, NullLog: true,
		CAAEvery: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(br.Stop)
	waitLinks(t, br)

	fxc := func(pw string) *hubsim.Client {
		c, err := hubsim.Start(quiet(), 30, "../../spec/ONEZERO44.xml", []hubsim.Session{
			{Name: "quote", SenderCompID: fq.TargetCompID, TargetCompID: fq.SenderCompID, Host: "127.0.0.1", Port: fq.Port, Password: pw},
			{Name: "trade", SenderCompID: ft.TargetCompID, TargetCompID: ft.SenderCompID, Host: "127.0.0.1", Port: ft.Port, Password: strings.Replace(pw, "fq", "ft", 1)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// 1. Logon: a wrong password is refused, the right one accepted.
	bad := fxc("wrong")
	if bad.WaitLogon(2*time.Second, "quote") == nil {
		t.Fatal("wrong password accepted")
	}
	bad.Stop()
	f := fxc("fq-pw")
	t.Cleanup(f.Stop)
	if err := f.WaitLogon(10*time.Second, "quote", "trade"); err != nil {
		t.Fatal(err)
	}

	// 2. Prices: BTC-USDT and XAU-USDT-SWAP stream from OKX's books, sizes in base
	// units (XAU contracts of 0.01 oz -> oz); an unknown symbol is refused.
	if err := f.SubscribeMD("quote", "md1", "1", 5, "BTC-USDT", "XAU-USDT-SWAP"); err != nil {
		t.Fatal(err)
	}
	btc := waitQuote(t, f, 5*time.Second, "BTC-USDT price", func(q hubsim.Quote) bool { return q.Symbol == "BTC-USDT" && len(q.Bids) > 0 })
	if btc.Bids[0] != (hubsim.Level{Px: "50000.0", Qty: "1.5"}) || btc.Asks[0] != (hubsim.Level{Px: "50000.1", Qty: "0.75"}) {
		t.Fatalf("BTC-USDT: %+v", btc)
	}
	xau := waitQuote(t, f, 5*time.Second, "XAU-USDT-SWAP price", func(q hubsim.Quote) bool { return q.Symbol == "XAU-USDT-SWAP" && len(q.Bids) > 0 })
	if xau.Bids[0] != (hubsim.Level{Px: "2600.00", Qty: "0.5"}) || xau.Asks[0] != (hubsim.Level{Px: "2600.10", Qty: "0.4"}) {
		t.Fatalf("XAU-USDT-SWAP: %+v", xau)
	}
	fake.SetBook("BTC-USDT", []okxfake.Level{{"50001", "1"}}, []okxfake.Level{{"50001.1", "0.5"}})
	waitQuote(t, f, 3*time.Second, "updated BTC-USDT price", func(q hubsim.Quote) bool {
		return q.Symbol == "BTC-USDT" && len(q.Bids) > 0 && q.Bids[0].Px == "50001.0"
	})
	if err := f.SubscribeMD("quote", "md2", "1", 1, "EURUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, f, 3*time.Second, "reject for an unknown symbol", func(q hubsim.Quote) bool { return q.MDReqID == "md2" && q.Rejected })

	const client = "B:12345678" // FXCubic's OnBehalfOfCompID override
	order := func(o hubsim.Order) []hubsim.Exec {
		t.Helper()
		o.OnBehalfOf = client
		if err := f.SendOrder("trade", o); err != nil {
			t.Fatal(err)
		}
		xs := execsUntilFinal(t, f, o.ClOrdID)
		x := xs[len(xs)-1]
		t.Logf("%-10s %s %s %s @%s -> 150=%s 39=%s cum=%s avg=%s 128=%s 58=%q", o.ClOrdID, o.Side, o.Symbol, o.Qty, o.Price,
			x.ExecType, x.OrdStatus, x.CumQty, x.AvgPx, x.DeliverTo, x.Text)
		return xs
	}
	last := func(xs []hubsim.Exec) hubsim.Exec { return xs[len(xs)-1] }
	filled := func(xs []hubsim.Exec, qty string) {
		t.Helper()
		x := last(xs)
		if x.OrdStatus != "2" || x.CumQty != qty || x.LeavesQty != "0" || x.AvgPx == "" || x.ExecID == "" || x.DeliverTo != client {
			t.Fatalf("%s: want a fill of %s for %s, got %+v", x.ClOrdID, qty, client, xs)
		}
	}
	rejected := func(xs []hubsim.Exec, text string) {
		t.Helper()
		x := last(xs)
		if x.OrdStatus != "8" || !strings.Contains(x.Text, text) || x.DeliverTo != client {
			t.Fatalf("%s: want a reject containing %q, got %+v", x.ClOrdID, text, xs)
		}
	}

	// 3. Orders that fill: market buy and sell, IOC and FOK limits.
	filled(order(hubsim.Order{ClOrdID: "m-buy", Symbol: "BTC-USDT", Side: "1", OrdType: "1", TIF: "3", Qty: "0.0001"}), "0.0001")
	filled(order(hubsim.Order{ClOrdID: "m-sell", Symbol: "BTC-USDT", Side: "2", OrdType: "1", TIF: "3", Qty: "0.0001"}), "0.0001")
	filled(order(hubsim.Order{ClOrdID: "ioc", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "50001.1"}), "0.0001")
	filled(order(hubsim.Order{ClOrdID: "fok", Symbol: "BTC-USDT", Side: "2", OrdType: "2", TIF: "4", Qty: "0.0001", Price: "50001"}), "0.0001")

	// 4. An IOC that cannot fill is canceled with OKX's reason.
	xs := order(hubsim.Order{ClOrdID: "ioc-miss", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "49900"})
	if x := last(xs); x.OrdStatus != "4" || x.CumQty != "0" || x.Text == "" {
		t.Fatalf("unfilled IOC: %+v", xs)
	}

	// 5. A resting limit: new, status, amend, cancel.
	if err := f.SendOrder("trade", hubsim.Order{ClOrdID: "rest", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "1", Qty: "0.0001", Price: "49900", OnBehalfOf: client}); err != nil {
		t.Fatal(err)
	}
	waitExec(t, f, "rest", "0")
	if err := f.SendStatus("trade", "rest", "BTC-USDT", "1"); err != nil {
		t.Fatal(err)
	}
	waitExec(t, f, "rest", "I")
	if err := f.SendReplace("trade", hubsim.Replace{ClOrdID: "rest2", OrigClOrdID: "rest", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "1",
		Qty: "0.0002", Price: "49910", OnBehalfOf: client}); err != nil {
		t.Fatal(err)
	}
	if x := waitExec(t, f, "rest2", "5"); x.OrderQty != "0.0002" || x.Price != "49910" {
		t.Fatalf("amend: %+v", x)
	}
	if err := f.SendCancel("trade", hubsim.Cancel{ClOrdID: "rest3", OrigClOrdID: "rest2", Symbol: "BTC-USDT", Side: "1", Qty: "0.0002", OnBehalfOf: client}); err != nil {
		t.Fatal(err)
	}
	waitExec(t, f, "rest3", "4")

	// 5b. The console shows how fast prices and orders went.
	mon := (ConsoleBackend{B: br}).Monitor().(map[string]any)
	tm := mon["order_timings"].([]orders.OrderTiming)
	byID := map[string]orders.OrderTiming{}
	for _, x := range tm {
		byID[x.ClOrdID] = x
	}
	if x := byID["m-buy"]; x.Status != "filled" || x.ToOKXMs <= 0 || x.AckMs <= 0 || x.TotalMs < x.AckMs {
		t.Fatalf("order timing: %+v (all: %+v)", x, tm)
	}
	if x := byID["rest"]; x.Status != "cancelled" {
		t.Fatalf("resting order timing: %+v", x)
	}
	// Every fill: maker or taker and OKX's fee, from the orders channel.
	fv := mon["fills"].([]orders.FillView)
	fb := map[string]orders.FillView{}
	for _, x := range fv {
		fb[x.ClOrdID] = x
	}
	if x := fb["m-buy"]; x.Liquidity != "taker" || x.FeeCcy != "BTC" || !strings.HasPrefix(x.Fee, "-") || x.TradeID == "" {
		t.Fatalf("market buy fill: %+v", x)
	}
	if x := fb["m-sell"]; x.Liquidity != "taker" || x.FeeCcy != "USDT" || !strings.HasPrefix(x.Fee, "-") {
		t.Fatalf("market sell fill: %+v", x)
	}
	if tot := mon["fill_totals"].(orders.FillTotals); tot.Taker < 4 || tot.Fees["BTC"] == "" || tot.Fees["USDT"] == "" {
		t.Fatalf("fill totals: %+v", tot)
	}
	if dsn != "" {
		var h console.FillHistory
		deadline := time.Now().Add(5 * time.Second)
		for {
			h, err = (ConsoleBackend{B: br}).FillHistory(t.Context(), console.FillQuery{From: started.Add(-24 * time.Hour), To: time.Now().Add(time.Hour), Symbol: "BTC-USDT"})
			n := 0
			for _, r := range h.Rows {
				if r.ClOrdID == "m-buy" && !r.Time.Before(started) && r.Liquidity == "taker" && r.FeeCcy == "BTC" && r.Client == client &&
					decimal.RequireFromString(r.Qty).GreaterThan(decimal.RequireFromString("0.0001")) { // OKX's quantity: the client's plus the fee cover (DEVIATIONS #50)
					n++
				}
			}
			if err == nil && h.Source == "database" && n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fills in the database: %v %+v", err, h)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	var mdq *marketdata.Quote
	for _, q := range mon["quotes"].([]marketdata.Quote) {
		if q.Symbol == "BTC-USDT" {
			mdq = &q
		}
	}
	if mdq == nil || mdq.NexusToFIXMs < 0 || mdq.NexusToFIXMs >= 100 || mdq.LastSent.IsZero() {
		t.Fatalf("price timing: %+v", mdq)
	}
	syms := (ConsoleBackend{B: br}).Symbols()
	seenSym := map[string]bool{}
	for _, sy := range syms {
		seenSym[sy.Config.HubSymbol] = sy.OKX != nil && sy.Config.HubSymbol == sy.Config.InstID
	}
	if !seenSym["BTC-USDT"] || !seenSym["XAU-USDT-SWAP"] || !seenSym["BTC-USDT-SWAP"] {
		t.Fatalf("every OKX market is offered under its OKX name: %+v", syms)
	}

	// 6. The live-test caps and kit settings reject, with the reason.
	rejected(order(hubsim.Order{ClOrdID: "big", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.002", Price: "50001.1"}), "exceeds")
	rejected(order(hubsim.Order{ClOrdID: "far", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "55000"}), "collar") // a buy 10% above the mid: marketable, outside the collar
	rejected(order(hubsim.Order{ClOrdID: "gold", Symbol: "XAU-USDT-SWAP", Side: "1", OrdType: "2", TIF: "3", Qty: "0.01", Price: "2600.10"}), "trading disabled for XAU-USDT-SWAP")
	rejected(order(hubsim.Order{ClOrdID: "m-buy", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "50001.1"}), "duplicate ClOrdID")

	// 6b. The Orders tab: every order with its final state and reason
	// (database when there is one, else this node's memory).
	want := map[string]string{"m-buy": "filled", "ioc-miss": "cancelled", "big": "rejected", "gold": "rejected", "rest3": "", "rest2": "cancelled", "rest": "replaced"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := (ConsoleBackend{B: br}).OrderHistory(t.Context(), console.OrderQuery{From: started.Add(-48 * time.Hour), To: time.Now().Add(time.Hour)})
		got := map[string]orders.OrderRow{}
		dups := 0
		for _, o := range h.Rows {
			if o.Last.Before(started) {
				continue
			}
			if strings.Contains(o.Key, "|dup") {
				dups++
				continue
			}
			got[o.ClOrdID] = o
		}
		ok := err == nil && dups >= 1 && (dsn == "" || h.Source == "database")
		for id, st := range want {
			if st != "" && got[id].Status != st {
				ok = false
			}
		}
		if ok && strings.Contains(got["gold"].Text, "trading disabled") && got["m-buy"].Filled == "0.0001" && got["m-buy"].Client == client {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orders: %v %+v", err, got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 7. A kill switch stops FXCubic's orders at once; prices keep flowing.
	if _, err := (ConsoleBackend{B: br}).SetKill(orders.KillSwitch{Scope: "symbol", Value: "BTC-USDT", On: true, Reason: "test", By: "test"}); err != nil {
		t.Fatal(err)
	}
	rejected(order(hubsim.Order{ClOrdID: "killed", Symbol: "BTC-USDT", Side: "1", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "50001.1"}), "kill switch")
	fake.SetBook("BTC-USDT", []okxfake.Level{{"50002", "1"}}, []okxfake.Level{{"50002.1", "0.5"}})
	waitQuote(t, f, 3*time.Second, "prices during a kill switch", func(q hubsim.Quote) bool {
		return q.Symbol == "BTC-USDT" && len(q.Bids) > 0 && q.Bids[0].Px == "50002.0"
	})
	if _, err := (ConsoleBackend{B: br}).SetKill(orders.KillSwitch{Scope: "symbol", Value: "BTC-USDT", On: false, By: "test"}); err != nil {
		t.Fatal(err)
	}
	filled(order(hubsim.Order{ClOrdID: "after-kill", Symbol: "BTC-USDT", Side: "2", OrdType: "2", TIF: "3", Qty: "0.0001", Price: "50002"}), "0.0001")

	// 8. FXCubic disconnects and reconnects: logon works again and prices
	// resume after it subscribes again.
	f.Stop()
	f2 := fxc("fq-pw")
	t.Cleanup(f2.Stop)
	if err := f2.WaitLogon(10*time.Second, "quote", "trade"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if err := f2.SubscribeMD("quote", "md3", "1", 5, "BTC-USDT"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, f2, 5*time.Second, "prices after reconnect", func(q hubsim.Quote) bool { return q.Symbol == "BTC-USDT" && len(q.Bids) > 0 })
}

// waitExec waits for a report with ExecType et for clOrdID.
func waitExec(t *testing.T, h *hubsim.Client, clOrdID, et string) hubsim.Exec {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case x := <-h.Execs:
			if x.ClOrdID == clOrdID && x.ExecType == et {
				return x
			}
			if x.ClOrdID == clOrdID && x.ExecType == "8" {
				t.Fatalf("%s rejected: %+v", clOrdID, x)
			}
		case <-deadline:
			t.Fatalf("no ExecType %s for %s", et, clOrdID)
		}
	}
}
