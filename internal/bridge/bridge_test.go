package bridge

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// testPGDSN, when set, is served as the db/bridge secret (Postgres projection).
var testPGDSN string

var testSecrets = secrets.EnvStore{Lookup: func(k string) (string, bool) {
	if k == secrets.EnvName("db/bridge") && testPGDSN != "" {
		return testPGDSN, true
	}
	m := map[string]string{
		secrets.EnvName("fix/okx_live_q"):                 "q",
		secrets.EnvName("fix/okx_live_t"):                 "t",
		secrets.EnvName("fix/okx_dropcopy"):               "d",
		secrets.EnvName("fix/fxcubic_q"):                  "fq",
		secrets.EnvName("fix/fxcubic_t"):                  "ft",
		secrets.EnvName("okx/uat-demo") + "_API_KEY":      okxfake.FakeAPIKey,
		secrets.EnvName("okx/uat-demo") + "_SECRET_KEY":   okxfake.FakeSecret,
		secrets.EnvName("okx/uat-demo") + "_PASSPHRASE":   okxfake.FakePassphrase,
		secrets.EnvName("okx/uat-demo-2") + "_API_KEY":    okxfake.FakeAPIKey2,
		secrets.EnvName("okx/uat-demo-2") + "_SECRET_KEY": okxfake.FakeSecret2,
		secrets.EnvName("okx/uat-demo-2") + "_PASSPHRASE": okxfake.FakePassphrase2,
	}
	v, ok := m[k]
	return v, ok
}}

type env struct {
	fake *okxfake.Server
	br   *Bridge
	hub  *hubsim.Client
	cfg  *config.Config
}

func setup(t *testing.T) *env { t.Helper(); return setupWith(t, nil) }

// setupWith starts okx-fake and a bridge; mod may change the config. When
// the node starts active, hub-sim logs on and order links are awaited.
func setupWith(t *testing.T, mod func(*config.Config)) *env {
	t.Helper()
	fake, ep := newFake(t)
	cfg := testConfig(t)
	if mod != nil {
		mod(cfg)
	}
	br := startBridge(t, cfg, ep)
	e := &env{fake: fake, br: br, cfg: cfg}
	waitLinks(t, br)
	if cfg.HA.Role != "active" || cfg.HA.Mode != "static" {
		return e
	}
	e.hub = startHub(t, cfg)
	return e
}

