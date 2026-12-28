package bridge

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// FXCubic dialect, end to end: the FXCubic FIX API conformance test
// (docs/FXCUBIC.md) run against Nexus, with okx-fake as OKX and hub-sim
// playing FXCubic (FIX 4.3, Username + Password, reset on Logon). The
// oneZero sessions stay up beside it (both dialects on one bridge).

const fxcLink = "1234-0-VIP_Group"

// tcpProxy forwards a local port to target; Cut drops every connection
// abruptly (no Logout), Block refuses new ones (a network outage).
type tcpProxy struct {
	ln      net.Listener
	target  string
	mu      sync.Mutex
	conns   []net.Conn
	blocked bool
}

func newProxy(t *testing.T, target string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &tcpProxy{ln: ln, target: target}
	t.Cleanup(func() { ln.Close(); p.Cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			blocked := p.blocked
			p.mu.Unlock()
			if blocked {
				c.Close()
				continue
			}
			u, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, u)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(u, c); u.Close() }()
			go func() { _, _ = io.Copy(c, u); c.Close() }()
		}
	}()
	return p
}

func (p *tcpProxy) port() int { return p.ln.Addr().(*net.TCPAddr).Port }

func (p *tcpProxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *tcpProxy) Block(b bool) { p.mu.Lock(); p.blocked = b; p.mu.Unlock() }

type fxcEnv struct {
	*env
	fxc            *hubsim.Client
	qProxy, tProxy *tcpProxy
}

// fxcubicConfig adds the FXCubic sessions and the gold perpetual.
func fxcubicConfig(t *testing.T, mod func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) {
		c.FIX.FXCubic.DataDictionary = "../../spec/FXCUBIC43.xml"
		c.FIX.Sessions = append(c.FIX.Sessions,
			config.FIXSession{Role: config.RoleQuote, Dialect: config.DialectFXCubic, SenderCompID: "NEXUS_Q", TargetCompID: "FXCUBIC_Q",
				Port: freePort(t), PasswordRef: "fix/fxcubic_q", Username: "fxcubic"},
			config.FIXSession{Role: config.RoleTrade, Dialect: config.DialectFXCubic, SenderCompID: "NEXUS_T", TargetCompID: "FXCUBIC_T",
				Port: freePort(t), PasswordRef: "fix/fxcubic_t", Username: "fxcubic"})
		c.Instruments = append(c.Instruments, config.Instrument{
			HubSymbol: "XAUUSD", InstID: "XAU-USDT-SWAP", InstType: "SWAP", TdMode: "cross", Account: "OKX-UAT",
			LotMultiplier: decimal.NewFromInt(1), PriceCollarPct: decimal.RequireFromString("1.0"),
			MaxOrderQty: decimal.NewFromInt(500), MaxNetPosition: decimal.NewFromInt(5000), MarketData: true, Trading: true,
		})
		if mod != nil {
			mod(c)
		}
	}
}

