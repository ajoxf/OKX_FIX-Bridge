package okx

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// Side of an order.
type Side string

const (
	Buy  Side = "buy"
	Sell Side = "sell"
)

// OKX order types used by the bridge.
const (
	OrdMarket   = "market"
	OrdLimit    = "limit"
	OrdPostOnly = "post_only"
	OrdIOC      = "ioc"
	OrdFOK      = "fok"
)

// FIX values (FIX 4.4) needed for mapping.
const (
	fixOrdTypeMarket    = '1'
	fixOrdTypeLimit     = '2'
	fixTIFDay           = '0'
	fixTIFGTC           = '1'
	fixTIFIOC           = '3'
	fixTIFFOK           = '4'
	fixExecInstPostOnly = "6" // ParticipateDontInitiate
)

// ErrUnsupportedOrder is returned for FIX order shapes OKX cannot represent.
var ErrUnsupportedOrder = errors.New("unsupported order type")

// MapOrdType maps FIX OrdType(40), TimeInForce(59) and ExecInst(18) to an
// OKX ordType. tif may be 0 when tag 59 is absent (FIX default: Day).
//
// Day is mapped to an OKX GTC limit: OKX has no Day TIF. This is recorded in
// docs/DEVIATIONS.md and must be confirmed against the oneZero spec.
func MapOrdType(ordType, tif byte, execInst string) (string, error) {
	postOnly := false
	for _, f := range strings.Fields(execInst) {
		if f == fixExecInstPostOnly {
			postOnly = true
		}
	}
	switch ordType {
	case fixOrdTypeMarket:
		if postOnly {
			return "", fmt.Errorf("%w: post-only market order", ErrUnsupportedOrder)
		}
		switch tif {
		case 0, fixTIFDay, fixTIFGTC, fixTIFIOC, fixTIFFOK:
			return OrdMarket, nil
		}
	case fixOrdTypeLimit:
		switch tif {
		case fixTIFIOC:
			if postOnly {
				return "", fmt.Errorf("%w: post-only IOC", ErrUnsupportedOrder)
			}
			return OrdIOC, nil
		case fixTIFFOK:
			if postOnly {
				return "", fmt.Errorf("%w: post-only FOK", ErrUnsupportedOrder)
			}
			return OrdFOK, nil
		case 0, fixTIFDay, fixTIFGTC:
			if postOnly {
				return OrdPostOnly, nil
			}
			return OrdLimit, nil
		}
	default:
		return "", fmt.Errorf("%w: OrdType %q", ErrUnsupportedOrder, ordType)
	}
	return "", fmt.Errorf("%w: TimeInForce %q", ErrUnsupportedOrder, tif)
}

// Position modes of an OKX account.
const (
	PosModeNet       = "net_mode"
	PosModeLongShort = "long_short_mode"
)

// OrderArgs is one "args" entry of a private WS "order" op (identical fields
// to REST POST /api/v5/trade/order).
type OrderArgs struct {
	InstID     string `json:"instId,omitempty"`
	InstIDCode int64  `json:"instIdCode,omitempty"` // WebSocket ops: required by OKX instead of instId
	TdMode     string `json:"tdMode"`
	Ccy        string `json:"ccy,omitempty"`
	ClOrdID    string `json:"clOrdId"`
	Side       Side   `json:"side"`
	OrdType    string `json:"ordType"`
	Sz         string `json:"sz"`
	Px         string `json:"px,omitempty"`
	TgtCcy     string `json:"tgtCcy,omitempty"`
	ReduceOnly bool   `json:"reduceOnly,omitempty"`
}

// OrderInput is what the router knows about an order after risk checks.
type OrderInput struct {
	Spec     InstrumentSpec
	TdMode   string // cash, cross, isolated
	PosMode  string // account position mode
	ClOrdID  string
	Side     Side
	OrdType  string          // OKX ordType from MapOrdType
	BaseQty  decimal.Decimal // base units, already multiplied by lot multiplier
	LimitPx  decimal.Decimal // zero for market orders
	QuoteCcy string          // e.g. USDT, from the instrument
}

// BuildOrderArgs validates an order and encodes the OKX request, applying the
// OKX rules learned from production use:
//
//   - SWAP/FUTURES sz is in contracts (via ctVal), never rounded up.
//   - Spot cash-mode market BUY needs tgtCcy=base_ccy, or OKX reads sz as quote.
//   - Cross/isolated margin spot needs ccy; tgtCcy is rejected there (sCode
//     59110) and a market BUY's sz would be read as quote currency, so spot
//     margin market buys are refused instead of being resized.
//   - Accounts must be in net position mode; long/short (hedge) mode needs
//     posSide and open/close intent the Hub does not send.
func BuildOrderArgs(in OrderInput) (OrderArgs, error) {
	if !ValidClOrdID(in.ClOrdID) {
		return OrderArgs{}, fmt.Errorf("invalid clOrdId %q", in.ClOrdID)
	}
	if in.Side != Buy && in.Side != Sell {
		return OrderArgs{}, fmt.Errorf("invalid side %q", in.Side)
	}
	if in.PosMode != PosModeNet {
		return OrderArgs{}, fmt.Errorf("account position mode %q not supported; set the OKX sub-account to net mode", in.PosMode)
	}
	if in.Spec.State != "" && in.Spec.State != "live" {
		return OrderArgs{}, fmt.Errorf("%s is not live on OKX (state %s)", in.Spec.InstID, in.Spec.State)
	}
	sz, err := in.Spec.BaseToSz(in.BaseQty)
	if err != nil {
		return OrderArgs{}, err
	}
	a := OrderArgs{
		InstID:     in.Spec.InstID,
		InstIDCode: in.Spec.InstIDCode,
		TdMode:     in.TdMode,
		ClOrdID:    in.ClOrdID,
		Side:       in.Side,
		OrdType:    in.OrdType,
		Sz:         in.Spec.FormatSz(sz),
	}
	switch in.OrdType {
	case OrdMarket:
		if !in.LimitPx.IsZero() {
			return OrderArgs{}, errors.New("market order must not carry a price")
		}
	case OrdLimit, OrdPostOnly, OrdIOC, OrdFOK:
		px, err := in.Spec.CheckPrice(in.LimitPx)
		if err != nil {
			return OrderArgs{}, err
		}
		a.Px = px
	default:
		return OrderArgs{}, fmt.Errorf("%w: %s", ErrUnsupportedOrder, in.OrdType)
	}

	if !in.Spec.IsDerivative() {
		switch in.TdMode {
		case "cash":
			if in.OrdType == OrdMarket {
				// Make sz mean base currency for both sides.
				a.TgtCcy = "base_ccy"
			}
		case "cross", "isolated":
			if in.QuoteCcy == "" {
				return OrderArgs{}, errors.New("margin spot order needs the quote currency (ccy)")
			}
			a.Ccy = in.QuoteCcy
			if in.OrdType == OrdMarket && in.Side == Buy {
				return OrderArgs{}, fmt.Errorf("%w: margin spot market buy (OKX reads sz as %s); use a limit IOC", ErrUnsupportedOrder, in.QuoteCcy)
			}
		default:
			return OrderArgs{}, fmt.Errorf("invalid tdMode %q", in.TdMode)
		}
	} else if in.TdMode != "cross" && in.TdMode != "isolated" {
		return OrderArgs{}, fmt.Errorf("derivatives need tdMode cross or isolated, got %q", in.TdMode)
	}
	return a, nil
}
