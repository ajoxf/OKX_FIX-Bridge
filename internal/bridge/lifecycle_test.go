package bridge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

// restingBuy places a GTC buy below the ask and waits for its New.
func restingBuy(t *testing.T, e *env, clOrdID, qty, px string) hubsim.Exec {
	t.Helper()
	if err := e.hub.SendOrder("trade", hubsim.Order{ClOrdID: clOrdID, Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: qty, Price: px, Account: "book1", OnBehalfOf: "B:7"}); err != nil {
		t.Fatal(err)
	}
	return nextExec(t, e.hub.Execs, clOrdID, func(x hubsim.Exec) bool { return x.ExecType == "0" })
}

// nextExec reads reports until one for clOrdID matches.
func nextExec(t *testing.T, ch <-chan hubsim.Exec, clOrdID string, match func(hubsim.Exec) bool) hubsim.Exec {
	t.Helper()
	deadline := time.After(8 * time.Second)
	var seen []hubsim.Exec
	for {
		select {
		case x := <-ch:
			if x.ClOrdID != clOrdID {
				continue
			}
			seen = append(seen, x)
			if match(x) {
				return x
			}
		case <-deadline:
			t.Fatalf("no matching report for %s; saw %+v", clOrdID, seen)
		}
	}
}

func nextReject(t *testing.T, e *env, clOrdID string) hubsim.CancelReject {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case r := <-e.hub.Rejects:
			if r.ClOrdID == clOrdID {
				return r
			}
		case <-deadline:
			t.Fatalf("no cancel reject for %s", clOrdID)
		}
	}
}

func TestCancelRestingOrder(t *testing.T) {
	e := tradeEnv(t)
	n := restingBuy(t, e, "o1", "0.5", "49990")
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "c1", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", Qty: "0.5"}); err != nil {
		t.Fatal(err)
	}
	c := nextExec(t, e.hub.Execs, "c1", func(x hubsim.Exec) bool { return x.ExecType == "4" })
	if c.OrdStatus != "4" || c.OrigClOrdID != "o1" || c.OrderID != n.OrderID || c.LeavesQty != "0" || c.DeliverTo != "B:7" {
		t.Fatalf("cancel = %+v", c)
	}
	if e.fake.OpenOrders() != 0 {
		t.Fatal("order still open at OKX")
	}
	// The drop copy mirrors both reports.
	nextExec(t, e.hub.DropCopy, "o1", func(x hubsim.Exec) bool { return x.ExecType == "0" })
	nextExec(t, e.hub.DropCopy, "c1", func(x hubsim.Exec) bool { return x.ExecType == "4" })

	// Cancelling again is too late.
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "c2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", Qty: "0.5"}); err != nil {
		t.Fatal(err)
	}
	if r := nextReject(t, e, "c2"); r.Reason != "0" || r.ResponseTo != "1" || r.OrdStatus != "4" {
		t.Fatalf("reject = %+v", r)
	}
}

func TestCancelUnknownOrder(t *testing.T) {
	e := tradeEnv(t)
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "c1", OrigClOrdID: "nope", Symbol: "BTCUSD", Side: "1", Qty: "1"}); err != nil {
		t.Fatal(err)
	}
	if r := nextReject(t, e, "c1"); r.Reason != "1" || r.OrderID != "NONE" {
		t.Fatalf("reject = %+v", r)
	}
}

// OKX fills the order while the cancel is on its way: the Hub gets a
// cancel reject (too late) and the fill, never a cancel.
func TestCancelRaceWithFill(t *testing.T) {
	e := tradeEnv(t)
	restingBuy(t, e, "o1", "0.5", "49990")
	e.fake.HoldPushes(true)
	if !e.fake.FillResting(func() string { u, _ := firstOrder(e); return u }()) {
		t.Fatal("fill failed")
	}
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "c1", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", Qty: "0.5"}); err != nil {
		t.Fatal(err)
	}
	r := nextReject(t, e, "c1")
	if r.Reason != "0" || !strings.Contains(r.Text, "51402") {
		t.Fatalf("reject = %+v", r)
	}
	e.fake.HoldPushes(false)
	f := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "F" })
	if f.OrdStatus != "2" || f.CumQty != "0.5" || f.LastPx != "49990" {
		t.Fatalf("fill = %+v", f)
	}
}

// firstOrder returns the OKX clOrdId of the only working order.
func firstOrder(e *env) (string, bool) {
	for _, o := range e.br.Orders.OpenOrders() {
		return o.OKXClOrdID, true
	}
	return "", false
}

