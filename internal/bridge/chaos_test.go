package bridge

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
)

// Chaos suite (milestone 8). Also part of it: TestFailoverKillLeaderMidOrder
// (kill the leader mid-order), TestSplitBrainLeaderLosesJournal (partition
// the journal), TestClockSkewSyncedAtStart / TestClockSkewResync (clock
// skew). See docs/OPERATIONS.md, "Chaos suite".

// One of the two redundant market data connections dies: quotes continue
// from the other with no pull (no empty book), and the lost one comes back.
func TestChaosOneMarketDataFeedDrops(t *testing.T) {
	e := setup(t)
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "live", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	subs := e.fake.Subscribes()
	if !e.fake.DropOnePublic() {
		t.Fatal("no public connection to drop")
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	got := 0
	for i := 0; time.Now().Before(deadline); i++ {
		bid := fmt.Sprintf("%d", 49000+i%50)
		e.fake.SetBook("BTC-USDT", []okxfake.Level{{bid, "1"}}, []okxfake.Level{{"50000.1", "0.75"}})
		select {
		case q := <-e.hub.Quotes:
			if q.Symbol != "BTCUSD" {
				continue
			}
			if len(q.Bids) == 0 || q.Rejected {
				t.Fatalf("quote pulled after losing one feed: %+v", q)
			}
			got++
		case <-time.After(60 * time.Millisecond):
		}
	}
	if got < 5 {
		t.Fatalf("only %d quotes while one feed was down", got)
	}
	waitFor(t, "dropped feed resubscribed", func() bool { return e.fake.Subscribes() > subs })
	waitFor(t, "both feeds up", func() bool {
		for _, up := range e.br.FeedStatus() {
			if !up {
				return false
			}
		}
		return true
	})
}

// Every OKX order link dies while an IOC is in flight and its ack is lost;
// OKX filled it. The links reconnect, the order is resolved by lookup /
// reconciliation, and the fill is reported exactly once.
func TestChaosOrderLinksDieMidOrder(t *testing.T) {
	e := tradeEnv(t)
	e.fake.DropAcks(true)
	e.fake.HoldPushes(true)
	before := len(e.fake.Orders())
	if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3",
		Qty: "0.5", Price: "50000.1", Account: "book1"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "order at OKX", func() bool { return len(e.fake.Orders()) > before })
	e.fake.DropHeldPushes() // the pushes are lost and every order link dies
	e.fake.DropAcks(false)
	e.fake.HoldPushes(false)
	f := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.OrdStatus == "2" || x.OrdStatus == "8" })
	if f.OrdStatus != "2" || f.CumQty != "0.5" {
		t.Fatalf("o1 final = %+v", f)
	}
	waitLinks(t, e.br)
	if err := e.br.Reconcile(context.Background(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-e.hub.Execs:
		if x.ClOrdID == "o1" && x.ExecType == "F" {
			t.Fatalf("fill reported twice: %+v", x)
		}
	case <-time.After(500 * time.Millisecond):
	}
}

// The journal's disk is full: the bridge sends nothing to OKX it cannot
// journal. Every order the Hub sends is rejected (or the node fences and
// stops taking orders); OKX never sees one.
func TestChaosJournalDiskFull(t *testing.T) {
	js := jstest.Start(t, 3)
	fake, ep := newFake(t)
	prefix := fmt.Sprintf("t%d", time.Now().UnixNano())
	cfg := leaseConfig(t, js, "node-a", prefix, "BA")
	cfg.HA.LeaseTTL.Duration = 5 * time.Second
	br := startBridge(t, cfg, ep)
	waitActive(t, br, 15*time.Second)
	e := &env{fake: fake, br: br, cfg: cfg, hub: startHub(t, cfg)}
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "live", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	xs := send(t, e, hubsim.Order{ClOrdID: "ok1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("ok1 = %+v", xs)
	}

	fillJournal(t, js, br.journal.Stream())
	before := len(fake.Orders())
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("full%d", i)
		if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: id, Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3",
			Qty: "0.1", Price: "50000.1", Account: "book1"}); err != nil {
			break // session down: the node fenced itself, also fail closed
		}
		select {
		case x := <-e.hub.Execs:
			if x.OrdStatus != "8" || !strings.Contains(x.Text, "journal") {
				t.Fatalf("%s with a full journal = %+v", id, x)
			}
			t.Logf("%s rejected: %s", id, x.Text)
		case <-time.After(5 * time.Second):
			// No report: acceptable only if the node stopped taking orders.
			if br.Ready() && br.Active() {
				sess := false
				for _, s := range br.Sessions() {
					if s.Role == config.RoleTrade && s.LoggedOn {
						sess = true
					}
				}
				if sess {
					t.Fatalf("%s: no report and the node still takes orders", id)
				}
			}
		}
	}
	if n := len(fake.Orders()); n != before {
		t.Fatalf("%d orders reached OKX with a full journal", n-before)
	}
}

// fillJournal makes the journal stream refuse new data, as JetStream does
// when its disk is full: the stream is capped at its current size with
// discard-new, so every further append fails.
func fillJournal(t *testing.T, js *jstest.Cluster, stream string) {
	t.Helper()
	nc, err := nats.Connect(strings.Join(js.AllURLs(), ","))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	j, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := j.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := info.Config
	cfg.MaxBytes = int64(info.State.Bytes) + 1
	cfg.Discard = jetstream.DiscardNew
	if _, err := j.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
}
