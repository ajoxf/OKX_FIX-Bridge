package pgstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// RecordOrder stores an order's latest state: one row per order (session,
// ClOrdID and the UTC day it arrived: ClOrdIDs are unique per day).
func RecordOrder(ctx context.Context, pool *pgxpool.Pool, o orders.OrderRow) error {
	_, err := pool.Exec(ctx, `INSERT INTO order_log (key, session, hub_clordid, order_id, client, symbol, side, ord_type, qty, price,
		status, filled, avg_px, text, replaced, first_at, last_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::numeric,$10::numeric,$11,$12::numeric,$13::numeric,$14,$15,$16,$17)
		ON CONFLICT (key) DO UPDATE SET order_id = EXCLUDED.order_id, client = EXCLUDED.client, symbol = EXCLUDED.symbol,
			side = EXCLUDED.side, ord_type = EXCLUDED.ord_type, qty = EXCLUDED.qty, price = EXCLUDED.price, status = EXCLUDED.status,
			filled = EXCLUDED.filled, avg_px = EXCLUDED.avg_px, text = EXCLUDED.text, replaced = EXCLUDED.replaced,
			last_at = EXCLUDED.last_at
		WHERE order_log.last_at <= EXCLUDED.last_at`,
		o.Key+"|"+o.First.UTC().Format("2006-01-02"), o.Session, o.ClOrdID, o.OrderID, o.Client, o.Symbol, o.Side, o.Type, num(o.Qty), num(o.Price),
		o.Status, num(o.Filled), num(o.AvgPx), o.Text, o.Replaced, o.First.UTC(), o.Last.UTC())
	return err
}

// OrderFilter selects orders for the console.
type OrderFilter struct {
	From, To time.Time
	Symbol   string // substring, case-insensitive
	Status   string // filled, cancelled, rejected, working, or ""
	Limit    int
}

// QueryOrders reads orders newest first.
func QueryOrders(ctx context.Context, pool *pgxpool.Pool, f OrderFilter) ([]orders.OrderRow, error) {
	if f.Limit <= 0 || f.Limit > 10000 {
		f.Limit = 10000
	}
	q := `SELECT key, session, hub_clordid, order_id, client, symbol, side, ord_type, COALESCE(qty::text,''), COALESCE(price::text,''),
		status, COALESCE(filled::text,''), COALESCE(avg_px::text,''), text, replaced, first_at, last_at
		FROM order_log WHERE first_at >= $1 AND first_at < $2`
	args := []any{f.From.UTC(), f.To.UTC()}
	if f.Symbol != "" {
		args = append(args, "%"+strings.ToUpper(f.Symbol)+"%")
		q += fmt.Sprintf(" AND upper(symbol) LIKE $%d", len(args))
	}
	if f.Status != "" {
		args = append(args, f.Status+"%")
		q += fmt.Sprintf(" AND status LIKE $%d", len(args))
	}
	args = append(args, f.Limit)
	q += fmt.Sprintf(" ORDER BY first_at DESC, key DESC LIMIT $%d", len(args))
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orders.OrderRow
	for rows.Next() {
		var o orders.OrderRow
		if err := rows.Scan(&o.Key, &o.Session, &o.ClOrdID, &o.OrderID, &o.Client, &o.Symbol, &o.Side, &o.Type, &o.Qty, &o.Price,
			&o.Status, &o.Filled, &o.AvgPx, &o.Text, &o.Replaced, &o.First, &o.Last); err != nil {
			return nil, err
		}
		o.Qty, o.Price, o.Filled, o.AvgPx = trimNum(o.Qty), trimNum(o.Price), trimNum(o.Filled), trimNum(o.AvgPx)
		o.First, o.Last = o.First.UTC(), o.Last.UTC()
		out = append(out, o)
	}
	return out, rows.Err()
}
