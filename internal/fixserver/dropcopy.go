package fixserver

import (
	"log/slog"
	"strings"

	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// Custom drop copy tags (user-defined range). Placeholders until the oneZero
// spec says otherwise; see docs/DEVIATIONS.md.
const (
	// TagUnexplained = Y marks an OKX fill the bridge did not send (manual
	// trade, liquidation, ADL, or an order from before a restart).
	TagUnexplained quickfix.Tag = 20001
	// TagOKXAccount carries the OKX sub-account of an unexplained fill.
	TagOKXAccount quickfix.Tag = 20002
)

// DropCopyHandler mirrors every ExecutionReport to the logged-on DROPCOPY
// sessions, and reports unexplained OKX fills there. The session is
// read-only: it accepts no application messages.
type DropCopyHandler struct {
	Log *slog.Logger

	// sessionsOf lists the configured sessions of a role. Messages for a
	// drop copy session that is down are stored with their sequence numbers
	// and recovered by the counterparty's ResendRequest on its next Logon.
	sessionsOf func(role string) []quickfix.SessionID
}

// Register implements Handler (no inbound routes: read-only session).
func (h *DropCopyHandler) Register(*quickfix.MessageRouter, string) {}

// SetSessions implements SessionsAware.
func (h *DropCopyHandler) SetSessions(f func(role string) []quickfix.SessionID) { h.sessionsOf = f }

func (h *DropCopyHandler) send(m func() *quickfix.Message) {
	if h.sessionsOf == nil {
		return
	}
	for _, id := range h.sessionsOf("dropcopy") {
		if err := quickfix.SendToTarget(m(), id); err != nil {
			h.log().Error("drop copy send failed", "err", err)
		}
	}
}

// Mirror copies an ExecutionReport to the drop copy.
func (h *DropCopyHandler) Mirror(r orders.ExecReport) {
	h.send(func() *quickfix.Message { return execReportMsg(r) })
}

// Unexplained reports an OKX fill the bridge did not cause.
func (h *DropCopyHandler) Unexplained(u orders.UnexplainedFill) {
	h.send(func() *quickfix.Message {
		r := orders.ExecReport{
			ClOrdID: "OKX-" + u.TradeID, OrderID: nz(u.OrdID), ExecID: "U-" + u.Account + "-" + u.InstID + "-" + u.TradeID,
			ExecType: orders.ExecTrade, OrdStatus: orders.StatusFilled, Symbol: u.Symbol, Side: u.Side,
			OrderQty: u.Qty, CumQty: u.Qty, LeavesQty: "0", AvgPx: u.Px, LastPx: u.Px, LastQty: u.Qty,
			Text:         strings.TrimSpace("unexplained OKX fill (not sent by the bridge) " + u.ClOrdID),
			TransactTime: u.Time,
		}
		m := execReportMsg(r)
		m.Body.SetString(TagUnexplained, "Y")
		m.Body.SetString(TagOKXAccount, u.Account)
		return m
	})
}

func nz(s string) string {
	if s == "" {
		return "NONE"
	}
	return s
}

func (h *DropCopyHandler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
