package fixserver

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/quickfixgo/quickfix"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// FIX tags used on the Trade session.
const (
	tagAccount        quickfix.Tag = 1
	tagAvgPx          quickfix.Tag = 6
	tagClOrdID        quickfix.Tag = 11
	tagCumQty         quickfix.Tag = 14
	tagExecID         quickfix.Tag = 17
	tagExecInst       quickfix.Tag = 18
	tagLastPx         quickfix.Tag = 31
	tagLastQty        quickfix.Tag = 32
	tagOrigClOrdID    quickfix.Tag = 41
	tagPossResend     quickfix.Tag = 97
	tagPossDupFlag    quickfix.Tag = 43
	tagCxlRejReason   quickfix.Tag = 102
	tagCxlRejRespTo   quickfix.Tag = 434
	tagOrderID        quickfix.Tag = 37
	tagOrderQty       quickfix.Tag = 38
	tagOrdStatus      quickfix.Tag = 39
	tagOrdType        quickfix.Tag = 40
	tagPrice          quickfix.Tag = 44
	tagSide           quickfix.Tag = 54
	tagTimeInForce    quickfix.Tag = 59
	tagTransactTime   quickfix.Tag = 60
	tagOnBehalfOfComp quickfix.Tag = 115
	tagDeliverToComp  quickfix.Tag = 128
	tagExecType       quickfix.Tag = 150
	tagLeavesQty      quickfix.Tag = 151
)

// OrderSink accepts Trade-session requests (the order router).
type OrderSink interface {
	Submit(orders.NewOrder)
	Cancel(orders.CancelRequest)
	Replace(orders.ReplaceRequest)
	Status(orders.StatusRequest)
}

// TradeHandler serves NewOrderSingle (D), OrderCancelRequest (F),
// OrderCancelReplaceRequest (G) and OrderStatusRequest (H) on the Trade
// session, and sends ExecutionReports (8) and OrderCancelRejects (9).
type TradeHandler struct {
	Orders OrderSink
	Log    *slog.Logger

	roleOf     func(quickfix.SessionID) string
	dialectOf  func(quickfix.SessionID) Dialect
	sessionsOf func(string) []quickfix.SessionID
	sessions   sessionIndex
	hold       holdQueue    // FXCubic sessions: reports held while down
	up         atomic.Int32 // logged-on trade sessions
	upIDs      syncMap[string, bool]
}

// Register implements Handler.
func (h *TradeHandler) Register(r *quickfix.MessageRouter, beginString string) {
	r.AddRoute(beginString, "D", h.onNewOrderSingle)
	if beginString == "FIX.4.3" {
		return // FXCubic dialect: no cancel, amend or status requests
	}
	r.AddRoute(beginString, "F", h.onCancel)
	r.AddRoute(beginString, "G", h.onReplace)
	r.AddRoute(beginString, "H", h.onStatus)
}

// SetDialectLookup implements DialectAware.
func (h *TradeHandler) SetDialectLookup(f func(quickfix.SessionID) Dialect) { h.dialectOf = f }

func (h *TradeHandler) dialect(id quickfix.SessionID) Dialect {
	if h.dialectOf == nil {
		return Dialect{}
	}
	return h.dialectOf(id)
}

// HeldReportsDropped counts reports dropped because a down FXCubic
// session's hold queue was full (alerted; each is still in the journal and
// the order trace).
func (h *TradeHandler) HeldReportsDropped() uint64 {
	h.hold.mu.Lock()
	defer h.hold.mu.Unlock()
	return h.hold.dropped
}

// SetRoleLookup implements RoleAware.
func (h *TradeHandler) SetRoleLookup(f func(quickfix.SessionID) string) { h.roleOf = f }

// SetSessions implements SessionsAware: reports can go to a configured
// Trade session before it has logged on (after a failover); they are stored
// and recovered by the Hub's ResendRequest.
func (h *TradeHandler) SetSessions(f func(string) []quickfix.SessionID) { h.sessionsOf = f }

func (h *TradeHandler) session(name string) (quickfix.SessionID, bool) {
	if id, ok := h.sessions.m.Load(name); ok {
		return id, true
	}
	if h.sessionsOf != nil {
		for _, id := range h.sessionsOf("trade") {
			if id.String() == name {
				h.sessions.m.Store(name, id)
				return id, true
			}
		}
	}
	return quickfix.SessionID{}, false
}

