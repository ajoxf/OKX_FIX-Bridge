package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/console"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

func TestConsoleBackend(t *testing.T) {
	_, ep := newFake(t)
	cfg := testConfig(t)
	store := console.NewMemStore()
	ml := msglog.New(1000)
	br, err := Start(context.Background(), Options{Config: cfg, Secrets: testSecrets, Logger: quiet(), Endpoints: ep, MemoryStore: true,
		NullLog: true, CAAEvery: 100 * time.Millisecond, MsgLog: ml, ConfigPath: "../../configs/bridge.example.json",
		ConfigHook: func(c *config.Config) error {
			return console.ApplyConsoleSettings(store, console.AccountsOverlay{}, c, nil)
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(br.Stop)
	waitLinks(t, br)
	e := &env{br: br, cfg: cfg, hub: startHub(t, cfg)}
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "live BTCUSD", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	be := ConsoleBackend{B: br}

	// Monitor and Message Log see an order end to end.
	xs := send(t, e, hubsim.Order{ClOrdID: "con1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if execTypes(xs) != "0F" {
		t.Fatalf("exec types %s", execTypes(xs))
	}
	r := ml.Find(msglog.Query{Terms: []string{"con1"}})
	kinds := map[string]bool{}
	for _, en := range r.Entries {
		kinds[en.Source+" "+en.Dir+" "+en.Kind] = true
	}
	if !kinds["FIX in D"] || !kinds["FIX out 8"] {
		t.Fatalf("FIX messages not logged: %v", kinds)
	}
	all := ml.Find(msglog.Query{Source: "OKX"})
	okxKinds := map[string]bool{}
	for _, en := range all.Entries {
		okxKinds[en.Dir+" "+en.Kind] = true
		if strings.Contains(en.Text, "fake-secret") || strings.Contains(en.Text, `"sign":"`) && !strings.Contains(en.Text, `"sign":"*****"`) {
			t.Fatalf("secret in the message log: %s", en.Text)
		}
	}
	if !okxKinds["out order"] || !okxKinds["in order"] || !okxKinds["in orders"] {
		t.Fatalf("OKX messages not logged: %v", okxKinds)
	}
	mon, _ := json.Marshal(be.Monitor())
	for _, want := range []string{`"quotes"`, `"BTCUSD"`, `"open_orders"`, `"sessions"`} {
		if !strings.Contains(string(mon), want) {
			t.Fatalf("monitor lacks %s: %s", want, mon)
		}
	}

	// Exchanges and the connection test.
	ex := be.Exchanges()
	if len(ex) != 1 || ex[0].Name != "OKX-UAT" || ex[0].LinksUp == 0 || ex[0].Environment != "demo" {
		t.Fatalf("exchanges %+v", ex)
	}
	rep := be.TestAccount(context.Background(), "okx/uat-demo")
	if !rep.OK || len(rep.Checks) != 8 {
		t.Fatalf("test report %+v", rep)
	}
	rep = be.TestAccount(context.Background(), "okx/none")
	if rep.OK || rep.Checks[0].Name != "vault entry found" || rep.Checks[0].OK {
		t.Fatalf("missing key report %+v", rep)
	}

	// Disable the account: orders on it are refused.
	if _, err := be.SetKill(orders.KillSwitch{Scope: "account", Value: "OKX-UAT", On: true, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	xs = send(t, e, hubsim.Order{ClOrdID: "con2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "8" || !strings.Contains(xs[len(xs)-1].Text, "kill switch account:OKX-UAT") {
		t.Fatalf("disabled account traded: %+v", xs)
	}
	if !be.Exchanges()[0].Disabled {
		t.Fatal("exchange not shown disabled")
	}
	if _, err := be.SetKill(orders.KillSwitch{Scope: "account", Value: "OKX-UAT"}); err != nil {
		t.Fatal(err)
	}

	// A limit stored by the console applies on reload.
	lim := config.ClientLimits{MaxOrderNotional: decimal.RequireFromString("1000")}
	doc, _ := json.Marshal(console.RiskOverlay{Defaults: &lim})
	if _, err := store.PutOverlay(context.Background(), console.OverlayRisk, doc, 0, "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := be.ReloadRisk("console test"); err != nil {
		t.Fatal(err)
	}
	xs = send(t, e, hubsim.Order{ClOrdID: "con3", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if last := xs[len(xs)-1]; last.OrdStatus != "8" || !strings.Contains(last.Text, "exceeds 1000") {
		t.Fatalf("console limit not applied: %+v", last)
	}
}
