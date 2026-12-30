package console

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// FillQuery selects fills for the Fills tab.
type FillQuery struct {
	From, To  time.Time
	Symbol    string
	Liquidity string // maker, taker or ""
}

// FillRow is one fill on the Fills tab.
type FillRow struct {
	orders.FillView
	InstID      string `json:"inst_id"`
	Unexplained bool   `json:"unexplained,omitempty"`
	OrdType     string `json:"ord_type,omitempty"` // the order's type (market, limit IOC, ...)
}

// FillHistory is the answer to a FillQuery. Source says where the fills
// come from: "database" (every fill kept) or "memory" (this node, since it
// started: no database).
type FillHistory struct {
	Rows      []FillRow `json:"rows"`
	Source    string    `json:"source"`
	Truncated bool      `json:"truncated"`
}

type fillSummary struct {
	Fills   int               `json:"fills"`
	Maker   int               `json:"maker"`
	Taker   int               `json:"taker"`
	Unknown int               `json:"unknown"`
	Fees    map[string]string `json:"fees"` // coin -> total (negative = paid)
	Symbols []symbolSum       `json:"symbols"`
}

type symbolSum struct {
	Symbol  string `json:"symbol"`
	Fills   int    `json:"fills"`
	Bought  string `json:"bought"`
	Sold    string `json:"sold"`
	BuyAvg  string `json:"buy_avg"`
	SellAvg string `json:"sell_avg"`
}

func parseFillQuery(r *http.Request) (FillQuery, error) {
	v := r.URL.Query()
	day := v.Get("day")
	if day == "" {
		day = time.Now().UTC().Format("2006-01-02")
	}
	from, err := time.Parse("2006-01-02", day)
	if err != nil {
		return FillQuery{}, fmt.Errorf("day must be YYYY-MM-DD")
	}
	to := from.AddDate(0, 0, 1)
	if e := v.Get("to"); e != "" {
		t, err := time.Parse("2006-01-02", e)
		if err != nil || t.Before(from) {
			return FillQuery{}, fmt.Errorf("to must be YYYY-MM-DD, not before day")
		}
		to = t.AddDate(0, 0, 1)
	}
	if to.Sub(from) > 93*24*time.Hour {
		return FillQuery{}, fmt.Errorf("The period cannot exceed 93 days")
	}
	q := FillQuery{From: from, To: to, Symbol: strings.TrimSpace(v.Get("symbol")), Liquidity: v.Get("liquidity")}
	if q.Liquidity != "" && q.Liquidity != "maker" && q.Liquidity != "taker" {
		return q, fmt.Errorf("liquidity must be maker or taker")
	}
	return q, nil
}

func summarize(rows []FillRow) fillSummary {
	s := fillSummary{Fees: map[string]string{}}
	fees := map[string]decimal.Decimal{}
	type acc struct {
		n              int
		bq, bn, sq, sn decimal.Decimal
	}
	by := map[string]*acc{}
	for _, f := range rows {
		s.Fills++
		switch f.Liquidity {
		case "maker":
			s.Maker++
		case "taker":
			s.Taker++
		default:
			s.Unknown++
		}
		if f.FeeCcy != "" {
			if d, err := decimal.NewFromString(f.Fee); err == nil {
				fees[f.FeeCcy] = fees[f.FeeCcy].Add(d)
			}
		}
		sym := f.Symbol
		if sym == "" {
			sym = f.InstID
		}
		a := by[sym]
		if a == nil {
			a = &acc{}
			by[sym] = a
		}
		a.n++
		q, err1 := decimal.NewFromString(f.Qty)
		p, err2 := decimal.NewFromString(f.Px)
		if err1 != nil || err2 != nil {
			continue
		}
		if f.Side == "sell" {
			a.sq, a.sn = a.sq.Add(q), a.sn.Add(q.Mul(p))
		} else {
			a.bq, a.bn = a.bq.Add(q), a.bn.Add(q.Mul(p))
		}
	}
	for c, v := range fees {
		s.Fees[c] = v.String()
	}
	for sym, a := range by {
		x := symbolSum{Symbol: sym, Fills: a.n, Bought: a.bq.String(), Sold: a.sq.String()}
		if a.bq.IsPositive() {
			x.BuyAvg = a.bn.Div(a.bq).Round(8).String()
		}
		if a.sq.IsPositive() {
			x.SellAvg = a.sn.Div(a.sq).Round(8).String()
		}
		s.Symbols = append(s.Symbols, x)
	}
	sort.Slice(s.Symbols, func(i, j int) bool { return s.Symbols[i].Symbol < s.Symbols[j].Symbol })
	return s
}