// OnLogon implements LogonObserver.
func (h *TradeHandler) OnLogon(id quickfix.SessionID) {
	if h.roleOf != nil && h.roleOf(id) != "trade" {
		return
	}
	h.sessions.m.Store(id.String(), id)
	if up, _ := h.upIDs.Load(id.String()); !up {
		h.upIDs.Store(id.String(), true)
		h.up.Add(1)
	}
	if d := h.dialect(id); d.IsFXCubic() {
		// Sequence numbers were just reset: send what was held while the
		// session was down, flagged PossResend, in order.
		h.hold.mu.Lock()
		h.hold.init()
		h.hold.up[id.String()] = true
		held := h.hold.held[id.String()]
		delete(h.hold.held, id.String())
		for _, r := range held {
			r.PossResend = true
			if err := quickfix.SendToTarget(fxcubicExecReport(r, d), id); err != nil {
				h.log().Error("send held execution report failed", "err", err, "clOrdId", r.ClOrdID, "execId", r.ExecID)
			}
			h.hold.sent(id.String(), r, time.Now())
		}
		h.hold.mu.Unlock()
		if len(held) > 0 {
			h.log().Warn("sent execution reports held while the session was down", "session", id.String(), "count", len(held))
		}
	}
}

// OnLogout implements LogoutObserver.
func (h *TradeHandler) OnLogout(id quickfix.SessionID) {
	if up, _ := h.upIDs.Load(id.String()); up {
		h.upIDs.Store(id.String(), false)
		h.up.Add(-1)
	}
	h.hold.mu.Lock()
	h.hold.init()
	n := h.hold.down(id.String(), h.dialect(id).resendWindow(), time.Now())
	h.hold.mu.Unlock()
	if n > 0 {
		h.log().Warn("session dropped: reports sent just before will be sent again after Logon (PossResend)", "session", id.String(), "count", n)
	}
}

// DropHeld forgets reports held for down FXCubic sessions (the node is no
// longer active; the journal decides what the next active node resends).
func (h *TradeHandler) DropHeld() { h.hold.clear() }

// Up reports whether a Trade session is logged on (drives Cancel All After).
func (h *TradeHandler) Up() bool { return h.up.Load() > 0 }

func (h *TradeHandler) accept(id quickfix.SessionID) bool {
	if h.roleOf != nil && h.roleOf(id) != "trade" {
		return false
	}
	h.sessions.m.Store(id.String(), id)
	return true
}

func (h *TradeHandler) onNewOrderSingle(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if !h.accept(id) {
		return quickfix.UnsupportedMessageType()
	}

	n := orders.NewOrder{Session: id.String(), Received: time.Now()}
	var err quickfix.MessageRejectError
	if n.ClOrdID, err = msg.Body.GetString(tagClOrdID); err != nil {
		return err
	}
	if n.Symbol, err = msg.Body.GetString(tagSymbol); err != nil {
		return err
	}
	side, err := msg.Body.GetString(tagSide)
	if err != nil {
		return err
	}
	ordType, err := msg.Body.GetString(tagOrdType)
	if err != nil {
		return err
	}
	qty, err := msg.Body.GetString(tagOrderQty)
	if err != nil {
		return err
	}
	n.Side, n.OrdType = side[0], ordType[0]
	if n.Qty, err = parseDec(qty, tagOrderQty); err != nil {
		return err
	}
	if px, e := msg.Body.GetString(tagPrice); e == nil {
		if n.Price, err = parseDec(px, tagPrice); err != nil {
			return err
		}
	}
	if tif, e := msg.Body.GetString(tagTimeInForce); e == nil && tif != "" {
		n.TIF = tif[0]
	}
	n.ExecInst, _ = msg.Body.GetString(tagExecInst)
	n.Account, _ = msg.Body.GetString(tagAccount)
	n.OnBehalfOf, _ = msg.Header.GetString(tagOnBehalfOfComp)
	n.PossDup = possDup(msg)
	if d := h.dialect(id); d.IsFXCubic() {
		n.Symbol = d.ToHub(n.Symbol)
		fxcubicOrder(&n, msg, d)
	}
	h.Orders.Submit(n)
	return nil
}

