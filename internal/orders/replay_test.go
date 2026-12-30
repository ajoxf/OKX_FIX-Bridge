package orders

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

type memJournal struct {
	mu   sync.Mutex
	recs []JournalRecord
	fail bool
}

func (j *memJournal) Append(kind string, v any) (uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fail {
		return 0, errors.New("no quorum")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	j.recs = append(j.recs, JournalRecord{Kind: kind, Time: time.Now(), Data: b})
	return uint64(len(j.recs)), nil
}

func (j *memJournal) upTo(kind string, nth int) []JournalRecord {
	n := 0
	for i, r := range j.recs {
		if r.Kind == kind {
			n++
			if n == nth {
				return append([]JournalRecord(nil), j.recs[:i+1]...)
			}
		}
	}
	return append([]JournalRecord(nil), j.recs...)
}

// replayInto feeds recs to a fresh router running its loop, as a promoted
// node does.
func replayInto(t *testing.T, recs []JournalRecord) (*fixture, []Outbox) {
	t.Helper()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go f.r.Run(ctx)
	out, err := f.r.Replay(recs)
	if err != nil {
		t.Fatal(err)
	}
	return f, out
}

func TestReplayRebuildsWorkingOrder(t *testing.T) {
	a := newFixture(t)
	j := &memJournal{}
	a.r.d.Journal = j
	id := a.restingOrder(t)
	a.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", AvgPx: "49990", TradeID: "t1"})
	// The update above was not journaled by onUpdate (handle() journals);
	// journal it the way handle() does.
	j.Append(jOKXUpdate, jUpdateRec{U: okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", AvgPx: "49990", TradeID: "t1"}})
	a.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1"})

	b, out := replayInto(t, j.recs)
	if len(b.rep.got) != 0 || len(b.gw.sent)+len(b.gw.cancels) != 0 {
		t.Fatal("replay sent something")
	}
	var keys []string
	for _, o := range out {
		keys = append(keys, o.Key)
	}
	if !strings.Contains(strings.Join(keys, ","), "S|N-"+id) || !strings.Contains(strings.Join(keys, ","), "S|T-"+id+"-t1") {
		t.Fatalf("outbox = %v", keys)
	}
	// The promoted node finishes the story: the cancel is confirmed.
	cancelled := make(chan struct{})
	go func() {
		b.r.OnOrder("x", okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "canceled", AccFillSz: "0.4", AvgPx: "49990", CancelSource: "1"})
		close(cancelled)
	}()
	<-cancelled
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var last ExecReport
		ok := b.r.do(func() {
			if n := len(b.rep.got); n > 0 {
				last = b.rep.got[n-1]
			}
		})
		if ok && last.ExecType == ExecCanceled {
			if last.ClOrdID != "c1" || last.OrigClOrdID != "o1" || last.CumQty != "0.4" {
				t.Fatalf("cancel after failover = %+v", last)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no cancel report after failover")
}

// The node died after journaling OKX's fill but before journaling or sending
// the report: replay regenerates the report so the fill is not lost.
func TestReplayRegeneratesUnsentFill(t *testing.T) {
	a := newFixture(t)
	j := &memJournal{}
	a.r.d.Journal = j
	id := a.restingOrder(t)
	u := okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "49990", AvgPx: "49990", TradeID: "t9"}
	j.Append(jOKXUpdate, jUpdateRec{U: u}) // ... crash here
	_, out := replayInto(t, j.recs)
	found := false
	for _, o := range out {
		if o.Exec != nil && o.Exec.ExecID == "T-"+id+"-t9" && o.Exec.OrdStatus == StatusFilled && o.Exec.LastQty == "1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fill not in outbox: %+v", out)
	}
}

// Without a journal quorum the bridge does not send new orders.
func TestJournalDownRejectsNewOrders(t *testing.T) {
	f := newFixture(t)
	f.r.d.Journal = &memJournal{fail: true}
	f.submit(gtc("o1", "1", "49990"))
	if len(f.gw.sent) != 0 || !strings.Contains(f.rep.last().Text, "journal unavailable") {
		t.Fatalf("sent=%d last=%+v", len(f.gw.sent), f.rep.last())
	}
}

func TestPossDupResendIgnored(t *testing.T) {
	f := newFixture(t)
	f.restingOrder(t)
	n := len(f.rep.got)
	o := gtc("o1", "1", "49990")
	o.PossDup = true
	f.submit(o)
	if len(f.rep.got) != n || len(f.gw.sent) != 1 {
		t.Fatalf("PossDup resend produced %+v", f.rep.got[n:])
	}
}

// A grossed-up spot buy survives failover: the promoted node reports the
// client's quantity, not OKX's larger one.
func TestReplayKeepsSpotFeeCover(t *testing.T) {
	a := newFixture(t)
	j := &memJournal{}
	a.r.d.Journal = j
	a.r.d.SpotFee = func(string, okx.InstrumentSpec) (decimal.Decimal, bool) { return d("0.001"), true }
	a.submit(gtc("o1", "1", "49990"))
	a.ack("500")
	id := a.okxID()
	if a.gw.sent[0].Sz != "1.00100101" {
		t.Fatalf("sent %s", a.gw.sent[0].Sz)
	}

	b, _ := replayInto(t, j.recs)
	done := make(chan struct{})
	go func() {
		b.r.OnOrder("x", okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1.00100101", FillSz: "1.00100101",
			FillPx: "49990", AvgPx: "49990", TradeID: "t9"})
		close(done)
	}()
	<-done
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var last ExecReport
		ok := b.r.do(func() {
			if n := len(b.rep.got); n > 0 {
				last = b.rep.got[n-1]
			}
		})
		if ok && last.OrdStatus == StatusFilled {
			if last.CumQty != "1" || last.LastQty != "1" {
				t.Fatalf("after failover: %+v", last)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no fill report after failover")
}
