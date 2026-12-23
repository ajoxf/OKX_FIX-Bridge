package fixserver

import (
	"testing"
	"time"

	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

func TestParseLinkID(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want LinkID
		ok   bool
	}{
		{"1234-0-VIP_Group", LinkID{"1234", "0", "VIP_Group"}, true},
		{"1000-12384-Demo-Grp-1", LinkID{"1000", "12384", "Demo-Grp-1"}, true},
		{"1000-12384-", LinkID{}, false},
		{"abc-1-G", LinkID{}, false},
		{"1-x-G", LinkID{}, false},
		{"1234", LinkID{}, false},
		{"", LinkID{}, false},
	} {
		got, err := ParseLinkID(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("ParseLinkID(%q) = %+v, %v", tc.in, got, err)
		}
	}
}

func fxDialect(fill string, echo bool) Dialect {
	return Dialect{Name: config.DialectFXCubic, FXCubic: config.FXCubicFIX{FillExecType: fill, EchoLinkID: &echo}}
}

func field(t *testing.T, m *quickfix.Message, tag quickfix.Tag) string {
	t.Helper()
	v, _ := m.Body.GetString(tag)
	return v
}

// Every report maps to a status in the FXCubic API: New, Filled, Rejected.
func TestFXCubicExecReportMapping(t *testing.T) {
	base := orders.ExecReport{ClOrdID: "c1", OrderID: "9", ExecID: "e1", Symbol: "XAUUSD", Side: '1', OrderQty: "2",
		LinkID: "1-2-G", OnBehalfOf: "1", Account: "acc", TransactTime: time.Now()}
	for _, tc := range []struct {
		name               string
		in                 func(orders.ExecReport) orders.ExecReport
		d                  Dialect
		execType, status   string
		secondary, lastQty string
	}{
		{"fill as 2", func(r orders.ExecReport) orders.ExecReport {
			r.ExecType, r.OrdStatus, r.CumQty, r.LeavesQty, r.LastQty, r.LastPx = orders.ExecTrade, orders.StatusFilled, "2", "0", "2", "2600.1"
			return r
		}, fxDialect("2", true), "2", "2", "1-2-G", "2"},
		{"fill as F", func(r orders.ExecReport) orders.ExecReport {
			r.ExecType, r.OrdStatus, r.CumQty, r.LeavesQty, r.LastQty, r.LastPx = orders.ExecTrade, orders.StatusFilled, "2", "0", "2", "2600.1"
			return r
		}, fxDialect("F", false), "F", "2", "", "2"},
		{"fill-or-kill miss is rejected", func(r orders.ExecReport) orders.ExecReport {
			r.ExecType, r.OrdStatus, r.CumQty, r.LeavesQty, r.Text = orders.ExecCanceled, orders.StatusCanceled, "0", "0", "FOK not filled"
			return r
		}, fxDialect("2", true), "8", "8", "1-2-G", ""},
		{"new", func(r orders.ExecReport) orders.ExecReport {
			r.ExecType, r.OrdStatus, r.CumQty, r.LeavesQty = orders.ExecNew, orders.StatusNew, "0", "2"
			return r
		}, fxDialect("2", true), "0", "0", "1-2-G", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fxcubicExecReport(tc.in(base), tc.d)
			if field(t, m, tagExecType) != tc.execType || field(t, m, tagOrdStatus) != tc.status ||
				field(t, m, tagSecondaryClOrdID) != tc.secondary || field(t, m, tagLastQty) != tc.lastQty {
				t.Fatalf("got 150=%s 39=%s 526=%s 32=%s", field(t, m, tagExecType), field(t, m, tagOrdStatus),
					field(t, m, tagSecondaryClOrdID), field(t, m, tagLastQty))
			}
			if m.Header.Has(tagDeliverToComp) || m.Body.Has(tagAccount) || m.Body.Has(tagOrdType) {
				t.Fatal("oneZero-only fields in an FXCubic report")
			}
		})
	}
}

// Reports sent just before a drop are held again (they may never have left
// the machine); older ones are not. Demotion clears everything held.
func TestFXCubicHoldQueueResendWindow(t *testing.T) {
	var q holdQueue
	q.init()
	t0 := time.Now()
	q.up["s"] = true
	q.sent("s", orders.ExecReport{ExecID: "old"}, t0.Add(-time.Minute))
	q.sent("s", orders.ExecReport{ExecID: "recent"}, t0.Add(-2*time.Second))
	q.held["s"] = nil
	if n := q.down("s", 10*time.Second, t0); n != 1 {
		t.Fatalf("re-held %d, want 1", n)
	}
	q.held["s"] = append(q.held["s"], orders.ExecReport{ExecID: "while-down"})
	if got := q.held["s"]; len(got) != 2 || got[0].ExecID != "recent" || got[1].ExecID != "while-down" {
		t.Fatalf("held = %+v", got)
	}
	q.clear()
	if len(q.held) != 0 || len(q.recent) != 0 {
		t.Fatal("clear left reports")
	}
	d := Dialect{Name: "fxcubic", HeartBtInt: 30}
	if d.resendWindow() != 65*time.Second {
		t.Fatalf("default window = %s", d.resendWindow())
	}
}
