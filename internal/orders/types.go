// Package orders routes Hub orders (Trade session) to OKX and turns OKX
// acknowledgements and orders-channel pushes into FIX execution reports.
//
// One goroutine (Router.Run) owns every order; FIX and WebSocket callbacks
// only enqueue events, so there is no shared mutable order state. The queue
// is bounded: when it is full a new order is rejected, never buffered.
//
// Rules (see CLAUDE.md): never guess a fill, never re-price or resend, never
// round a size or price silently. An order whose acknowledgement is lost is
// resolved by clOrdId lookup; if OKX has no record after the lookup window it
// is reported Rejected.
package orders

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// FIX enumerations used in reports.
const (
	ExecNew      = '0'
	ExecCanceled = '4'
	ExecReplaced = '5'
	ExecRejected = '8'
	ExecTrade    = 'F'
	ExecStatus   = 'I'

	StatusNew      = '0'
	StatusPartial  = '1'
	StatusFilled   = '2'
	StatusCanceled = '4'
	StatusRejected = '8'

	SideBuy  = '1'
	SideSell = '2'

	OrdTypeMarket = '1'
	OrdTypeLimit  = '2'
	TIFIOC        = '3'

	// CxlRejResponseTo (434)
	RespToCancel  = '1'
	RespToReplace = '2'

	// CxlRejReason (102)
	CxlTooLate      = 0
	CxlUnknownOrder = 1
	CxlPending      = 3
	CxlDuplicateID  = 6
	CxlOther        = 99
)

// NewOrder is a parsed NewOrderSingle (35=D).
type NewOrder struct {
	Session    string // FIX session ID string
	OnBehalfOf string // tag 115, echoed as DeliverToCompID (128)
	Account    string // tag 1
	ClOrdID    string // tag 11
	Symbol     string // tag 55, Hub symbol
	Side       byte   // tag 54
	OrdType    byte   // tag 40
	TIF        byte   // tag 59 (0 when absent)
	ExecInst   string // tag 18
	Qty        decimal.Decimal
	Price      decimal.Decimal // zero for market
	Received   time.Time
	PossDup    bool // header 43=Y: a resend of a message the Hub sent before

	// Client identity for risk and routing is OnBehalfOf. On FXCubic
	// sessions the FIX layer sets it to the account part of ClOrdLinkID.
	LinkID string // tag 583 as received (FXCubic: account-ticket-group)
	Group  string // client group (FXCubic: group part of 583) for group limits
	// AllOrNothing: the counterparty has no partial-fill status (FXCubic),
	// so the order goes to OKX as fill-or-kill: filled in full or rejected.
	AllOrNothing bool
	// RejectText, if set, rejects the order with this reason (the FIX layer
	// found it invalid for the session's dialect).
	RejectText string
}

// CancelRequest is an OrderCancelRequest (35=F).
type CancelRequest struct {
	Session, OnBehalfOf, Account string
	ClOrdID, OrigClOrdID, Symbol string
	Side                         byte
	PossDup                      bool
}

// ReplaceRequest is an OrderCancelReplaceRequest (35=G). OKX amends the
// order in place (amend-order), keeping its queue position rules.
type ReplaceRequest struct {
	Session, OnBehalfOf, Account string
	ClOrdID, OrigClOrdID, Symbol string
	Side, OrdType, TIF           byte
	Qty, Price                   decimal.Decimal
	PossDup                      bool
}

// StatusRequest is an OrderStatusRequest (35=H).
type StatusRequest struct {
	Session, OnBehalfOf, ClOrdID, Symbol string
	Side                                 byte
}

// CancelReject is an OrderCancelReject (35=9).
type CancelReject struct {
	Session, OnBehalfOf, Account string
	ClOrdID, OrigClOrdID         string
	OrderID                      string
	OrdStatus                    byte
	ResponseTo                   byte // 434: 1 cancel, 2 replace
	Reason                       int  // 102
	Text                         string
	TransactTime                 time.Time
}

// UnexplainedFill is an OKX fill the bridge did not cause or does not know
// (manual trade, liquidation, ADL, or an order from before a restart).
type UnexplainedFill struct {
	Account, InstID, Symbol string // Symbol: Hub symbol when mapped
	TradeID, OrdID, ClOrdID string
	Side                    byte
	Px, Qty                 string // Qty in Hub units when mapped, else OKX units
	Time                    time.Time
}

// OpenOrder is a console view of a working order.
type OpenOrder struct {
	ClOrdID, Symbol, OKXClOrdID, OKXOrdID string
	Side                                  string
	Qty, CumQty, Price                    string
	Status                                string
	Pending                               string
	Sent                                  time.Time
}

// ExecReport is an ExecutionReport (35=8) to send to the Hub.
type ExecReport struct {
	Session      string
	OnBehalfOf   string
	Account      string
	LinkID       string // ClOrdLinkID (583) of the order, FXCubic sessions
	ClOrdID      string
	OrigClOrdID  string // replaced / cancelled orders
	PossResend   bool   // found by reconciliation, may repeat an earlier report
	OrderID      string
	ExecID       string
	ExecType     byte
	OrdStatus    byte
	Symbol       string
	Side         byte
	OrdType      byte
	TIF          byte
	Price        string
	OrderQty     string
	CumQty       string
	LeavesQty    string
	AvgPx        string
	LastPx       string // trades only
	LastQty      string // trades only
	Text         string
	TransactTime time.Time
}

// Reporter delivers execution reports and cancel rejects (the FIX Trade
// session, mirrored to the drop copy).
type Reporter interface {
	Report(ExecReport)
	CancelReject(CancelReject)
	Unexplained(UnexplainedFill)
}

// Gateway sends order ops to OKX for one account (a LinkPool in production).
type Gateway interface {
	PlaceOrder(id string, args okx.OrderArgs, expTime time.Time) error
	CancelOrder(id string, args okx.CancelArgs) error
	AmendOrder(id string, args okx.AmendArgs) error
}

// RESTCanceler cancels over REST when no order link is ready.
type RESTCanceler interface {
	CancelOrder(ctx context.Context, account string, a okx.CancelArgs) error
}

// Lookup resolves an order by clOrdId over REST (lost-ack fallback).
type Lookup interface {
	GetOrder(ctx context.Context, account, instID, clOrdID string) (okx.OrderUpdate, error)
}

// Prices gives the fresh mid used by the price collar.
type Prices interface {
	Mid(hubSymbol string) (decimal.Decimal, bool)
}
