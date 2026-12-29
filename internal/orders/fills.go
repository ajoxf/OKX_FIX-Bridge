package orders

import (
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// FillView is one OKX fill of an order Nexus placed, as the console shows
// it: maker or taker, and what OKX charged (Fee < 0) or paid (Fee > 0).
type FillView struct {
	Time      time.Time `json:"time"`
	ClOrdID   string    `json:"cl_ord_id"`
	Client    string    `json:"client"`
	Symbol    string    `json:"symbol"`
	Side      string    `json:"side"`
	Qty       string    `json:"qty"` // FIX units
	Px        string    `json:"px"`
	Liquidity string    `json:"liquidity"` // maker, taker, "" (OKX did not say)
	Fee       string    `json:"fee"`
	FeeCcy    string    `json:"fee_ccy"`
	TradeID   string    `json:"trade_id"`
	Account   string    `json:"account"`
}

// FillRecord is a fill with the OKX identifiers, for storage.
type FillRecord struct {
	FillView
	Session, InstID, OKXClOrdID, OKXOrdID, OKXSide, OKXPx, OKXSz string
}

// FillTotals are the fills of the current UTC day on this node.
type FillTotals struct {
	Day     string            `json:"day"`
	Fills   int               `json:"fills"`
	Maker   int               `json:"maker"`
	Taker   int               `json:"taker"`
	Unknown int               `json:"unknown"`
	Fees    map[string]string `json:"fees"` // coin -> total (negative = paid)
}

type fillLog struct {
	mu   sync.Mutex
	buf  []FillView // newest last, at most fillKeep
	day  string
	tot  FillTotals
	fees map[string]decimal.Decimal
}

const fillKeep = 200

func liquidity(execType string) string {
	switch execType {
	case "M":
		return "maker"
	case "T":
		return "taker"
	}
	return ""
}

func (l *fillLog) add(f FillView, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := now.UTC().Format("2006-01-02")
	if day != l.day {
		l.day, l.tot, l.fees = day, FillTotals{Day: day}, map[string]decimal.Decimal{}
	}
	l.buf = append(l.buf, f)
	if len(l.buf) > fillKeep {
		l.buf = append(l.buf[:0:0], l.buf[len(l.buf)-fillKeep:]...)
	}
	l.tot.Fills++
	switch f.Liquidity {
	case "maker":
		l.tot.Maker++
	case "taker":
		l.tot.Taker++
	default:
		l.tot.Unknown++
	}
	if f.FeeCcy != "" {
		if d, err := decimal.NewFromString(f.Fee); err == nil {
			l.fees[f.FeeCcy] = l.fees[f.FeeCcy].Add(d)
		}
	}
}

func (l *fillLog) view(now time.Time) ([]FillView, FillTotals) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]FillView, 0, len(l.buf))
	for i := len(l.buf) - 1; i >= 0; i-- {
		out = append(out, l.buf[i])
	}
	tot := FillTotals{Day: now.UTC().Format("2006-01-02"), Fees: map[string]string{}}
	if l.day == tot.Day {
		tot = l.tot
		tot.Fees = map[string]string{}
		ccys := make([]string, 0, len(l.fees))
		for c := range l.fees {
			ccys = append(ccys, c)
		}
		sort.Strings(ccys)
		for _, c := range ccys {
			tot.Fees[c] = l.fees[c].String()
		}
	}
	return out, tot
}

// Fills returns the latest fills (newest first) and today's totals.
func (r *Router) Fills() ([]FillView, FillTotals) { return r.fills.view(r.d.Now()) }

// noteFill records one new OKX trade of o for the console.
func (r *Router) noteFill(o *order, u okx.OrderUpdate) {
	if r.replaying {
		return
	}
	at := r.d.Now()
	if ms, err := strconv.ParseInt(u.FillTime, 10, 64); err == nil && ms > 0 {
		at = time.UnixMilli(ms)
	}
	side := "buy"
	if o.in.Side == SideSell {
		side = "sell"
	}
	qty := r.toHub(o, o.ent.Spec.SzToBase(decOr0(u.FillSz)))
	fv := FillView{Time: at.UTC(), ClOrdID: o.in.ClOrdID, Client: o.in.OnBehalfOf, Symbol: o.in.Symbol, Side: side,
		Qty: qty.String(), Px: u.FillPx, Liquidity: liquidity(u.ExecType), Fee: u.FillFee, FeeCcy: u.FillFeeCcy,
		TradeID: u.TradeID, Account: o.account}
	r.fills.add(fv, r.d.Now())
	if r.d.OnFill != nil {
		okxSide := u.Side
		if okxSide == "" {
			okxSide = side
		}
		r.d.OnFill(FillRecord{FillView: fv, Session: o.in.Session, InstID: o.ent.Config.InstID, OKXClOrdID: o.okxID, OKXOrdID: o.ordID,
			OKXSide: okxSide, OKXPx: u.FillPx, OKXSz: u.FillSz})
	}
}
