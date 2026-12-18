package bridge

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// resubscribe re-sends the MarketDataRequest after a failover, as the Hub
// does after every Logon (subscriptions are per connection, not journaled).
func (p *pair) resubscribe(t *testing.T, b *Bridge, id string) {
	t.Helper()
	waitFor(t, "hub logged on to the new node", func() bool {
		n := 0
		for _, s := range b.Sessions() {
			if s.LoggedOn && (s.Role == "quote" || s.Role == "trade") {
				n++
			}
		}
		return n == 2
	})
	for len(p.hub.Quotes) > 0 { // drop quotes from the old node
		<-p.hub.Quotes
	}
	if err := p.hub.SubscribeMD("quote", id, "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, p.hub, 5*time.Second, "quote after failover", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
}

// pair is two bridge nodes in lease mode sharing a JetStream cluster and an
// OKX account, with a Hub that has both in its host list.
type pair struct {
	fake   *okxfake.Server
	js     *jstest.Cluster
	a, b   *Bridge
	ca, cb *config.Config
	hub    *hubsim.Client
}

func leaseConfig(t *testing.T, js *jstest.Cluster, node, prefix, idPrefix string) *config.Config {
	cfg := testConfig(t)
	cfg.NodeID = node
	cfg.Orders.ClOrdIDPrefix = idPrefix
	cfg.HA.Mode = "lease"
	cfg.HA.LeaseTTL.Duration = 1500 * time.Millisecond
	cfg.Storage.JetStreamURLs = js.AllURLs()
	cfg.Storage.JournalPrefix = prefix
	cfg.Storage.JournalReplicas = 3
	return cfg
}

func waitActive(t *testing.T, b *Bridge, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		if b.Active() && b.Ready() {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("node did not become active and ready within %s", within)
	return 0
}

func startPair(t *testing.T) *pair { t.Helper(); return startPairOpt(t, false) }

func startPairNoMD(t *testing.T) *pair { t.Helper(); return startPairOpt(t, true) }

// usePostgres points both nodes at a fresh schema of OKXBRIDGE_TEST_PG_DSN
// (if set) and returns a pool on it, or nil.
func usePostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("OKXBRIDGE_TEST_PG_DSN")
	if dsn == "" {
		return nil
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("f%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	testPGDSN = dsn + sep + "search_path=" + schema
	pool, err := pgxpool.New(ctx, testPGDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testPGDSN = ""
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	return pool
}

func startPairOpt(t *testing.T, noMD bool) *pair {
	t.Helper()
	p := &pair{js: jstest.Start(t, 3)}
	fake, endpoints := newFake(t)
	p.fake = fake
	prefix := fmt.Sprintf("t%d", time.Now().UnixNano())
	p.ca = leaseConfig(t, p.js, "node-a", prefix, "BA")
	p.a = startBridge(t, p.ca, endpoints)
	waitActive(t, p.a, 10*time.Second)
	p.cb = leaseConfig(t, p.js, "node-b", prefix, "BB")
	p.b = startBridge(t, p.cb, endpoints)
	waitLinks(t, p.b)
	time.Sleep(500 * time.Millisecond)
	if p.b.Active() {
		t.Fatal("two active nodes")
	}

	alt := func(role string) []int {
		s, _ := p.cb.Session(role)
		return []int{s.Port}
	}
	q, _ := p.ca.Session(config.RoleQuote)
	tr, _ := p.ca.Session(config.RoleTrade)
	hub, err := hubsim.Start(quiet(), 5, "../../spec/ONEZERO44.xml", []hubsim.Session{
		{Name: "quote", SenderCompID: q.TargetCompID, TargetCompID: q.SenderCompID, Host: "127.0.0.1", Port: q.Port, Password: "q", AltPorts: alt(config.RoleQuote), KeepSeqNums: true},
		{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: tr.Port, Password: "t", AltPorts: alt(config.RoleTrade), KeepSeqNums: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	if err := hub.WaitLogon(10*time.Second, "quote", "trade"); err != nil {
		t.Fatal(err)
	}
	p.hub = hub
	if noMD {
		return p
	}
	if err := hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, hub, 5*time.Second, "quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	p.hub = hub
	return p
}

// The active node dies with an order resting at OKX; the order fills while
// no node is listening. The standby takes over in under 5 s, knows the order
// from the journal, reports the fill (found by reconciliation) exactly once,
// continues the FIX sessions without a sequence reset, and trades.
func TestFailoverKillLeaderMidOrder(t *testing.T) {
	pg := usePostgres(t)
	p := startPair(t)
	e := &env{fake: p.fake, br: p.a, hub: p.hub, cfg: p.ca}
	n := restingBuy(t, e, "o1", "0.5", "49990")
	xs := send(t, e, hubsim.Order{ClOrdID: "o2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("o2 = %+v", xs)
	}
	okxID, _ := firstOrder(e)
	if _, err := p.a.Orders.SetKillSwitch(orders.KillSwitch{Scope: "client", Value: "B:999", On: true, Reason: "survives failover"}); err != nil {
		t.Fatal(err)
	}

	p.fake.HoldPushes(true)
	p.a.crash()
	killed := time.Now()
	if !p.fake.FillResting(okxID) {
		t.Fatal("fill failed")
	}
	p.fake.HoldPushes(false)

	took := waitActive(t, p.b, 10*time.Second)
	if since := time.Since(killed); since > 5*time.Second {
		t.Fatalf("failover took %s (promotion %s)", since, took)
	}
	f := nextExec(t, p.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "F" })
	if f.OrdStatus != "2" || f.CumQty != "0.5" || f.OrderID != n.OrderID {
		t.Fatalf("fill after failover = %+v", f)
	}
	// Exactly once.
	select {
	case x := <-p.hub.Execs:
		if x.ClOrdID == "o1" && x.ExecType == "F" {
			t.Fatalf("fill reported twice: %+v", x)
		}
	case <-time.After(500 * time.Millisecond):
	}
	if ks := p.b.Orders.KillSwitches(); len(ks) != 1 || ks[0].Value != "B:999" {
		t.Fatalf("kill switches after failover = %+v", ks)
	}
	// The new node trades, and knows o2's ClOrdID is taken.
	e.br = p.b
	p.resubscribe(t, p.b, "md2")
	xs = send(t, e, hubsim.Order{ClOrdID: "o3", Symbol: "BTCUSD", Side: "2", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("o3 on new node = %+v", xs)
	}
	xs = send(t, e, hubsim.Order{ClOrdID: "o2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "8" {
		t.Fatalf("duplicate ClOrdID accepted after failover: %+v", xs)
	}
	if pg == nil {
		return
	}
	// The Postgres copy, written by both nodes in turn, has each fill and
	// each report once.
	var fills, o1Fills int
	ctx := context.Background()
	waitFor(t, "postgres projection caught up", func() bool {
		return pg.QueryRow(ctx, `SELECT count(*) FROM fills`).Scan(&fills) == nil && fills >= 3
	})
	time.Sleep(300 * time.Millisecond) // nothing more should arrive
	if err := pg.QueryRow(ctx, `SELECT count(*) FROM fills`).Scan(&fills); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(ctx, `SELECT count(*) FROM execution_reports WHERE hub_clordid='o1' AND exec_type='F'`).Scan(&o1Fills); err != nil {
		t.Fatal(err)
	}
	if fills != 3 || o1Fills != 1 {
		t.Fatalf("postgres: %d fills (want 3: o1, o2, o3), %d fill reports for o1 (want 1)", fills, o1Fills)
	}
}

// The active node loses the journal (partition). It fences itself before
// its lease can expire; only then does the standby take over.
func TestSplitBrainLeaderLosesJournal(t *testing.T) {
	p := startPair(t)
	p.a.journal.Close()
	start := time.Now()
	var fenced time.Duration
	for time.Since(start) < 3*time.Second {
		if p.a.Orders.Fenced() && !p.a.Active() {
			fenced = time.Since(start)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fenced == 0 {
		t.Fatal("old leader never fenced itself")
	}
	took := waitActive(t, p.b, 10*time.Second)
	if fenced > p.ca.HA.LeaseTTL.Duration || time.Since(start) < fenced {
		t.Fatalf("fenced at %s (lease %s), new leader after %s", fenced, p.ca.HA.LeaseTTL.Duration, took)
	}
	e := &env{fake: p.fake, br: p.b, hub: p.hub, cfg: p.cb}
	p.resubscribe(t, p.b, "md2")
	xs := send(t, e, hubsim.Order{ClOrdID: "s1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("order on new leader = %+v", xs)
	}
	if p.a.Active() {
		t.Fatal("old leader active again")
	}
}
