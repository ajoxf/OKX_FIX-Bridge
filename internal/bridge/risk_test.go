package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// twoAccounts adds a second OKX sub-account and routes client B:42 to it.
func twoAccounts(c *config.Config) {
	a := c.Accounts[0]
	a.Name, a.VaultRef = "OKX-UAT-2", "okx/uat-demo-2"
	c.Accounts = append(c.Accounts, a)
	c.Routes = []config.Route{{OnBehalfOf: "B:42", Account: "OKX-UAT-2"}}
}

func shardEnv(t *testing.T) *env {
	t.Helper()
	e := setupWith(t, twoAccounts)
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5e9, "quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	return e
}

func TestShardingByClient(t *testing.T) {
	e := shardEnv(t)
	send(t, e, hubsim.Order{ClOrdID: "a1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1", OnBehalfOf: "B:42"})
	send(t, e, hubsim.Order{ClOrdID: "a2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.2", Price: "50000.1", OnBehalfOf: "B:7"})
	got := map[string]int{}
	for _, id := range e.fake.Orders() {
		got[e.fake.OrderAccount(id)]++
	}
	if got[okxfake.FakeAPIKey2] != 1 || got[okxfake.FakeAPIKey] != 1 {
		t.Fatalf("orders per sub-account = %v", got)
	}
	// Each sub-account has its own Cancel All After.
	waitFor(t, "CAA on both accounts", func() bool {
		_, a := e.fake.CancelAllAfterFor(okxfake.FakeAPIKey)
		_, b := e.fake.CancelAllAfterFor(okxfake.FakeAPIKey2)
		return a && b
	})
	// Positions are reported per account and in total.
	for _, a := range e.cfg.Accounts {
		if err := e.br.PollAccount(t.Context(), a.Name); err != nil {
			t.Fatal(err)
		}
	}
	rep := e.br.Positions()
	// 10 + 0.1 and 10 + 0.2, plus the fee cover OKX keeps on spot buys.
	if agg := rep.BySymbol["BTCUSD"]; agg.LessThan(decimal.RequireFromString("20.3")) || agg.GreaterThan(decimal.RequireFromString("20.31")) {
		t.Fatalf("aggregate = %v, by account %+v", rep.BySymbol, rep.ByAccount)
	}
}

func TestKillSwitchEndToEnd(t *testing.T) {
	e := tradeEnv(t)
	restingBuy(t, e, "o1", "0.5", "49990")
	n, err := e.br.Orders.SetKillSwitch(orders.KillSwitch{Scope: "symbol", Value: "BTCUSD", On: true, Reason: "drill", By: "test"})
	if err != nil || n != 1 {
		t.Fatalf("kill switch: %d, %v", n, err)
	}
	c := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "4" })
	if !strings.Contains(c.Text, "kill switch symbol:BTCUSD: drill") {
		t.Fatalf("cancel = %+v", c)
	}
	xs := send(t, e, hubsim.Order{ClOrdID: "k1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[0].OrdStatus != "8" || !strings.Contains(xs[0].Text, "kill switch symbol:BTCUSD is on") {
		t.Fatalf("order under kill switch = %+v", xs)
	}
	if _, err := e.br.Orders.SetKillSwitch(orders.KillSwitch{Scope: "symbol", Value: "BTCUSD"}); err != nil {
		t.Fatal(err)
	}
	xs = send(t, e, hubsim.Order{ClOrdID: "k2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("after kill switch off = %+v", xs)
	}
}

func TestFreeMarginFloor(t *testing.T) {
	e := tradeEnv(t)
	e.fake.SetMargin(okxfake.FakeAPIKey, "5000", "800", "100") // free = 700 < floor 1000
	if err := e.br.PollAccount(t.Context(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	xs := send(t, e, hubsim.Order{ClOrdID: "f1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if !strings.Contains(xs[0].Text, "free margin 700.00 is below the floor 1000") {
		t.Fatalf("got %+v", xs)
	}
}

func TestRiskReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.json")
	e := setup(t)
	b, _ := os.ReadFile("../../configs/bridge.example.json")
	edited := strings.Replace(string(b), `"orders_per_second": 50`, `"orders_per_second": 1`, 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	e.br.cfgPath = path
	if err := e.br.ReloadRisk("test"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5e9, "quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	send(t, e, hubsim.Order{ClOrdID: "r1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.01", Price: "50000.1", OnBehalfOf: "B:5"})
	xs := send(t, e, hubsim.Order{ClOrdID: "r2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.01", Price: "50000.1", OnBehalfOf: "B:5"})
	if !strings.Contains(xs[0].Text, "more than 1 orders per second") {
		t.Fatalf("after reload = %+v", xs)
	}
	// A structural change is refused.
	if err := os.WriteFile(path, []byte(strings.Replace(edited, `"vault_ref": "okx/uat-demo"`, `"vault_ref": "okx/other"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.br.ReloadRisk("test"); err == nil || !strings.Contains(err.Error(), "restart needed") {
		t.Fatalf("structural reload: %v", err)
	}
}
