package orders

import (
	"errors"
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
