package fixserver

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// FXCubic dialect (FXCubic FIX API v1.2.2, FIX 4.3). Differences from the
// oneZero dialect, all handled here so the order router stays the same:
//
//   - NewOrderSingle carries ClOrdLinkID (583) "account-ticket-group";
//     the account is the client for risk and routing, the group selects
//     group limits. No OnBehalfOfCompID (115).
//   - Only Immediate-or-Cancel; there is no partial-fill or cancelled
//     status, so orders go to OKX as fill-or-kill (orders.NewOrder
//     AllOrNothing) and every order ends Filled or Rejected.
//   - No cancel, amend or status requests (35=F/G/H are not routed).
//   - Sequence numbers reset at every Logon, so FXCubic cannot recover a
//     missed report with a ResendRequest: reports for a session that is
//     down are held and sent after its next Logon, flagged PossResend.

const (
	tagClOrdLinkID      quickfix.Tag = 583
	tagSecondaryClOrdID quickfix.Tag = 526
)

// LinkID is a parsed ClOrdLinkID (583).
type LinkID struct {
	Account, Ticket, Group string
}

// ParseLinkID parses "account-ticket-group" (FXCubic: account and ticket are
// numbers; all three are always present, with defaults if unused). The
// group may itself contain '-'.
func ParseLinkID(s string) (LinkID, error) {
	parts := strings.SplitN(s, "-", 3)
	if len(parts) != 3 || parts[2] == "" || !digits(parts[0]) || !digits(parts[1]) {
		return LinkID{}, fmt.Errorf("ClOrdLinkID (583) %q is not account-ticket-group with numeric account and ticket", s)
	}
	return LinkID{Account: parts[0], Ticket: parts[1], Group: parts[2]}, nil
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// fxcubicOrder fills the dialect-specific fields of a NewOrderSingle.
func fxcubicOrder(n *orders.NewOrder, msg *quickfix.Message, d Dialect) {
	n.AllOrNothing = true
	n.OnBehalfOf = "" // 115 is not part of the FXCubic API
	raw, err := msg.Body.GetString(tagClOrdLinkID)
	switch {
	case err == nil && raw != "":
		n.LinkID = raw
		l, perr := ParseLinkID(raw)
		if perr != nil {
			n.RejectText = perr.Error()
			return
		}
		n.OnBehalfOf, n.Group = l.Account, l.Group
	case d.FXCubic.RequireLinkID:
		n.RejectText = "ClOrdLinkID (583) is required"
	default:
		n.OnBehalfOf = n.Account // tag 1, if FXCubic sends it; else the defaults bucket
	}
}

// fxcubicExecReport builds an ExecutionReport in the FXCubic dialect.
func fxcubicExecReport(r orders.ExecReport, d Dialect) *quickfix.Message {
	execType, status := r.ExecType, r.OrdStatus
	switch {
	case execType == orders.ExecTrade:
		execType = d.FXCubic.FillExecType[0]
	case execType == orders.ExecCanceled && (r.CumQty == "" || r.CumQty == "0"):
		// A fill-or-kill that OKX could not fill in full: FXCubic has no
		// cancelled status; nothing was filled, so it is Rejected.
		execType, status = orders.ExecRejected, orders.StatusRejected
	}
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "8")
	if r.PossResend {
		m.Header.SetString(tagPossResend, "Y")
	}
	m.Body.SetString(tagOrderID, r.OrderID)
	m.Body.SetString(tagClOrdID, r.ClOrdID)
	m.Body.SetString(tagExecID, r.ExecID)
	m.Body.SetString(tagExecType, string(execType))
	m.Body.SetString(tagOrdStatus, string(status))
	m.Body.SetString(tagSymbol, d.FromHub(r.Symbol))
	if r.Side != 0 {
		m.Body.SetString(tagSide, string(r.Side))
	}
	m.Body.SetString(tagOrderQty, r.OrderQty)
	if r.Price != "" {
		m.Body.SetString(tagPrice, r.Price)
	}
	if r.LastQty != "" {
		m.Body.SetString(tagLastQty, r.LastQty)
		m.Body.SetString(tagLastPx, r.LastPx)
	}
	m.Body.SetString(tagLeavesQty, r.LeavesQty)
	m.Body.SetString(tagCumQty, r.CumQty)
	m.Body.SetString(tagAvgPx, r.AvgPx)
	if r.Text != "" {
		m.Body.SetString(tagText, r.Text)
	}
	if r.LinkID != "" && d.FXCubic.EchoLinkIDOn() {
		m.Body.SetString(tagSecondaryClOrdID, r.LinkID)
	}
	m.Body.SetString(tagTransactTime, r.TransactTime.UTC().Format("20060102-15:04:05.000"))
	return m
}

// holdQueue keeps reports for FXCubic Trade sessions that are down.
type holdQueue struct {
	mu      sync.Mutex
	up      map[string]bool
	held    map[string][]orders.ExecReport
	recent  map[string][]sentReport // last reports sent, for the resend window
	dropped uint64
}

type sentReport struct {
	at time.Time
	r  orders.ExecReport
}

// maxRecent bounds the per-session list of recently sent reports.
const maxRecent = 4096

func (q *holdQueue) init() {
	if q.up == nil {
		q.up, q.held, q.recent = map[string]bool{}, map[string][]orders.ExecReport{}, map[string][]sentReport{}
	}
}

// sent records a report written to a session (lock held).
func (q *holdQueue) sent(session string, r orders.ExecReport, now time.Time) {
	rs := append(q.recent[session], sentReport{at: now, r: r})
	if len(rs) > maxRecent {
		rs = rs[len(rs)-maxRecent:]
	}
	q.recent[session] = rs
}

// down marks a session down and re-holds the reports sent to it within w
// before now, ahead of anything held since (lock held).
func (q *holdQueue) down(session string, w time.Duration, now time.Time) int {
	q.up[session] = false
	var again []orders.ExecReport
	if w > 0 {
		for _, s := range q.recent[session] {
			if now.Sub(s.at) <= w {
				again = append(again, s.r)
			}
		}
	}
	delete(q.recent, session)
	if len(again) > 0 {
		q.held[session] = append(again, q.held[session]...)
	}
	return len(again)
}

// clear forgets everything held (the node is no longer active: in lease
// mode the journal, not this memory, decides what is resent).
func (q *holdQueue) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.held, q.recent = map[string][]orders.ExecReport{}, map[string][]sentReport{}
}
