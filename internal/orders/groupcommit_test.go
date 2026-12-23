package orders

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// batchJournal is an AsyncJournal whose batches are acknowledged (or
// refused) only when the router waits for them.
type batchJournal struct {
	memJournal
	mu      sync.Mutex
	batches [][]JournalItem
	fail    bool
	onWait  func()
}

type testAck struct {
	j   *batchJournal
	err error
}

func (a testAck) Wait() (uint64, error) {
	if a.j.onWait != nil {
		a.j.onWait()
	}
	return 0, a.err
}

func (j *batchJournal) AppendBatch(items []JournalItem) (JournalAck, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.batches = append(j.batches, append([]JournalItem(nil), items...))
	if j.fail {
		return testAck{j: j, err: errors.New("no quorum")}, nil
	}
	return testAck{j: j}, nil
}

func groupFixture(t *testing.T, j *batchJournal) *fixture {
	f := newFixture(t)
	f.r.SetJournal(j)
	return f
}

// In a batch, nothing reaches OKX or the Hub before the batch's journal
// message is acknowledged; all records of the batch share one message.
func TestGroupCommitSendsOnlyAfterAck(t *testing.T) {
	j := &batchJournal{}
	f := groupFixture(t, j)
	sentAtAck := -1
	j.onWait = func() { sentAtAck = len(f.gw.sent) }

	f.r.beginBatch()
	f.submit(gtc("o1", "1", "49990"))
	f.submit(gtc("o2", "1", "49980"))
	if len(f.gw.sent) != 0 || len(j.batches) != 0 {
		t.Fatalf("before flush: sent=%d batches=%d", len(f.gw.sent), len(j.batches))
	}
	f.r.flush()
	if sentAtAck != 0 {
		t.Fatalf("%d orders sent before the journal acknowledged", sentAtAck)
	}
	if len(f.gw.sent) != 2 {
		t.Fatalf("sent = %d after flush", len(f.gw.sent))
	}
	if len(j.batches) != 1 || len(j.batches[0]) != 2 || j.batches[0][0].Kind != jHubNew {
		t.Fatalf("batches = %+v", j.batches)
	}
}

// A refused batch rejects its orders; nothing is sent to OKX.
func TestGroupCommitFailureRejects(t *testing.T) {
	j := &batchJournal{fail: true}
	f := groupFixture(t, j)
	f.r.beginBatch()
	f.submit(gtc("o1", "1", "49990"))
	f.r.flush()
	if len(f.gw.sent) != 0 || !strings.Contains(f.rep.last().Text, "journal unavailable") {
		t.Fatalf("sent=%d last=%+v", len(f.gw.sent), f.rep.last())
	}
	// The order is forgotten: the same ClOrdID can be sent again.
	j.fail = false
	f.r.beginBatch()
	f.submit(gtc("o1", "1", "49990"))
	f.r.flush()
	if len(f.gw.sent) != 1 {
		t.Fatalf("resubmit not sent: %d", len(f.gw.sent))
	}
}

// Reports wait for their journal record too.
func TestGroupCommitReportsAfterAck(t *testing.T) {
	j := &batchJournal{}
	f := groupFixture(t, j)
	id := f.restingOrder(t)
	before := len(f.rep.got)
	reportsAtAck := -1
	j.onWait = func() { reportsAtAck = len(f.rep.got) }
	f.r.beginBatch()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "49990", AvgPx: "49990", TradeID: "t1"})
	if len(f.rep.got) != before {
		t.Fatal("report sent before flush")
	}
	f.r.flush()
	if reportsAtAck != before || len(f.rep.got) != before+1 {
		t.Fatalf("reports: at ack %d, after %d (before %d)", reportsAtAck, len(f.rep.got), before)
	}
}

// Repeats of the same push (one per order link) are journaled once.
func TestDuplicatePushSkipped(t *testing.T) {
	f := newFixture(t)
	j := &memJournal{}
	f.r.SetJournal(j)
	id := f.restingOrder(t)
	u := okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", AvgPx: "49990", TradeID: "t1", UTime: "1"}
	for i := 0; i < 3; i++ {
		uu := u
		f.r.handle(nil, event{update: &uu})
	}
	n := 0
	for _, r := range j.recs {
		if r.Kind == jOKXUpdate {
			n++
		}
	}
	if n != 1 || f.r.stats.DupPushes != 2 {
		t.Fatalf("journaled %d updates, %d skipped", n, f.r.stats.DupPushes)
	}
}

func aon(clOrdID string, ordType, tif byte, px string) NewOrder {
	n := ioc(clOrdID, "BTCUSD", "buy", "1", "0")
	n.OrdType, n.TIF, n.AllOrNothing, n.LinkID = ordType, tif, true, "1-2-G"
	if px != "" {
		n.Price = d(px)
	}
	return n
}

