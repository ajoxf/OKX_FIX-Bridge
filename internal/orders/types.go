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
	ExecRejected = '8'
	ExecTrade    = 'F'

	StatusNew      = '0'
	StatusPartial  = '1'
	StatusFilled   = '2'
	StatusCanceled = '4'
	StatusRejected = '8'

	SideBuy  = '1'
	SideSell = '2'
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
}

// ExecReport is an ExecutionReport (35=8) to send to the Hub.
type ExecReport struct {
	Session      string
	OnBehalfOf   string
	Account      string
	ClOrdID      string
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

// Reporter delivers execution reports (the FIX Trade session).
type Reporter interface {
	Report(ExecReport)
}

// Gateway sends orders to OKX for one account (a LinkPool in production).
type Gateway interface {
	PlaceOrder(id string, args okx.OrderArgs, expTime time.Time) error
}

// Lookup resolves an order by clOrdId over REST (lost-ack fallback).
type Lookup interface {
	GetOrder(ctx context.Context, account, instID, clOrdID string) (okx.OrderUpdate, error)
}

// Prices gives the fresh mid used by the price collar.
type Prices interface {
	Mid(hubSymbol string) (decimal.Decimal, bool)
}
