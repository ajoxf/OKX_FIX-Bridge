package console

import (
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// Slippage compares an order's own price (the price the client sent: for an
// MT5 market order, the price the trader saw; for a limit order, its limit)
// with OKX's average fill price. Positive is better for the client (bought
// lower or sold higher than asked), negative is worse.

var tenThousand = decimal.NewFromInt(10000)

// orderSlip is one order's slippage; ok=false when it cannot be measured
// (nothing filled, or no order price).
type orderSlip struct {
	Bps    decimal.Decimal // per unit, in basis points of the order price
	Amount decimal.Decimal // over the filled quantity, in the quote currency
	Ccy    string
	Value  decimal.Decimal // filled quantity × order price (for weighting)
}

func slipOf(o orders.OrderRow) (orderSlip, bool) {
	px, err1 := decimal.NewFromString(o.Price)
	avg, err2 := decimal.NewFromString(o.AvgPx)
	filled, err3 := decimal.NewFromString(o.Filled)
	if err1 != nil || err2 != nil || err3 != nil || !px.IsPositive() || !avg.IsPositive() || !filled.IsPositive() {
		return orderSlip{}, false
	}
	var better decimal.Decimal
	switch o.Side {
	case "buy":
		better = px.Sub(avg)
	case "sell":
		better = avg.Sub(px)
	default:
		return orderSlip{}, false
	}
	s := orderSlip{Bps: better.Div(px).Mul(tenThousand).Round(2), Amount: better.Mul(filled), Value: filled.Mul(px)}
	if p := strings.Split(o.Symbol, "-"); len(p) >= 2 {
		s.Ccy = p[1]
	}
	return s, true
}

// orderView is an order row with its slippage, as the Orders tab shows it.
type orderView struct {
	orders.OrderRow
	SlipBps string `json:"slip_bps,omitempty"`
	SlipAmt string `json:"slip_amount,omitempty"`
	SlipCcy string `json:"slip_ccy,omitempty"`
	// OKX fees of the order's fills ("-0.000001 BTC"; negative = paid) and
	// maker / taker / mixed.
	Fee       string `json:"fee,omitempty"`
	Liquidity string `json:"liquidity,omitempty"`
}

// orderFees totals the fees and liquidity of each order's fills, by ClOrdID.
type orderFee struct {
	fees         map[string]decimal.Decimal
	maker, taker int
}

func feesByOrder(fills []FillRow) map[string]*orderFee {
	m := map[string]*orderFee{}
	for _, f := range fills {
		if f.ClOrdID == "" {
			continue
		}
		x := m[f.ClOrdID]
		if x == nil {
			x = &orderFee{fees: map[string]decimal.Decimal{}}
			m[f.ClOrdID] = x
		}
		if v, err := decimal.NewFromString(f.Fee); err == nil && f.FeeCcy != "" {
			x.fees[f.FeeCcy] = x.fees[f.FeeCcy].Add(v)
		}
		switch f.Liquidity {
		case "maker":
			x.maker++
		case "taker":
			x.taker++
		}
	}
	return m
}

func (x *orderFee) text() (fee, liq string) {
	var parts []string
	for c, v := range x.fees {
		parts = append(parts, v.String()+" "+c)
	}
	sort.Strings(parts)
	fee = strings.Join(parts, ", ")
	switch {
	case x.maker > 0 && x.taker > 0:
		liq = "mixed"
	case x.maker > 0:
		liq = "maker"
	case x.taker > 0:
		liq = "taker"
	}
	return fee, liq
}

func viewOrders(rows []orders.OrderRow, fees map[string]*orderFee) []orderView {
	out := make([]orderView, len(rows))
	for i, o := range rows {
		out[i].OrderRow = o
		if x := fees[o.ClOrdID]; x != nil && o.Filled != "0" && o.Filled != "" {
			out[i].Fee, out[i].Liquidity = x.text()
		}
		if s, ok := slipOf(o); ok {
			out[i].SlipBps, out[i].SlipAmt, out[i].SlipCcy = s.Bps.String(), s.Amount.Round(8).String(), s.Ccy
		}
	}
	return out
}

// slipSummary summarizes the slippage of the orders in a period.
type slipSummary struct {
	Measured int    `json:"measured"` // filled orders with an order price
	Better   int    `json:"better"`
	Same     int    `json:"same"`
	Worse    int    `json:"worse"`
	AvgBps   string `json:"avg_bps"`   // weighted by order value
	BestBps  string `json:"best_bps"`  // most favourable order
	WorstBps string `json:"worst_bps"` // least favourable order
	// Net amount by quote currency (positive: clients got better prices).
	Net []ccyAmount `json:"net"`
}

type ccyAmount struct {
	Ccy    string `json:"ccy"`
	Amount string `json:"amount"`
}

func summarizeSlippage(rows []orders.OrderRow) slipSummary {
	var s slipSummary
	var wsum, vsum decimal.Decimal
	var best, worst decimal.Decimal
	net := map[string]decimal.Decimal{}
	for _, o := range rows {
		x, ok := slipOf(o)
		if !ok {
			continue
		}
		if s.Measured == 0 || x.Bps.GreaterThan(best) {
			best = x.Bps
		}
		if s.Measured == 0 || x.Bps.LessThan(worst) {
			worst = x.Bps
		}
		s.Measured++
		switch x.Bps.Sign() {
		case 1:
			s.Better++
		case -1:
			s.Worse++
		default:
			s.Same++
		}
		wsum = wsum.Add(x.Bps.Mul(x.Value))
		vsum = vsum.Add(x.Value)
		net[x.Ccy] = net[x.Ccy].Add(x.Amount)
	}
	if s.Measured > 0 && vsum.IsPositive() {
		s.AvgBps, s.BestBps, s.WorstBps = wsum.Div(vsum).Round(2).String(), best.String(), worst.String()
	}
	for c, a := range net {
		s.Net = append(s.Net, ccyAmount{c, a.Round(8).String()})
	}
	sort.Slice(s.Net, func(i, j int) bool { return s.Net[i].Ccy < s.Net[j].Ccy })
	return s
}