func setupFXCubic(t *testing.T, mod func(*config.Config)) *fxcEnv {
	t.Helper()
	e := setupWith(t, fxcubicConfig(t, mod))
	e.fake.SetBook("XAU-USDT-SWAP",
		[]okxfake.Level{{"2600.00", "5000"}, {"2599.90", "5000"}},
		[]okxfake.Level{{"2600.10", "2000"}, {"2600.20", "8000"}})
	var q, tr config.FIXSession
	for _, s := range e.cfg.FIX.Sessions {
		if s.Dialect == config.DialectFXCubic {
			if s.Role == config.RoleQuote {
				q = s
			} else {
				tr = s
			}
		}
	}
	f := &fxcEnv{env: e,
		qProxy: newProxy(t, "127.0.0.1:"+itoa(q.Port)), tProxy: newProxy(t, "127.0.0.1:"+itoa(tr.Port))}
	hub, err := hubsim.Start(quiet(), 2, "", []hubsim.Session{
		{Name: "price", SenderCompID: q.TargetCompID, TargetCompID: q.SenderCompID, Host: "127.0.0.1", Port: f.qProxy.port(),
			Password: "fq", Username: "fxcubic", BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"},
		{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: f.tProxy.port(),
			Password: "ft", Username: "fxcubic", BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	if err := hub.WaitLogon(10*time.Second, "price", "trade"); err != nil {
		t.Fatal(err)
	}
	f.fxc = hub
	return f
}

func itoa(n int) string { return decimal.NewFromInt(int64(n)).String() }

func (f *fxcEnv) subscribe(t *testing.T, id string, syms ...string) {
	t.Helper()
	for _, s := range syms {
		if err := f.fxc.SubscribeMD("price", id+s, "1", 5, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range syms {
		sym := s
		waitQuote(t, f.fxc, 5*time.Second, "live "+sym, func(q hubsim.Quote) bool { return q.Symbol == sym && len(q.Bids) > 0 })
	}
}

// order sends a NewOrderSingle the way FXCubic does and returns the final
// report (39=2 or 8), failing on any intermediate partial status.
func (f *fxcEnv) order(t *testing.T, o hubsim.Order) hubsim.Exec {
	t.Helper()
	if o.TIF == "" {
		o.TIF = "3"
	}
	if o.LinkID == "" {
		o.LinkID = fxcLink
	}
	if err := f.fxc.SendOrder("trade", o); err != nil {
		t.Fatal(err)
	}
	return f.final(t, o.ClOrdID)
}

func (f *fxcEnv) final(t *testing.T, clOrdID string) hubsim.Exec {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case x := <-f.fxc.Execs:
			if x.ClOrdID != clOrdID {
				continue
			}
			switch x.OrdStatus {
			case "2", "8":
				return x
			case "0", "A":
			default:
				t.Fatalf("%s: status %s is not in the FXCubic API: %+v", clOrdID, x.OrdStatus, x)
			}
		case <-deadline:
			t.Fatalf("no final report for %s", clOrdID)
		}
	}
}

func mustFill(t *testing.T, x hubsim.Exec, qty string) {
	t.Helper()
	if x.ExecType != "2" || x.OrdStatus != "2" || x.CumQty != qty || x.LastQty != qty || x.LeavesQty != "0" ||
		x.SecondaryClOrdID == "" || x.ExecID == "" || x.OrderID == "" || x.LastPx == "" {
		t.Fatalf("%s: want a full fill of %s, got %+v", x.ClOrdID, qty, x)
	}
}

func mustReject(t *testing.T, x hubsim.Exec, text string) {
	t.Helper()
	if x.ExecType != "8" || x.OrdStatus != "8" || x.CumQty != "0" || !strings.Contains(x.Text, text) {
		t.Fatalf("%s: want a reject containing %q, got %+v", x.ClOrdID, text, x)
	}
}

// Conformance tests 1-3 (logon, market data, fills, rejects, tag 583).
func TestFXCubicConformance(t *testing.T) {
	f := setupFXCubic(t, nil)

	// Test 2: continuous market data (gold and BTC stand in for EURUSD and
	// GBPUSD, which OKX does not list).
	f.subscribe(t, "md", "XAUUSD", "BTCUSD")
	seen := map[string]int{}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && (seen["XAUUSD"] < 3 || seen["BTCUSD"] < 3); {
		f.fake.SetBook("XAU-USDT-SWAP", []okxfake.Level{{"2600.00", itoa(5000 + seen["XAUUSD"])}}, []okxfake.Level{{"2600.10", "2000"}, {"2600.20", "8000"}})
		f.fake.SetBook("BTC-USDT", []okxfake.Level{{"50000", itoa(1 + seen["BTCUSD"])}}, []okxfake.Level{{"50000.1", "0.75"}})
		select {
		case q := <-f.fxc.Quotes:
			if len(q.Bids) > 0 {
				seen[q.Symbol]++
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	if seen["XAUUSD"] < 3 || seen["BTCUSD"] < 3 {
		t.Fatalf("market data not continuous: %v", seen)
	}
	waitQuote(t, f.fxc, 3*time.Second, "gold in ounces", func(q hubsim.Quote) bool {
		return q.Symbol == "XAUUSD" && len(q.Asks) == 2 && q.Asks[0].Qty == "20" && q.Asks[1].Qty == "80"
	})

	// Test 3.1: fills (market orders carry their worst price, tag 44).
	// Test 3.3: tag 583 comes back as 526.
	c1 := f.order(t, hubsim.Order{ClOrdID: "c1", Symbol: "XAUUSD", Side: "1", OrdType: "1", Qty: "3", Price: "2601"})
	mustFill(t, c1, "3")
	if c1.SecondaryClOrdID != fxcLink {
		t.Fatalf("583 not echoed in 526: %q", c1.SecondaryClOrdID)
	}
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "c2", Symbol: "XAUUSD", Side: "2", OrdType: "1", Qty: "7", Price: "2599"}), "7")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "c3", Symbol: "XAUUSD", Side: "1", OrdType: "1", Qty: "11", Price: "2601"}), "11")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "c4", Symbol: "XAUUSD", Side: "2", OrdType: "2", Qty: "1", Price: "2599.95"}), "1")

	// One order sweeping two OKX levels is still one complete fill.
	f.fake.SetBook("XAU-USDT-SWAP", []okxfake.Level{{"2600.00", "5000"}}, []okxfake.Level{{"2600.10", "2000"}, {"2600.20", "8000"}})
	x := f.order(t, hubsim.Order{ClOrdID: "c5", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "30", Price: "2600.20"})
	mustFill(t, x, "30")
	if x.AvgPx != x.LastPx || !strings.HasPrefix(x.AvgPx, "2600.1") {
		t.Fatalf("sweep: LastPx %s AvgPx %s, want the average of both levels", x.LastPx, x.AvgPx)
	}

	// Test 3.2: rejects. Not enough liquidity: fill-or-kill, never partial.
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "r1", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "150", Price: "2600.20"}), "")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "r2", Symbol: "XAUUSD", Side: "1", OrdType: "1", Qty: "1"}), "worst acceptable price")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "r3", Symbol: "XAUUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "1", Price: "2600.10"}), "Immediate or Cancel")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "r4", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10", LinkID: "ab-0-G"}), "583")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "r5", Symbol: "EURUSD", Side: "1", OrdType: "2", Qty: "1", Price: "1.1"}), "unknown symbol")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "c1", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10"}), "duplicate")
	if n := len(f.fake.Orders()); n != 6 {
		t.Fatalf("OKX received %d orders, want 6 (5 fills + 1 fill-or-kill miss)", n)
	}

	// Both dialects at once: the oneZero Hub still trades.
	if err := f.hub.SubscribeMD("quote", "md1", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, f.hub, 5*time.Second, "oneZero quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	xs := send(t, f.env, hubsim.Order{ClOrdID: "oz1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if last := xs[len(xs)-1]; last.ExecType != "F" || last.OrdStatus != "2" {
		t.Fatalf("oneZero fill = %+v", xs)
	}
}