// All-or-nothing orders (FXCubic) go to OKX as fill-or-kill; Nexus never
// picks a price for a market order.
func TestAllOrNothingMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    NewOrder
		want string // OKX ordType, or reject text
	}{
		{"limit IOC", aon("a1", OrdTypeLimit, TIFIOC, "50000"), okx.OrdFOK},
		{"market with worst price", aon("a2", OrdTypeMarket, TIFIOC, "50100"), okx.OrdFOK},
		{"market without price", aon("a3", OrdTypeMarket, TIFIOC, ""), "worst acceptable price"},
		{"GTC", aon("a4", OrdTypeLimit, '1', "50000"), "Immediate or Cancel"},
		{"stop", aon("a5", '3', TIFIOC, "50000"), "unsupported OrdType"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.submit(tc.n)
			if len(f.gw.sent) == 1 {
				if got := f.gw.sent[0].OrdType; got != tc.want {
					t.Fatalf("OKX ordType = %s, want %s", got, tc.want)
				}
				if !d(f.gw.sent[0].Px).Equal(tc.n.Price) {
					t.Fatalf("OKX px = %s, want the order's price %s", f.gw.sent[0].Px, tc.n.Price)
				}
				return
			}
			if last := f.rep.last(); last.OrdStatus != StatusRejected || !strings.Contains(last.Text, tc.want) || last.LinkID != "1-2-G" {
				t.Fatalf("report = %+v, want a reject with %q", last, tc.want)
			}
		})
	}
}

// A fill-or-kill filled by several OKX trades is reported once, complete,
// at OKX's average price.
func TestAllOrNothingOneFillReport(t *testing.T) {
	f := newFixture(t)
	f.submit(aon("a1", OrdTypeLimit, TIFIOC, "50001"))
	f.ack("500")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "50001", AvgPx: "50000.6", TradeID: "t2"})
	var trades []ExecReport
	for _, r := range f.rep.got {
		if r.ExecType == ExecTrade {
			trades = append(trades, r)
		}
	}
	if len(trades) != 1 {
		t.Fatalf("%d trade reports, want 1: %+v", len(trades), trades)
	}
	if tr := trades[0]; tr.OrdStatus != StatusFilled || tr.LastQty != "1" || tr.CumQty != "1" || tr.LastPx != "50000.6" || tr.LinkID != "1-2-G" {
		t.Fatalf("fill report = %+v", tr)
	}
}

// If OKX ever reported a partial fill of a fill-or-kill, it is not hidden.
func TestAllOrNothingPartialNeverHidden(t *testing.T) {
	f := newFixture(t)
	f.submit(aon("a1", OrdTypeLimit, TIFIOC, "50001"))
	f.ack("500")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "canceled", AccFillSz: "0.4", AvgPx: "50000"})
	var got string
	for _, r := range f.rep.got {
		got += string(r.ExecType)
	}
	if got != "0F4" {
		t.Fatalf("exec types = %s, want New, the partial trade, then Canceled", got)
	}
}

// Reconciliation returns days of fills: only new ones are journaled, in
// records small enough for one journal message.
func TestReconciliationFillsJournaledInParts(t *testing.T) {
	f := newFixture(t)
	j := &memJournal{}
	f.r.SetJournal(j)
	id := f.restingOrder(t)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.1", FillSz: "0.1", FillPx: "49990", TradeID: "known"})
	fills := []okx.Fill{{InstID: "BTC-USDT", ClOrdID: id, OrdID: "500", TradeID: "known", FillPx: "49990", FillSz: "0.1", Side: "buy"}}
	for i := 0; i < 450; i++ {
		fills = append(fills, okx.Fill{InstID: "BTC-USDT", TradeID: "x" + strconv.Itoa(i), FillPx: "1", FillSz: "1", Side: "sell", Ts: "1"})
	}
	f.r.handle(nil, event{fills: &fillsEvent{account: "A", fills: fills}})
	var n, total int
	for _, r := range j.recs {
		if r.Kind == jOKXFills {
			var v jFillsRec
			if err := json.Unmarshal(r.Data, &v); err != nil {
				t.Fatal(err)
			}
			n++
			total += len(v.Fills)
			if len(v.Fills) > fillsPerRecord {
				t.Fatalf("record with %d fills", len(v.Fills))
			}
		}
	}
	if n != 3 || total != 450 || f.r.stats.Unexplained != 450 {
		t.Fatalf("%d records, %d fills journaled, %d unexplained; want 3, 450, 450", n, total, f.r.stats.Unexplained)
	}
	// The same pass again: nothing new.
	before := len(j.recs)
	f.r.handle(nil, event{fills: &fillsEvent{account: "A", fills: fills}})
	if len(j.recs) != before || f.r.stats.Unexplained != 450 {
		t.Fatal("known fills processed again")
	}
}
