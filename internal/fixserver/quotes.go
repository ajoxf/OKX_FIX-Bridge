package fixserver

import (
	"errors"
	"log/slog"

	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/marketdata"
)

// FIX tags used on the Quote session.
const (
	tagText               quickfix.Tag = 58
	tagSymbol             quickfix.Tag = 55
	tagMDReqID            quickfix.Tag = 262
	tagSubscriptionReqTyp quickfix.Tag = 263
	tagMarketDepth        quickfix.Tag = 264
	tagNoMDEntryTypes     quickfix.Tag = 267
	tagMDEntryType        quickfix.Tag = 269
	tagNoMDEntries        quickfix.Tag = 268
	tagMDEntryPx          quickfix.Tag = 270
	tagMDEntrySize        quickfix.Tag = 271
	tagMDEntryPositionNo  quickfix.Tag = 290
	tagMDReqRejReason     quickfix.Tag = 281
	tagNoRelatedSym       quickfix.Tag = 146
	tagMDUpdateType       quickfix.Tag = 265
)

// MarketDataRequestReject reasons (281).
const (
	rejUnknownSymbol       = "0"
	rejDuplicateMDReqID    = "1"
	rejUnsupportedSubType  = "4"
	rejUnsupportedMDUpdate = "7"
)

// QuoteHandler serves MarketDataRequest (V) on the Quote session and sends
// MarketDataSnapshotFullRefresh (W) for every snapshot from the engine.
type QuoteHandler struct {
	Engine *marketdata.Engine
	Log    *slog.Logger

	roleOf    func(quickfix.SessionID) string
	dialectOf func(quickfix.SessionID) Dialect

	sessions sessionIndex
}

// SetDialectLookup implements DialectAware.
func (h *QuoteHandler) SetDialectLookup(f func(quickfix.SessionID) Dialect) { h.dialectOf = f }

func (h *QuoteHandler) dialect(id quickfix.SessionID) Dialect {
	if h.dialectOf == nil {
		return Dialect{}
	}
	return h.dialectOf(id)
}

// sessionIndex maps SessionID.String() back to a SessionID for sending.
type sessionIndex struct {
	m syncMap[string, quickfix.SessionID]
}

// Register implements Handler.
func (h *QuoteHandler) Register(r *quickfix.MessageRouter, beginString string) {
	r.AddRoute(beginString, "V", h.onMarketDataRequest)
}

// SetRoleLookup is called by the server so the handler can tell sessions apart.
func (h *QuoteHandler) SetRoleLookup(f func(quickfix.SessionID) string) { h.roleOf = f }

func (h *QuoteHandler) isQuote(id quickfix.SessionID) bool {
	return h.roleOf == nil || h.roleOf(id) == "quote"
}

// OnLogout drops the session's subscriptions (Handler lifecycle hook).
func (h *QuoteHandler) OnLogout(id quickfix.SessionID) {
	if h.isQuote(id) {
		h.Engine.DropSession(id.String())
	}
}

func (h *QuoteHandler) onMarketDataRequest(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if !h.isQuote(id) {
		return quickfix.UnsupportedMessageType()
	}
	h.sessions.m.Store(id.String(), id)

	reqID, err := msg.Body.GetString(tagMDReqID)
	if err != nil {
		return err
	}
	subType, err := msg.Body.GetString(tagSubscriptionReqTyp)
	if err != nil {
		return err
	}
	depth, _ := msg.Body.GetInt(tagMarketDepth) // 0 = full book (capped by config)

	if subType == "2" { // disable previous snapshot + update request
		if !h.Engine.Unsubscribe(id.String(), reqID) {
			h.reject(id, reqID, rejUnknownSymbol, "no active subscription for MDReqID")
		}
		return nil
	}
	if subType != "1" && subType != "0" {
		h.reject(id, reqID, rejUnsupportedSubType, "unsupported SubscriptionRequestType "+subType)
		return nil
	}
	if ut, err := msg.Body.GetString(tagMDUpdateType); err == nil && ut != "0" {
		h.reject(id, reqID, rejUnsupportedMDUpdate, "only full refresh (MDUpdateType 0) is supported")
		return nil
	}

	syms := quickfix.NewRepeatingGroup(tagNoRelatedSym, quickfix.GroupTemplate{quickfix.GroupElement(tagSymbol)})
	if err := msg.Body.GetGroup(syms); err != nil {
		return err
	}
	for i := 0; i < syms.Len(); i++ {
		sym, err := syms.Get(i).GetString(tagSymbol)
		if err != nil {
			return err
		}
		sub := marketdata.Subscription{Session: id.String(), MDReqID: reqID, HubSymbol: h.dialect(id).ToHub(sym), Depth: depth}
		if subType == "0" {
			// Snapshot only: subscribe, the engine sends the current book at
			// once, then drop the subscription.
			if err := h.Engine.Subscribe(sub); err != nil {
				h.rejectFor(id, reqID, err)
				continue
			}
			h.Engine.Unsubscribe(sub.Session, sub.MDReqID)
			continue
		}
		if err := h.Engine.Subscribe(sub); err != nil {
			h.rejectFor(id, reqID, err)
		}
	}
	return nil
}

func (h *QuoteHandler) rejectFor(id quickfix.SessionID, reqID string, err error) {
	switch {
	case errors.Is(err, marketdata.ErrDuplicateReq):
		h.reject(id, reqID, rejDuplicateMDReqID, err.Error())
	default:
		h.reject(id, reqID, rejUnknownSymbol, err.Error())
	}
}

func (h *QuoteHandler) reject(id quickfix.SessionID, reqID, reason, text string) {
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "Y")
	m.Body.SetString(tagMDReqID, reqID)
	m.Body.SetString(tagMDReqRejReason, reason)
	m.Body.SetString(tagText, text)
	if err := quickfix.SendToTarget(m, id); err != nil {
		h.log().Error("send MarketDataRequestReject failed", "err", err)
	}
}

// Publish implements marketdata.Sink: one W per snapshot. A stale snapshot
// is sent with NoMDEntries=0 so the Hub stops using the price.
func (h *QuoteHandler) Publish(sub marketdata.Subscription, snap marketdata.Snapshot) {
	id, ok := h.sessions.m.Load(sub.Session)
	if !ok {
		return
	}
	m := quickfix.NewMessage()
	m.Header.SetString(tagMsgType, "W")
	m.Body.SetString(tagMDReqID, sub.MDReqID)
	m.Body.SetString(tagSymbol, h.dialect(id).FromHub(snap.HubSymbol))
	g := quickfix.NewRepeatingGroup(tagNoMDEntries, quickfix.GroupTemplate{
		quickfix.GroupElement(tagMDEntryType), quickfix.GroupElement(tagMDEntryPx),
		quickfix.GroupElement(tagMDEntrySize), quickfix.GroupElement(tagMDEntryPositionNo),
	})
	add := func(typ string, es []marketdata.Entry) {
		for i, e := range es {
			r := g.Add()
			r.SetString(tagMDEntryType, typ)
			r.SetString(tagMDEntryPx, e.Px)
			r.SetString(tagMDEntrySize, e.Qty)
			r.SetInt(tagMDEntryPositionNo, i+1)
		}
	}
	add("0", snap.Bids)
	add("1", snap.Asks)
	if g.Len() > 0 {
		m.Body.SetGroup(g)
	} else {
		m.Body.SetInt(tagNoMDEntries, 0)
	}
	if err := quickfix.SendToTarget(m, id); err != nil {
		h.log().Warn("send MarketDataSnapshot failed", "err", err, "symbol", snap.HubSymbol)
	}
}

func (h *QuoteHandler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
