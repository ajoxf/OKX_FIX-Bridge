package pgstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// RecordFill writes one fill of a Nexus order, as the router saw it. Used
// when there is no journal (the projector writes fills otherwise); safe to
// repeat (one row per OKX trade).
func RecordFill(ctx context.Context, pool *pgxpool.Pool, account string, f orders.FillRecord) error {
	_, err := pool.Exec(ctx, `INSERT INTO fills (inst_id, trade_id, okx_clordid, okx_ord_id, account, side, fill_px, fill_sz, fill_time,
		journal_seq, liquidity, fee, fee_ccy, symbol, hub_clordid, client, session, fix_qty)
		VALUES ($1,$2,$3,$4,$5,$6,$7::numeric,$8::numeric,$9,0,$10,$11::numeric,$12,$13,$14,$15,$16,$17::numeric)
		ON CONFLICT (inst_id, trade_id) DO UPDATE SET
			okx_clordid = EXCLUDED.okx_clordid, okx_ord_id = EXCLUDED.okx_ord_id, account = EXCLUDED.account, side = EXCLUDED.side,
			fill_px = EXCLUDED.fill_px, fill_sz = EXCLUDED.fill_sz, fill_time = EXCLUDED.fill_time,
			symbol = EXCLUDED.symbol, hub_clordid = EXCLUDED.hub_clordid, client = EXCLUDED.client,
			session = EXCLUDED.session, fix_qty = EXCLUDED.fix_qty,
			liquidity = CASE WHEN fills.liquidity = '' THEN EXCLUDED.liquidity ELSE fills.liquidity END,
			fee = COALESCE(fills.fee, EXCLUDED.fee),
			fee_ccy = CASE WHEN fills.fee_ccy = '' THEN EXCLUDED.fee_ccy ELSE fills.fee_ccy END`,
		f.InstID, f.TradeID, f.OKXClOrdID, f.OKXOrdID, account, f.OKXSide, orZero(f.OKXPx), orZero(f.OKXSz), f.Time.UTC(),
		f.Liquidity, num(f.Fee), f.FeeCcy, f.Symbol, f.ClOrdID, f.Client, f.Session, num(f.Qty))
	return err
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// FillFilter selects fills for the console.
type FillFilter struct {
	From, To  time.Time // [From, To)
	Symbol    string    // substring, case-insensitive
	Liquidity string    // maker, taker or ""
	Limit     int
}

// FillRow is one stored fill. Qty is in FIX units when Nexus knew them
// (else empty: see OKXSz and InstID).
type FillRow struct {
	orders.FillView
	InstID      string `json:"inst_id"`
	OKXSz       string `json:"okx_sz"`
	Unexplained bool   `json:"unexplained"`
}

// QueryFills reads fills newest first. Symbol, ClOrdID and client come from
// the fill row or, for fills written by the projector, from the order.
func QueryFills(ctx context.Context, pool *pgxpool.Pool, f FillFilter) ([]FillRow, error) {
	if f.Limit <= 0 || f.Limit > 10000 {
		f.Limit = 10000
	}
	q := `SELECT f.fill_time, f.inst_id, f.trade_id, f.account, f.side, f.fill_px::text, f.fill_sz::text, f.liquidity,
		COALESCE(f.fee::text, ''), f.fee_ccy, COALESCE(NULLIF(f.symbol, ''), r.symbol, ''), COALESCE(NULLIF(f.hub_clordid, ''), r.hub_clordid, ''),
		COALESCE(NULLIF(f.client, ''), r.on_behalf_of, ''), COALESCE(f.fix_qty::text, ''), f.unexplained
		FROM fills f LEFT JOIN order_requests r ON r.okx_clordid = f.okx_clordid AND f.okx_clordid <> ''
		WHERE f.fill_time >= $1 AND f.fill_time < $2`
	args := []any{f.From.UTC(), f.To.UTC()}
	if f.Symbol != "" {
		args = append(args, "%"+strings.ToUpper(f.Symbol)+"%")
		q += fmt.Sprintf(" AND (upper(f.inst_id) LIKE $%d OR upper(COALESCE(NULLIF(f.symbol, ''), r.symbol, '')) LIKE $%d)", len(args), len(args))
	}
	if f.Liquidity != "" {
		args = append(args, f.Liquidity)
		q += fmt.Sprintf(" AND f.liquidity = $%d", len(args))
	}
	args = append(args, f.Limit)
	q += fmt.Sprintf(" ORDER BY f.fill_time DESC, f.trade_id DESC LIMIT $%d", len(args))
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FillRow
	for rows.Next() {
		var x FillRow
		var t *time.Time
		if err := rows.Scan(&t, &x.InstID, &x.TradeID, &x.Account, &x.Side, &x.Px, &x.OKXSz, &x.Liquidity, &x.Fee, &x.FeeCcy,
			&x.Symbol, &x.ClOrdID, &x.Client, &x.Qty, &x.Unexplained); err != nil {
			return nil, err
		}
		if t != nil {
			x.Time = t.UTC()
		}
		x.Px = trimNum(x.Px)
		x.OKXSz = trimNum(x.OKXSz)
		x.Qty = trimNum(x.Qty)
		x.Fee = trimNum(x.Fee)
		out = append(out, x)
	}
	return out, rows.Err()
}

func trimNum(s string) string {
	if s == "" {
		return s
	}
	if d, err := decimal.NewFromString(s); err == nil {
		return d.String()
	}
	return s
}
