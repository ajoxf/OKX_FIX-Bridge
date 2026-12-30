package console

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// OrderQuery selects orders for the Orders tab (same dates as fills).
type OrderQuery struct {
	From, To time.Time
	Symbol   string
	Status   string // filled, part filled, cancelled, rejected, working, replaced or ""
}

// OrderHistory is the answer to an OrderQuery; Source as for fills.
type OrderHistory struct {
	Rows      []orders.OrderRow `json:"rows"`
	Source    string            `json:"source"`
	Truncated bool              `json:"truncated"`
}

var orderStatuses = map[string]bool{"": true, "filled": true, "part filled": true, "cancelled": true, "rejected": true, "working": true, "replaced": true}

func parseOrderQuery(r *http.Request) (OrderQuery, error) {
	fq, err := parseFillQuery(withoutLiquidity(r))
	if err != nil {
		return OrderQuery{}, err
	}
	st := r.URL.Query().Get("status")
	if !orderStatuses[st] {
		return OrderQuery{}, fmt.Errorf("State must be filled, part filled, cancelled, rejected, working or replaced")
	}
	return OrderQuery{From: fq.From, To: fq.To, Symbol: fq.Symbol, Status: st}, nil
}

func withoutLiquidity(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	q := r2.URL.Query()
	q.Del("liquidity")
	r2.URL.RawQuery = q.Encode()
	return r2
}

type orderSummary struct {
	Orders   int            `json:"orders"`
	ByStatus map[string]int `json:"by_status"`
	Reasons  []reasonCount  `json:"reasons"` // why orders were refused or cancelled, most frequent first
	Slippage slipSummary    `json:"slippage"`
}

type reasonCount struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

func summarizeOrders(rows []orders.OrderRow) orderSummary {
	s := orderSummary{ByStatus: map[string]int{}}
	reasons := map[string]int{}
	for _, o := range rows {
		s.Orders++
		s.ByStatus[o.Status]++
		if (o.Status == "rejected" || o.Status == "cancelled") && o.Text != "" {
			reasons[RejectClassText(o.Text)]++
		}
	}
	for t, n := range reasons {
		s.Reasons = append(s.Reasons, reasonCount{t, n})
	}
	sortReasons(s.Reasons)
	s.Slippage = summarizeSlippage(rows)
	return s
}

func (c *Console) ordersList(w http.ResponseWriter, r *http.Request, _ *caller) {
	q, err := parseOrderQuery(r)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	h, err := c.o.Backend.OrderHistory(ctx, q)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	if h.Rows == nil {
		h.Rows = []orders.OrderRow{}
	}
	rows := h.Rows
	if len(rows) > 1000 {
		rows = rows[:1000]
	}
	writeJSON(w, 200, map[string]any{"rows": viewOrders(rows, c.orderFees(ctx, q)), "total_rows": len(h.Rows), "source": h.Source, "truncated": h.Truncated,
		"summary": summarizeOrders(h.Rows)})
}

// orderFees reads the fills of the period (and the day after, for orders
// filled later) to total each order's fees. Errors leave fees out.
func (c *Console) orderFees(ctx context.Context, q OrderQuery) map[string]*orderFee {
	h, err := c.o.Backend.FillHistory(ctx, FillQuery{From: q.From, To: q.To.Add(24 * time.Hour), Symbol: q.Symbol})
	if err != nil {
		return nil
	}
	return feesByOrder(h.Rows)
}

// orderTypes reads the orders of the period (and the day before, for
// orders that filled later) to give each fill its order type, by ClOrdID.
func (c *Console) orderTypes(ctx context.Context, q FillQuery) map[string]string {
	h, err := c.o.Backend.OrderHistory(ctx, OrderQuery{From: q.From.Add(-24 * time.Hour), To: q.To, Symbol: q.Symbol})
	if err != nil {
		return nil
	}
	m := make(map[string]string, len(h.Rows))
	for _, o := range h.Rows {
		if _, ok := m[o.ClOrdID]; !ok {
			m[o.ClOrdID] = o.Type
		}
	}
	return m
}

func (c *Console) ordersCSV(w http.ResponseWriter, r *http.Request, who *caller) {
	q, err := parseOrderQuery(r)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	h, err := c.o.Backend.OrderHistory(ctx, q)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.audit(r, who, "", "", "orders.export", q.From.Format("2006-01-02")+" to "+q.To.AddDate(0, 0, -1).Format("2006-01-02"), "ok",
		map[string]any{"rows": len(h.Rows)})
	name := "nexus-orders-" + q.From.Format("2006-01-02")
	if q.To.Sub(q.From) > 24*time.Hour {
		name += "-to-" + q.To.AddDate(0, 0, -1).Format("2006-01-02")
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"received_utc", "last_update_utc", "clordid", "client", "symbol", "side", "type", "qty", "price", "status",
		"filled", "avg_price", "fee", "maker_taker", "slippage_bps", "slippage_amount", "slippage_ccy", "reason", "okx_order_id", "replaced_clordid", "session"})
	fees := c.orderFees(ctx, q)
	for i := len(h.Rows) - 1; i >= 0; i-- {
		o := h.Rows[i]
		var fee, liq string
		if x := fees[o.ClOrdID]; x != nil {
			fee, liq = x.text()
		}
		var sb, sa, sc string
		if x, ok := slipOf(o); ok {
			sb, sa, sc = x.Bps.String(), x.Amount.Round(8).String(), x.Ccy
		}
		_ = cw.Write([]string{o.First.UTC().Format("2006-01-02 15:04:05.000"), o.Last.UTC().Format("2006-01-02 15:04:05.000"),
			csvSafe(o.ClOrdID), csvSafe(o.Client), o.Symbol, o.Side, o.Type, o.Qty, o.Price, o.Status, o.Filled, o.AvgPx,
			fee, liq, sb, sa, sc, csvSafe(o.Text), o.OrderID, csvSafe(o.Replaced), o.Session})
	}
	cw.Flush()
}