func (h *TradeHandler) onCancel(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if !h.accept(id) {
		return quickfix.UnsupportedMessageType()
	}
	c := orders.CancelRequest{Session: id.String()}
	var err quickfix.MessageRejectError
	if c.ClOrdID, err = msg.Body.GetString(tagClOrdID); err != nil {
		return err
	}
	if c.OrigClOrdID, err = msg.Body.GetString(tagOrigClOrdID); err != nil {
		return err
	}
	c.Symbol, _ = msg.Body.GetString(tagSymbol)
	if side, e := msg.Body.GetString(tagSide); e == nil && side != "" {
		c.Side = side[0]
	}
	c.Account, _ = msg.Body.GetString(tagAccount)
	c.OnBehalfOf, _ = msg.Header.GetString(tagOnBehalfOfComp)
	c.PossDup = possDup(msg)
	h.Orders.Cancel(c)
	return nil
}

func (h *TradeHandler) onReplace(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if !h.accept(id) {
		return quickfix.UnsupportedMessageType()
	}
	q := orders.ReplaceRequest{Session: id.String()}
	var err quickfix.MessageRejectError
	if q.ClOrdID, err = msg.Body.GetString(tagClOrdID); err != nil {
		return err
	}
	if q.OrigClOrdID, err = msg.Body.GetString(tagOrigClOrdID); err != nil {
		return err
	}
	if q.Symbol, err = msg.Body.GetString(tagSymbol); err != nil {
		return err
	}
	side, err := msg.Body.GetString(tagSide)
	if err != nil {
		return err
	}
	q.Side = side[0]
	qty, err := msg.Body.GetString(tagOrderQty)
	if err != nil {
		return err
	}
	if q.Qty, err = parseDec(qty, tagOrderQty); err != nil {
		return err
	}
	if ot, e := msg.Body.GetString(tagOrdType); e == nil && ot != "" {
		q.OrdType = ot[0]
	}
	if px, e := msg.Body.GetString(tagPrice); e == nil {
		if q.Price, err = parseDec(px, tagPrice); err != nil {
			return err
		}
	}
	if tif, e := msg.Body.GetString(tagTimeInForce); e == nil && tif != "" {
		q.TIF = tif[0]
	}
	q.Account, _ = msg.Body.GetString(tagAccount)
	q.OnBehalfOf, _ = msg.Header.GetString(tagOnBehalfOfComp)
	q.PossDup = possDup(msg)
	h.Orders.Replace(q)
	return nil
}

func (h *TradeHandler) onStatus(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if !h.accept(id) {
		return quickfix.UnsupportedMessageType()
	}
	s := orders.StatusRequest{Session: id.String()}
	var err quickfix.MessageRejectError
	if s.ClOrdID, err = msg.Body.GetString(tagClOrdID); err != nil {
		return err
	}
	s.Symbol, _ = msg.Body.GetString(tagSymbol)
	if side, e := msg.Body.GetString(tagSide); e == nil && side != "" {
		s.Side = side[0]
	}
	s.OnBehalfOf, _ = msg.Header.GetString(tagOnBehalfOfComp)
	h.Orders.Status(s)
	return nil
}

func possDup(msg *quickfix.Message) bool {
	pd, err := msg.Header.GetString(tagPossDupFlag)
	return err == nil && pd == "Y"
}

func parseDec(s string, tag quickfix.Tag) (decimal.Decimal, quickfix.MessageRejectError) {
	v, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, quickfix.IncorrectDataFormatForValue(tag)
	}
	return v, nil
}

