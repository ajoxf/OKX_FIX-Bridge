package fixserver

import (
	"log/slog"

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

// OrderSink accepts new orders (the order router).
type OrderSink interface {
	Submit(orders.NewOrder)
}

// TradeHandler serves NewOrderSingle (D) on the Trade session and sends
// ExecutionReports (8). It implements orders.Reporter.
type TradeHandler struct {
	Orders OrderSink
	Log    *slog.Logger

	roleOf   func(quickfix.SessionID) string
	sessions sessionIndex
}

// Register implements Handler.
func (h *TradeHandler) Register(r *quickfix.MessageRouter, beginString string) {
	r.AddRoute(beginString, "D", h.onNewOrderSingle)
}

// SetRoleLookup implements RoleAware.
func (h *TradeHandler) SetRoleLookup(f func(quickfix.SessionID) string) { h.roleOf = f }

func (h *TradeHandler) onNewOrderSingle(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if h.roleOf != nil && h.roleOf(id) != "trade" {
		return quickfix.UnsupportedMessageType()
	}
	h.sessions.m.Store(id.String(), id)

	n := orders.NewOrder{Session: id.String()}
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
	h.Orders.Submit(n)
	return nil
}

func parseDec(s string, tag quickfix.Tag) (decimal.Decimal, quickfix.MessageRejectError) {
	v, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, quickfix.IncorrectDataFormatForValue(tag)
	}
	return v, nil
}

// Report implements orders.Reporter.
func (h *TradeHandler) Report(r orders.ExecReport) {
	id, ok := h.sessions.m.Load(r.Session)
	if !ok {
		h.log().Error("execution report for unknown session", "session", r.Session, "clOrdId", r.ClOrdID)
		return
	}
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "8")
	if r.OnBehalfOf != "" {
		m.Header.SetString(tagDeliverToComp, r.OnBehalfOf)
	}
	m.Body.SetString(tagOrderID, r.OrderID)
	m.Body.SetString(tagClOrdID, r.ClOrdID)
	m.Body.SetString(tagExecID, r.ExecID)
	m.Body.SetString(tagExecType, string(r.ExecType))
	m.Body.SetString(tagOrdStatus, string(r.OrdStatus))
	m.Body.SetString(tagSymbol, r.Symbol)
	m.Body.SetString(tagSide, string(r.Side))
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
	if err := quickfix.SendToTarget(m, id); err != nil {
		// Not delivered (e.g. session down). Reconciliation and resend on
		// reconnect are milestone 5; until then this is logged loudly.
		h.log().Error("send execution report failed", "err", err, "clOrdId", r.ClOrdID, "execId", r.ExecID)
	}
}

func (h *TradeHandler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