func TestAmendThenFill(t *testing.T) {
	e := tradeEnv(t)
	n := restingBuy(t, e, "o1", "0.5", "49990")
	if err := e.hub.SendReplace("trade", hubsim.Replace{ClOrdID: "o2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "0.6", Price: "49995"}); err != nil {
		t.Fatal(err)
	}
	r := nextExec(t, e.hub.Execs, "o2", func(x hubsim.Exec) bool { return x.ExecType == "5" })
	if r.OrigClOrdID != "o1" || r.OrderQty != "0.6" || r.Price != "49995" || r.OrdStatus != "0" || r.LeavesQty != "0.6" || r.OrderID != n.OrderID {
		t.Fatalf("replaced = %+v", r)
	}
	// Amend to a price that crosses the ask: OKX fills it.
	if err := e.hub.SendReplace("trade", hubsim.Replace{ClOrdID: "o3", OrigClOrdID: "o2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "0.6", Price: "50000.1"}); err != nil {
		t.Fatal(err)
	}
	nextExec(t, e.hub.Execs, "o3", func(x hubsim.Exec) bool { return x.ExecType == "5" })
	f := nextExec(t, e.hub.Execs, "o3", func(x hubsim.Exec) bool { return x.ExecType == "F" })
	if f.OrdStatus != "2" || f.CumQty != "0.6" || f.LastQty != "0.6" || f.LastPx != "50000.1" {
		t.Fatalf("fill = %+v", f)
	}
	// The replaced ClOrdID is no longer the order's current ID.
	if err := e.hub.SendCancel("trade", hubsim.Cancel{ClOrdID: "c9", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", Qty: "0.6"}); err != nil {
		t.Fatal(err)
	}
	if rj := nextReject(t, e, "c9"); rj.Reason != "0" {
		t.Fatalf("reject = %+v", rj)
	}
}

func TestAmendFailedAtOKX(t *testing.T) {
	e := tradeEnv(t)
	restingBuy(t, e, "o1", "0.5", "49990")
	e.fake.FailAmends(true)
	if err := e.hub.SendReplace("trade", hubsim.Replace{ClOrdID: "o2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "1", Qty: "0.5", Price: "49995"}); err != nil {
		t.Fatal(err)
	}
	r := nextReject(t, e, "o2")
	if r.ResponseTo != "2" || r.OrigClOrdID != "o1" || !strings.Contains(r.Text, "amend failed") {
		t.Fatalf("reject = %+v", r)
	}
}

func TestOrderStatusRequest(t *testing.T) {
	e := tradeEnv(t)
	n := restingBuy(t, e, "o1", "0.5", "49990")
	if err := e.hub.SendStatus("trade", "o1", "BTCUSD", "1"); err != nil {
		t.Fatal(err)
	}
	s := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "I" })
	if s.OrdStatus != "0" || s.LeavesQty != "0.5" || s.OrderID != n.OrderID {
		t.Fatalf("status = %+v", s)
	}
}

// The order fills while the private WS is broken and the push is lost.
// When the link reconnects, reconciliation finds the fill and reports it
// once, flagged PossResend.
func TestReconcileAfterLostPush(t *testing.T) {
	e := tradeEnv(t)
	restingBuy(t, e, "o1", "0.5", "49990")
	id, _ := firstOrder(e)
	e.fake.HoldPushes(true)
	e.fake.FillResting(id)
	e.fake.DropHeldPushes() // push lost, links drop
	e.fake.HoldPushes(false)
	f := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "F" })
	if !f.PossResend || f.OrdStatus != "2" || f.CumQty != "0.5" {
		t.Fatalf("reconciled fill = %+v", f)
	}
	// Another pass reports nothing new.
	if err := e.br.Reconcile(context.Background(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-e.hub.Execs:
		if x.ClOrdID == "o1" {
			t.Fatalf("duplicate report: %+v", x)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func TestUnexplainedFillToDropCopy(t *testing.T) {
	e := tradeEnv(t)
	tid := e.fake.ExternalFill("BTC-USDT-SWAP", "sell", "50010", "7")
	if err := e.br.Reconcile(context.Background(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	x := nextExec(t, e.hub.DropCopy, "OKX-"+tid, func(hubsim.Exec) bool { return true })
	if !x.Unexplained || x.Symbol != "BTCUSD.perp" || x.LastQty != "0.07" || x.Side != "2" || x.LastPx != "50010" {
		t.Fatalf("drop copy = %+v", x)
	}
	// Reported once only.
	if err := e.br.Reconcile(context.Background(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-e.hub.DropCopy:
		if x.Unexplained {
			t.Fatalf("reported twice: %+v", x)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCancelAllAfterFollowsTradeSession(t *testing.T) {
	e := setup(t)
	waitFor(t, "CAA armed", func() bool { calls, armed := e.fake.CancelAllAfter(); return armed && len(calls) > 0 && calls[0] == 15 })
	e.hub.Stop() // the Hub disconnects
	time.Sleep(300 * time.Millisecond)
	before, _ := e.fake.CancelAllAfter()
	time.Sleep(500 * time.Millisecond)
	after, armed := e.fake.CancelAllAfter()
	if len(after) != len(before) || !armed {
		t.Fatalf("renewals continued without a trade session: %d -> %d", len(before), len(after))
	}
	e.br.Stop()
	calls, armed := e.fake.CancelAllAfter()
	if calls[len(calls)-1] != 0 || armed {
		t.Fatalf("not disarmed on shutdown: %v", calls)
	}
}

func TestShutdownCancelsWorkingOrders(t *testing.T) {
	e := tradeEnv(t)
	restingBuy(t, e, "o1", "0.5", "49990")
	done := make(chan struct{})
	go func() { e.br.Stop(); close(done) }()
	c := nextExec(t, e.hub.Execs, "o1", func(x hubsim.Exec) bool { return x.ExecType == "4" })
	if !strings.Contains(c.Text, "shutting down") {
		t.Fatalf("cancel = %+v", c)
	}
	<-done
	if n := e.fake.OpenOrders(); n != 0 {
		t.Fatalf("%d orders still open at OKX", n)
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