func newFake(t *testing.T) (*okxfake.Server, *okx.Endpoints) {
	t.Helper()
	fake := okxfake.New()
	fake.SetBook("BTC-USDT", []okxfake.Level{{"50000", "1.5"}, {"49999.9", "2"}}, []okxfake.Level{{"50000.1", "0.75"}})
	fake.SetBook("BTC-USDT-SWAP", []okxfake.Level{{"50010", "250"}}, []okxfake.Level{{"50010.5", "3"}})
	srv := httptest.NewServer(fake.Handler())
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	return fake, &okx.Endpoints{REST: srv.URL, WSPublic: wsBase + "/ws/v5/public", WSPrivate: wsBase + "/ws/v5/private", Simulated: true}
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	b, err := os.ReadFile("../../configs/bridge.example.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	cfg.FIX.DataDictionary = "../../spec/ONEZERO44.xml"
	cfg.FIX.StoreDir, cfg.FIX.LogDir = t.TempDir(), t.TempDir()
	for i := range cfg.FIX.Sessions {
		cfg.FIX.Sessions[i].Port = freePort(t)
	}
	cfg.MarketData.StaleAfter.Duration = 400 * time.Millisecond
	cfg.MarketData.Throttle.Duration = 50 * time.Millisecond
	cfg.Orders.LookupWindow.Duration = 1500 * time.Millisecond
	return cfg
}

func startBridge(t *testing.T, cfg *config.Config, ep *okx.Endpoints) *Bridge {
	t.Helper()
	br, err := Start(context.Background(), Options{Config: cfg, Secrets: testSecrets, Logger: quiet(), Endpoints: ep, MemoryStore: true, NullLog: true,
		CAAEvery: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(br.Stop)
	return br
}

func waitLinks(t *testing.T, br *Bridge) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ready := true
		for _, rt := range br.OrderLinksReady() {
			if rt[0] != rt[1] {
				ready = false
			}
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("order links not ready: %v", br.OrderLinksReady())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startHub connects hub-sim's quote, trade and drop copy sessions.
func startHub(t *testing.T, cfg *config.Config) *hubsim.Client {
	t.Helper()
	q, _ := cfg.Session(config.RoleQuote)
	tr, _ := cfg.Session(config.RoleTrade)
	dc, _ := cfg.Session(config.RoleDropCopy)
	hub, err := hubsim.Start(quiet(), 5, "../../spec/ONEZERO44.xml", []hubsim.Session{
		{Name: "quote", SenderCompID: q.TargetCompID, TargetCompID: q.SenderCompID, Host: "127.0.0.1", Port: q.Port, Password: "q"},
		{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: tr.Port, Password: "t"},
		{Name: "dropcopy", SenderCompID: dc.TargetCompID, TargetCompID: dc.SenderCompID, Host: "127.0.0.1", Port: dc.Port, Password: "d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	if err := hub.WaitLogon(10*time.Second, "quote", "trade", "dropcopy"); err != nil {
		t.Fatal(err)
	}
	return hub
}

// waitQuote reads quotes until match returns true or the timeout passes.
func waitQuote(t *testing.T, hub *hubsim.Client, d time.Duration, what string, match func(hubsim.Quote) bool) hubsim.Quote {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case q := <-hub.Quotes:
			if match(q) {
				return q
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestMarketDataEndToEnd(t *testing.T) {
	e := setup(t)
	if err := e.hub.SubscribeMD("quote", "r1", "1", 5, "BTCUSD", "BTCUSD.perp"); err != nil {
		t.Fatal(err)
	}

	spot := waitQuote(t, e.hub, 5*time.Second, "live BTCUSD quote", func(q hubsim.Quote) bool {
		return q.Symbol == "BTCUSD" && len(q.Bids) > 0
	})
	if spot.Bids[0] != (hubsim.Level{Px: "50000.0", Qty: "1.5"}) || spot.Asks[0] != (hubsim.Level{Px: "50000.1", Qty: "0.75"}) || len(spot.Bids) != 2 {
		t.Fatalf("spot quote = %+v", spot)
	}
	perp := waitQuote(t, e.hub, 5*time.Second, "live perp quote", func(q hubsim.Quote) bool {
		return q.Symbol == "BTCUSD.perp" && len(q.Bids) > 0
	})
	// 250 contracts x 0.01 BTC = 2.5 BTC
	if perp.Bids[0].Qty != "2.5" || perp.Asks[0].Qty != "0.03" {
		t.Fatalf("perp sizes not in BTC: %+v", perp)
	}

	// Feed goes silent: the Hub must get an empty book (price pulled).
	e.fake.Pause(true)
	waitQuote(t, e.hub, 3*time.Second, "stale pull", func(q hubsim.Quote) bool {
		return q.Symbol == "BTCUSD" && len(q.Bids) == 0 && len(q.Asks) == 0 && !q.Rejected
	})
	// Data resumes: prices come back.
	e.fake.Pause(false)
	waitQuote(t, e.hub, 3*time.Second, "price restored", func(q hubsim.Quote) bool {
		return q.Symbol == "BTCUSD" && len(q.Bids) > 0
	})

	// Both OKX connections drop: feeds reconnect and resubscribe by themselves.
	e.fake.DropConnections()
	time.Sleep(100 * time.Millisecond)
	drained := time.After(200 * time.Millisecond)
loop:
	for {
		select {
		case <-e.hub.Quotes:
		case <-drained:
			break loop
		}
	}
	e.fake.SetBook("BTC-USDT", []okxfake.Level{{"50100", "1"}}, []okxfake.Level{{"50100.1", "1"}})
	waitQuote(t, e.hub, 5*time.Second, "quote after reconnect", func(q hubsim.Quote) bool {
		return q.Symbol == "BTCUSD" && len(q.Bids) > 0 && q.Bids[0].Px == "50100.0"
	})
}

func TestMarketDataRejects(t *testing.T) {
	e := setup(t)
	if err := e.hub.SubscribeMD("quote", "r2", "1", 5, "NOPE"); err != nil {
		t.Fatal(err)
	}
	q := waitQuote(t, e.hub, 5*time.Second, "reject for unknown symbol", func(q hubsim.Quote) bool { return q.Rejected })
	if q.MDReqID != "r2" || !strings.Contains(q.Text, "unknown symbol") {
		t.Fatalf("reject = %+v", q)
	}
}

func TestUnsubscribeStopsQuotes(t *testing.T) {
	e := setup(t)
	_ = e.hub.SubscribeMD("quote", "r3", "1", 1, "BTCUSD")
	waitQuote(t, e.hub, 5*time.Second, "live quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) == 1 })
	_ = e.hub.SubscribeMD("quote", "r3", "2", 1, "BTCUSD")
	time.Sleep(200 * time.Millisecond)
	for len(e.hub.Quotes) > 0 {
		<-e.hub.Quotes
	}
	e.fake.SetBook("BTC-USDT", []okxfake.Level{{"1", "1"}}, []okxfake.Level{{"2", "1"}})
	select {
	case q := <-e.hub.Quotes:
		t.Fatalf("quote after unsubscribe: %+v", q)
	case <-time.After(500 * time.Millisecond):
	}
}