func (c *Console) fills(w http.ResponseWriter, r *http.Request, _ *caller) {
	q, err := parseFillQuery(r)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	h, err := c.o.Backend.FillHistory(ctx, q)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	if h.Rows == nil {
		h.Rows = []FillRow{}
	}
	sum := summarize(h.Rows)
	if types := c.orderTypes(ctx, q); types != nil {
		for i := range h.Rows {
			h.Rows[i].OrdType = types[h.Rows[i].ClOrdID]
		}
	}
	rows := h.Rows
	if len(rows) > 1000 {
		rows = rows[:1000] // the page shows the newest 1,000; totals and CSV cover all
	}
	writeJSON(w, 200, map[string]any{"rows": rows, "total_rows": len(h.Rows), "source": h.Source, "truncated": h.Truncated,
		"summary": sum, "from": q.From, "to": q.To})
}

func (c *Console) fillsCSV(w http.ResponseWriter, r *http.Request, who *caller) {
	q, err := parseFillQuery(r)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	h, err := c.o.Backend.FillHistory(ctx, q)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.audit(r, who, "", "", "fills.export", q.From.Format("2006-01-02")+" to "+q.To.AddDate(0, 0, -1).Format("2006-01-02"), "ok",
		map[string]any{"rows": len(h.Rows)})
	name := "nexus-fills-" + q.From.Format("2006-01-02")
	if q.To.Sub(q.From) > 24*time.Hour {
		name += "-to-" + q.To.AddDate(0, 0, -1).Format("2006-01-02")
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"time_utc", "symbol", "okx_instrument", "side", "order_type", "qty", "price", "maker_taker", "fee", "fee_coin",
		"clordid", "client", "okx_trade_id", "okx_account", "unexplained"})
	types := c.orderTypes(ctx, q)
	for i := len(h.Rows) - 1; i >= 0; i-- { // oldest first
		f := h.Rows[i]
		_ = cw.Write([]string{f.Time.UTC().Format("2006-01-02 15:04:05.000"), f.Symbol, f.InstID, f.Side, types[f.ClOrdID], f.Qty, f.Px, f.Liquidity,
			f.Fee, f.FeeCcy, csvSafe(f.ClOrdID), csvSafe(f.Client), f.TradeID, f.Account, fmt.Sprint(f.Unexplained)})
	}
	cw.Flush()
}

// csvSafe stops a spreadsheet from reading a counterparty's text as a
// formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// RejectClassText groups reasons whose text differs only in numbers (one
// line per kind of reason in the summary).
func RejectClassText(t string) string {
	b := make([]rune, 0, len(t))
	inNum := false
	for _, r := range t {
		if r >= '0' && r <= '9' || (inNum && (r == '.' || r == ',')) {
			if !inNum {
				b = append(b, '#')
			}
			inNum = true
			continue
		}
		inNum = false
		b = append(b, r)
	}
	s := string(b)
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

func sortReasons(r []reasonCount) {
	sort.Slice(r, func(i, j int) bool {
		if r[i].Count != r[j].Count {
			return r[i].Count > r[j].Count
		}
		return r[i].Text < r[j].Text
	})
}
