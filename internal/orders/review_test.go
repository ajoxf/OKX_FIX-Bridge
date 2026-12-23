package orders

import (
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Regression tests for the independent order-path review (milestone 8b).

// R1: a report that covers several OKX trades (a push was missed) carries
// the average price of the new quantity, not the last trade's price.
func TestReviewLastPxWhenPushesMissed(t *testing.T) {
	for _, aon := range []bool{false, true} {
		f := newFixture(t)
		n := ioc("o1", "BTCUSD", "buy", "1", "50200")
		n.AllOrNothing = aon
		f.submit(n)
		f.ack("500")
		id := f.okxID()
		// The 0.4 @ 50000 push is lost; the 0.6 @ 50100 push arrives.
		f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "50100", AvgPx: "50060", TradeID: "t2"})
		var tr *ExecReport
		for i := range f.rep.got {
			if f.rep.got[i].ExecType == ExecTrade {
				tr = &f.rep.got[i]
			}
		}
		if tr == nil || tr.LastQty != "1" || tr.LastPx != "50060" || tr.AvgPx != "50060" {
			t.Fatalf("aon=%v: fill = %+v, want 1 @ 50060", aon, tr)
		}
	}
	// One trade after another: each report keeps its own trade price.
	f := newFixture(t)
	f.submit(ioc("o1", "BTCUSD", "buy", "1", "50200"))
	f.ack("500")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "50100", AvgPx: "50060", TradeID: "t2"})
	var px []string
	for _, r := range f.rep.got {
		if r.ExecType == ExecTrade {
			px = append(px, r.LastQty+"@"+r.LastPx)
		}
	}
	if len(px) != 2 || px[0] != "0.4@50000" || px[1] != "0.6@50100" {
		t.Fatalf("fills = %v", px)
	}
}

// R2: kill switches and resting orders outlive the journal's retention
// through snapshot records.
func TestReviewSnapshotOutlivesRetention(t *testing.T) {
	a := newFixture(t)
	j := &memJournal{}
	a.r.SetJournal(j)
	id := a.restingOrder(t)
	a.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", AvgPx: "49990", TradeID: "t1"})
	if _, err := a.r.setKill(KillSwitch{Scope: "symbol", Value: "ETHUSD", On: true, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := a.r.snapshot(); err != nil {
		t.Fatal(err)
	}
	// Retention drops everything before the snapshot.
	var recs []JournalRecord
	for _, r := range j.recs {
		if r.Kind == jSnapshot {
			recs = append(recs, r)
		}
	}
	if len(recs) != 1 {
		t.Fatalf("%d snapshot records", len(recs))
	}
	b, _ := replayInto(t, recs)
	var kills []KillSwitch
	var open []OpenOrder
	b.r.do(func() {
		for _, k := range b.r.risk.kills {
			kills = append(kills, k)
		}
	})
	open = b.r.OpenOrders()
	if len(kills) != 1 || kills[0].Value != "ETHUSD" || len(open) != 1 || open[0].CumQty != "0.4" || open[0].OKXOrdID != "500" {
		t.Fatalf("after replay: kills %+v, open %+v", kills, open)
	}
	// The order still fills and reports correctly (t1 is not counted again).
	done := make(chan struct{})
	go func() {
		b.r.OnOrder("x", okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "49990", AvgPx: "49990", TradeID: "t2"})
		close(done)
	}()
	<-done
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var last ExecReport
		b.r.do(func() {
			if n := len(b.rep.got); n > 0 {
				last = b.rep.got[n-1]
			}
		})
		if last.OrdStatus == StatusFilled {
			if last.LastQty != "0.6" || last.CumQty != "1" {
				t.Fatalf("fill after snapshot replay = %+v", last)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no fill report after snapshot replay")
}

// R3: Reset + replay does not double-count working exposure.
func TestReviewResetRebuildsRisk(t *testing.T) {
	a := newFixture(t)
	j := &memJournal{}
	a.r.SetJournal(j)
	a.restingOrder(t)
	ent, _ := a.r.d.Instruments.ByHub("BTCUSD")
	before := a.r.position("A", ent)
	b, _ := replayInto(t, j.recs)
	if err := b.r.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.r.Replay(j.recs); err != nil {
		t.Fatal(err)
	}
	var after PositionView
	b.r.do(func() { after = b.r.position("A", ent) })
	if !after.WorkingBuy.Equal(before.WorkingBuy) {
		t.Fatalf("working buy %s after reset+replay, want %s", after.WorkingBuy, before.WorkingBuy)
	}
}

// R4: a fill report whose journal record failed waits for the journal.
func TestReviewFillReportWaitsForJournal(t *testing.T) {
	j := &batchJournal{}
	f := groupFixture(t, j)
	f.r.beginBatch()
	f.submit(ioc("o1", "BTCUSD", "buy", "1", "50001"))
	f.r.flush()
	f.ack("500")
	id := f.okxID()
	j.fail = true
	f.r.beginBatch()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	f.r.flush()
	for _, r := range f.rep.got {
		if r.ExecType == ExecTrade {
			t.Fatalf("fill report sent without its journal record: %+v", r)
		}
	}
	if len(f.r.backlog) == 0 {
		t.Fatal("fill report not held")
	}
	j.fail = false
	*f.now = f.now.Add(2 * time.Second)
	f.r.beginBatch()
	f.r.retryBacklog(f.r.d.Now())
	f.r.flush()
	n := 0
	for _, r := range f.rep.got {
		if r.ExecType == ExecTrade {
			n++
		}
	}
	if n != 1 || len(f.r.backlog) != 0 {
		t.Fatalf("after the journal is back: %d fill reports, backlog %d", n, len(f.r.backlog))
	}
}

// R5: a kill switch with the journal down is applied at once (fail closed).
func TestReviewKillSwitchWithJournalDown(t *testing.T) {
	f := newFixture(t)
	f.r.SetJournal(&memJournal{fail: true})
	n, err := f.r.setKill(KillSwitch{Scope: "global", On: true, Reason: "test"})
	if err == nil || n != 0 {
		t.Fatalf("n=%d err=%v, want applied with an error", n, err)
	}
	f.submit(ioc("o1", "BTCUSD", "buy", "1", "50001"))
	if len(f.gw.sent) != 0 {
		t.Fatal("order sent with a global kill switch on")
	}
	if len(f.r.backlog) != 1 {
		t.Fatalf("kill switch not queued for the journal: %d", len(f.r.backlog))
	}
}

// R11: per-client state is pruned.
func TestReviewClientStatePruned(t *testing.T) {
	f := newFixture(t)
	f.r.risk.cfg.Defaults.OrdersPerSecond = 100
	for i := 0; i < 50; i++ {
		n := ioc("o"+string(rune('A'+i)), "BTCUSD", "buy", "0.01", "50001")
		n.OnBehalfOf = "c" + string(rune('A'+i))
		f.submit(n)
	}
	if len(f.r.risk.seen) != 50 {
		t.Fatalf("seen = %d", len(f.r.risk.seen))
	}
	f.r.pruneClients(f.now.Add(2 * time.Minute))
	if len(f.r.risk.seen)+len(f.r.risk.rates)+len(f.r.risk.notional) != 0 {
		t.Fatalf("not pruned: %d %d %d", len(f.r.risk.seen), len(f.r.risk.rates), len(f.r.risk.notional))
	}
}