// A bad Username is refused like a bad password.
func TestFXCubicLogonNeedsUsername(t *testing.T) {
	f := setupFXCubic(t, nil)
	var tr config.FIXSession
	for _, s := range f.cfg.FIX.Sessions {
		if s.Dialect == config.DialectFXCubic && s.Role == config.RoleTrade {
			tr = s
		}
	}
	f.fxc.Stop()
	bad, err := hubsim.Start(quiet(), 2, "", []hubsim.Session{{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID,
		Host: "127.0.0.1", Port: tr.Port, Password: "ft", Username: "someone-else", BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"}})
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Stop()
	if err := bad.WaitLogon(2*time.Second, "trade"); err == nil {
		t.Fatal("logon with a wrong username accepted")
	}
}

// Conformance test 4: abrupt disconnect (no Logout). A fill decided while
// the Trade session is down is held and sent after the reconnect, flagged
// PossResend; market data resumes after resubscribing; trading continues.
func TestFXCubicAbruptDisconnect(t *testing.T) {
	f := setupFXCubic(t, nil)
	f.subscribe(t, "md", "XAUUSD")

	f.fake.HoldPushes(true)
	before := len(f.fake.Orders())
	if err := f.fxc.SendOrder("trade", hubsim.Order{ClOrdID: "d1", Symbol: "XAUUSD", Side: "1", OrdType: "2", TIF: "3",
		Qty: "2", Price: "2600.10", LinkID: fxcLink}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "order at OKX", func() bool { return len(f.fake.Orders()) > before })

	// Network cut: both sessions drop without a Logout and stay down.
	f.qProxy.Block(true)
	f.tProxy.Block(true)
	f.qProxy.Cut()
	f.tProxy.Cut()
	waitFor(t, "bridge sees the trade session down", func() bool {
		for _, s := range f.br.Sessions() {
			if s.Role == config.RoleTrade && strings.Contains(s.SessionID, "FIX.4.3") && s.LoggedOn {
				return false
			}
		}
		return true
	})
	f.fake.HoldPushes(false) // OKX fills d1 while FXCubic is away
	time.Sleep(300 * time.Millisecond)

	f.qProxy.Block(false)
	f.tProxy.Block(false)
	if err := f.fxc.WaitLogon(10*time.Second, "price", "trade"); err != nil {
		t.Fatal(err)
	}
	x := f.final(t, "d1")
	mustFill(t, x, "2")
	if !x.PossResend {
		t.Fatalf("held report not flagged PossResend: %+v", x)
	}
	f.subscribe(t, "md2", "XAUUSD")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "d2", Symbol: "XAUUSD", Side: "2", OrdType: "2", Qty: "1", Price: "2599.95"}), "1")
}