// Report sends an ExecutionReport (8) to the order's Trade session.
func (h *TradeHandler) Report(r orders.ExecReport) {
	id, ok := h.session(r.Session)
	if !ok {
		h.log().Error("execution report for unknown session", "session", r.Session, "clOrdId", r.ClOrdID)
		return
	}
	if d := h.dialect(id); d.IsFXCubic() {
		h.hold.mu.Lock()
		defer h.hold.mu.Unlock()
		h.hold.init()
		if !h.hold.up[id.String()] {
			if len(h.hold.held[id.String()]) >= d.FXCubic.HoldReports {
				h.hold.dropped++
				h.log().Error("REPORT NOT HELD: hold queue full for a down FXCubic session", "session", id.String(),
					"clOrdId", r.ClOrdID, "execId", r.ExecID, "ordStatus", string(r.OrdStatus))
				return
			}
			h.hold.held[id.String()] = append(h.hold.held[id.String()], r)
			return
		}
		if err := quickfix.SendToTarget(fxcubicExecReport(r, d), id); err != nil {
			h.log().Error("send execution report failed", "err", err, "clOrdId", r.ClOrdID, "execId", r.ExecID)
		}
		h.hold.sent(id.String(), r, time.Now())
		return
	}
	// If the session is down the message is stored with its sequence
	// number; the Hub recovers it with a ResendRequest on its next Logon.
	if err := quickfix.SendToTarget(execReportMsg(r), id); err != nil {
		h.log().Error("send execution report failed", "err", err, "clOrdId", r.ClOrdID, "execId", r.ExecID)
	}
}

// CancelReject sends an OrderCancelReject (9).
func (h *TradeHandler) CancelReject(c orders.CancelReject) {
	id, ok := h.session(c.Session)
	if !ok {
		h.log().Error("cancel reject for unknown session", "session", c.Session, "clOrdId", c.ClOrdID)
		return
	}
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "9")
	if c.OnBehalfOf != "" {
		m.Header.SetString(tagDeliverToComp, c.OnBehalfOf)
	}
	m.Body.SetString(tagOrderID, c.OrderID)
	m.Body.SetString(tagClOrdID, c.ClOrdID)
	m.Body.SetString(tagOrigClOrdID, c.OrigClOrdID)
	m.Body.SetString(tagOrdStatus, string(c.OrdStatus))
	m.Body.SetString(tagCxlRejRespTo, string(c.ResponseTo))
	m.Body.SetInt(tagCxlRejReason, c.Reason)
	if c.Text != "" {
		m.Body.SetString(tagText, c.Text)
	}
	if c.Account != "" {
		m.Body.SetString(tagAccount, c.Account)
	}
	m.Body.SetString(tagTransactTime, c.TransactTime.UTC().Format("20060102-15:04:05.000"))
	if err := quickfix.SendToTarget(m, id); err != nil {
		h.log().Error("send cancel reject failed", "err", err, "clOrdId", c.ClOrdID)
	}
}

// execReportMsg builds an ExecutionReport (8).
func execReportMsg(r orders.ExecReport) *quickfix.Message {
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "8")
	if r.OnBehalfOf != "" {
		m.Header.SetString(tagDeliverToComp, r.OnBehalfOf)
	}
	if r.PossResend {
		m.Header.SetString(tagPossResend, "Y")
	}
	m.Body.SetString(tagOrderID, r.OrderID)
	m.Body.SetString(tagClOrdID, r.ClOrdID)
	if r.OrigClOrdID != "" {
		m.Body.SetString(tagOrigClOrdID, r.OrigClOrdID)
	}
	m.Body.SetString(tagExecID, r.ExecID)
	m.Body.SetString(tagExecType, string(r.ExecType))
	m.Body.SetString(tagOrdStatus, string(r.OrdStatus))
	m.Body.SetString(tagSymbol, r.Symbol)
	if r.Side != 0 {
		m.Body.SetString(tagSide, string(r.Side))
	}
	m.Body.SetString(tagOrderQty, r.OrderQty)
	if r.OrdType != 0 {
		m.Body.SetString(tagOrdType, string(r.OrdType))
	}
	if r.TIF != 0 {
		m.Body.SetString(tagTimeInForce, string(r.TIF))
	}
	if r.Price != "" {
		m.Body.SetString(tagPrice, r.Price)
	}
	m.Body.SetString(tagCumQty, r.CumQty)
	m.Body.SetString(tagLeavesQty, r.LeavesQty)
	m.Body.SetString(tagAvgPx, r.AvgPx)
	if r.LastQty != "" {
		m.Body.SetString(tagLastQty, r.LastQty)
		m.Body.SetString(tagLastPx, r.LastPx)
	}
	if r.Text != "" {
		m.Body.SetString(tagText, r.Text)
	}
	if r.Account != "" {
		m.Body.SetString(tagAccount, r.Account)
	}
	m.Body.SetString(tagTransactTime, r.TransactTime.UTC().Format("20060102-15:04:05.000"))
	return m
}

func (h *TradeHandler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