// Risk identity on FXCubic: the account in 583 is the client, the group
// selects group limits, kill switches by client use the account.
func TestFXCubicClientAndGroupLimits(t *testing.T) {
	f := setupFXCubic(t, func(c *config.Config) {
		c.Risk.Groups = map[string]config.ClientLimits{
			"Small": {MaxOrderNotional: decimal.NewFromInt(10000), NotionalPerMinute: decimal.NewFromInt(1000000), OrdersPerSecond: 50},
		}
	})
	f.subscribe(t, "md", "XAUUSD")
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "g1", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "5", Price: "2600.10", LinkID: "77-1-Small"}), "client limit")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "g2", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "5", Price: "2600.10", LinkID: "78-1-VIP"}), "5")
	if _, err := f.br.Orders.SetKillSwitch(orders.KillSwitch{Scope: "client", Value: "78", On: true, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	mustReject(t, f.order(t, hubsim.Order{ClOrdID: "g3", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10", LinkID: "78-2-VIP"}), "kill switch")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "g4", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10", LinkID: "79-2-VIP"}), "1")
}

// fxcSessions returns the FXCubic quote and trade sessions of cfg.
func fxcSessions(cfg *config.Config) (q, tr config.FIXSession) {
	for _, s := range cfg.FIX.Sessions {
		if s.Dialect == config.DialectFXCubic {
			if s.Role == config.RoleQuote {
				q = s
			} else {
				tr = s
			}
		}
	}
	return
}

// startFXCubicHub connects hub-sim as FXCubic to node a, with node b's ports
// in its host list.
func startFXCubicHub(t *testing.T, a, b *config.Config) *hubsim.Client {
	t.Helper()
	qa, ta := fxcSessions(a)
	qb, tb := fxcSessions(b)
	hub, err := hubsim.Start(quiet(), 2, "", []hubsim.Session{
		{Name: "price", SenderCompID: qa.TargetCompID, TargetCompID: qa.SenderCompID, Host: "127.0.0.1", Port: qa.Port, AltPorts: []int{qb.Port},
			Password: "fq", Username: "fxcubic", BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"},
		{Name: "trade", SenderCompID: ta.TargetCompID, TargetCompID: ta.SenderCompID, Host: "127.0.0.1", Port: ta.Port, AltPorts: []int{tb.Port},
			Password: "ft", Username: "fxcubic", BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	if err := hub.WaitLogon(15*time.Second, "price", "trade"); err != nil {
		t.Fatal(err)
	}
	return hub
}

// Failover with FXCubic (lease mode): the active node dies while an order
// is at OKX; OKX fills it; the standby takes over, finds the fill and sends
// it when FXCubic logs on through its host list, flagged PossResend,
// exactly once. Reports from earlier FXCubic sessions (before the last
// sequence reset) are not sent again.
func TestFXCubicFailover(t *testing.T) {
	js := jstest.Start(t, 3)
	fake, ep := newFake(t)
	fake.SetBook("XAU-USDT-SWAP", []okxfake.Level{{"2600.00", "5000"}}, []okxfake.Level{{"2600.10", "5000"}})
	prefix := "fx" + itoa(int(time.Now().UnixNano()%1e9))
	ca := leaseConfig(t, js, "node-a", prefix, "BA")
	fxcubicConfig(t, nil)(ca)
	a := startBridge(t, ca, ep)
	waitActive(t, a, 10*time.Second)
	cb := leaseConfig(t, js, "node-b", prefix, "BB")
	fxcubicConfig(t, nil)(cb)
	b := startBridge(t, cb, ep)
	waitLinks(t, b)

	f := &fxcEnv{env: &env{fake: fake, br: a, cfg: ca}}
	f.fxc = startFXCubicHub(t, ca, cb)
	f.subscribe(t, "md", "XAUUSD")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "era1", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10"}), "1")

	// FXCubic reconnects: sequence numbers reset, a new session begins.
	f.fxc.Stop()
	f.fxc = startFXCubicHub(t, ca, cb)
	f.subscribe(t, "md2", "XAUUSD")
	mustFill(t, f.order(t, hubsim.Order{ClOrdID: "era2", Symbol: "XAUUSD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10"}), "1")

	fake.HoldPushes(true)
	before := len(fake.Orders())
	if err := f.fxc.SendOrder("trade", hubsim.Order{ClOrdID: "inflight", Symbol: "XAUUSD", Side: "1", OrdType: "2", TIF: "3",
		Qty: "2", Price: "2600.10", LinkID: fxcLink}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "order at OKX", func() bool { return len(fake.Orders()) > before })
	a.crash()
	killed := time.Now()
	fake.HoldPushes(false)
	waitActive(t, b, 10*time.Second)
	if took := time.Since(killed); took > 5*time.Second {
		t.Fatalf("failover took %s", took)
	}
	var x hubsim.Exec
	for got := time.After(8 * time.Second); x.ClOrdID == ""; {
		select {
		case y := <-f.fxc.Execs:
			switch {
			case y.ClOrdID == "era1":
				t.Fatalf("report from an earlier FXCubic session resent: %+v", y)
			case y.ClOrdID == "inflight" && (y.OrdStatus == "2" || y.OrdStatus == "8"):
				x = y
			}
		case <-got:
			t.Fatal("no report for the in-flight order after failover")
		}
	}
	mustFill(t, x, "2")
	if !x.PossResend {
		t.Fatalf("fill after failover not flagged PossResend: %+v", x)
	}
	deadline := time.After(1500 * time.Millisecond)
	for {
		select {
		case y := <-f.fxc.Execs:
			if y.ClOrdID == "inflight" && y.OrdStatus == "2" {
				t.Fatalf("fill reported twice: %+v", y)
			}
			if y.ClOrdID == "era1" {
				t.Fatalf("report from an earlier FXCubic session resent: %+v", y)
			}
		case <-deadline:
			f.env.br = b
			f.subscribe(t, "md3", "XAUUSD")
			mustFill(t, f.order(t, hubsim.Order{ClOrdID: "after", Symbol: "XAUUSD", Side: "2", OrdType: "2", Qty: "1", Price: "2600.00"}), "1")
			return
		}
	}
}

// Logon details and symbol names changed in the console apply without a
// restart: the connected sessions keep trading, now under FXCubic's names,
// and the next Logon must use the new username and password.
func TestFXCubicCounterpartyChangeLive(t *testing.T) {
	f := setupFXCubic(t, nil)
	path := t.TempDir() + "/bridge.json"
	raw, err := json.Marshal(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("config round trip: %v", err)
	}
	f.br.cfgPath = path
	f.br.cfgHook = func(c *config.Config) error {
		for i := range c.FIX.Sessions {
			if c.FIX.Sessions[i].Dialect == config.DialectFXCubic {
				c.FIX.Sessions[i].Username = "mento-lp"
			}
		}
		c.FIX.FXCubic.Symbols = map[string]string{"XAUUSD": "XAU/USD"}
		return c.Validate()
	}
	f.br.sec = secrets.EnvStore{Lookup: func(k string) (string, bool) {
		if k == secrets.EnvName("fix/fxcubic_t") {
			return "ft-new", true
		}
		return testSecrets.Lookup(k)
	}}
	if err := f.br.ApplyCounterparties("test"); err != nil {
		t.Fatal(err)
	}

	// Connected sessions keep going, with FXCubic's names both ways; the
	// oneZero Hub keeps the Hub symbol.
	f.subscribe(t, "md", "XAU/USD")
	x := f.order(t, hubsim.Order{ClOrdID: "n1", Symbol: "XAU/USD", Side: "1", OrdType: "2", Qty: "1", Price: "2600.10"})
	mustFill(t, x, "1")
	if x.Symbol != "XAU/USD" {
		t.Fatalf("report symbol %q", x.Symbol)
	}
	if o := f.fake.Orders(); len(o) != 1 {
		t.Fatalf("OKX orders: %+v", o)
	}

	// The next Logon needs the new details.
	_, tr := fxcSessions(f.cfg)
	f.fxc.Stop()
	logon := func(user, pw string) error {
		c, err := hubsim.Start(quiet(), 2, "", []hubsim.Session{{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID,
			Host: "127.0.0.1", Port: tr.Port, Password: pw, Username: user, BeginString: "FIX.4.3", DataDictionary: "../../spec/FXCUBIC43.xml"}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Stop()
		return c.WaitLogon(3*time.Second, "trade")
	}
	if err := logon("fxcubic", "ft"); err == nil {
		t.Fatal("old username and password still accepted")
	}
	if err := logon("mento-lp", "ft"); err == nil {
		t.Fatal("old password still accepted")
	}
	if err := logon("mento-lp", "ft-new"); err != nil {
		t.Fatalf("new details refused: %v", err)
	}
}
