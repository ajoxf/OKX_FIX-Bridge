// Package pgstore keeps a queryable copy of the journal in PostgreSQL: order
// requests, execution reports, fills (one row per OKX tradeId) and cancel
// rejects. The journal on JetStream is the source of truth and is written
// before anything is sent; the projector follows it moments later, on the
// active node, exactly once per entry (position committed in the same
// transaction).
//
// Migrations are SQL files in goose format (-- +goose Up / Down) applied by a
// small built-in runner; goose itself could not be fetched in the build
// environment and can replace the runner without changing the files.
package pgstore

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migrate applies pending migrations (Up sections) in order.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version bigint PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		v, err := strconv.ParseInt(strings.SplitN(e.Name(), "_", 2)[0], 10, 64)
		if err != nil {
			return fmt.Errorf("migration %s: bad version", e.Name())
		}
		var done bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, v).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		b, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return err
		}
		up := string(b)
		if i := strings.Index(up, "-- +goose Down"); i >= 0 {
			up = up[:i]
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, up); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %s: %w", e.Name(), err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Projector copies journal entries into Postgres.
type Projector struct {
	Pool    *pgxpool.Pool
	JS      jetstream.JetStream
	Stream  string
	Name    string // position row and durable consumer name
	Log     *slog.Logger
	lag     atomic.Int64
	applied atomic.Uint64
}

// Lag is the number of journal entries not yet in Postgres (last pass).
func (p *Projector) Lag() int64 { return p.lag.Load() }

// Applied counts entries written since start.
func (p *Projector) Applied() uint64 { return p.applied.Load() }

// Run follows the journal until ctx ends.
func (p *Projector) Run(ctx context.Context) {
	if p.Name == "" {
		p.Name = "pg-projector"
	}
	if p.Log == nil {
		p.Log = slog.Default()
	}
	failing := false
	for ctx.Err() == nil {
		n, err := p.Step(ctx, 500, time.Second)
		if err != nil && ctx.Err() == nil {
			if !failing {
				p.Log.Error("postgres projection failing; journal is unaffected, will retry", "err", err)
			}
			failing = true
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		if failing && err == nil {
			p.Log.Info("postgres projection recovered")
		}
		failing = false
		if n == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

// Step projects up to max entries after the stored position and returns how
// many were applied.
func (p *Projector) Step(ctx context.Context, max int, wait time.Duration) (int, error) {
	if p.Name == "" {
		p.Name = "pg-projector"
	}
	var pos int64
	err := p.Pool.QueryRow(ctx, `SELECT journal_seq FROM projector_position WHERE name = $1`, p.Name).Scan(&pos)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	st, err := p.JS.Stream(ctx, p.Stream)
	if err != nil {
		return 0, err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return 0, err
	}
	last := int64(info.State.LastSeq)
	p.lag.Store(last - pos)
	if last <= pos {
		return 0, nil
	}
	start := uint64(pos + 1)
	if first := info.State.FirstSeq; start < first {
		p.Log.Warn("journal entries expired before projection", "from", start, "first_available", first)
		start = first
	}
	c, err := st.CreateConsumer(ctx, jetstream.ConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: start,
		AckPolicy: jetstream.AckNonePolicy, InactiveThreshold: 30 * time.Second, MemoryStorage: true, Replicas: 1,
	})
	if err != nil {
		return 0, err
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = st.DeleteConsumer(dctx, c.CachedInfo().Name)
	}()
	batch, err := c.Fetch(max, jetstream.FetchMaxWait(wait))
	if err != nil {
		return 0, err
	}
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	n := 0
	var top uint64
	for m := range batch.Messages() {
		md, err := m.Metadata()
		if err != nil {
			return 0, err
		}
		rs, err := journal.Decode(m.Data())
		if err != nil {
			return 0, fmt.Errorf("journal entry %d: %w", md.Sequence.Stream, err)
		}
		// Records of one batch message share its journal_seq.
		for _, r := range rs {
			if err := apply(ctx, tx, md.Sequence.Stream, r); err != nil {
				return 0, fmt.Errorf("journal entry %d (%s): %w", md.Sequence.Stream, r.Kind, err)
			}
		}
		top = md.Sequence.Stream
		n++
	}
	if err := batch.Error(); err != nil && n == 0 {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO projector_position (name, journal_seq) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET journal_seq = EXCLUDED.journal_seq`, p.Name, int64(top)); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	p.applied.Add(uint64(n))
	p.lag.Store(last - int64(top))
	return n, nil
}

// liq turns OKX's execType into maker / taker.
func liq(execType string) string {
	switch execType {
	case "M":
		return "maker"
	case "T":
		return "taker"
	}
	return ""
}

func num(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func msTime(s string) any {
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms == 0 {
		return nil
	}
	return time.UnixMilli(ms).UTC()
}

func ch(b byte) string {
	if b == 0 {
		return ""
	}
	return string(b)
}

func apply(ctx context.Context, tx pgx.Tx, seq uint64, r journal.Record) error {
	switch r.Kind {
	case orders.KindHubNew:
		var v orders.NewRecord
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		n := v.N
		var price any
		if !n.Price.IsZero() {
			price = n.Price.String()
		}
		_, err := tx.Exec(ctx, `INSERT INTO order_requests (okx_clordid, session, hub_clordid, on_behalf_of, account, symbol, side,
			ord_type, tif, qty, price, base_qty, okx_ord_type, sent_at, node, journal_seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11::numeric,$12::numeric,$13,$14,$15,$16) ON CONFLICT (okx_clordid) DO NOTHING`,
			v.OKXID, n.Session, n.ClOrdID, n.OnBehalfOf, n.Account, n.Symbol, ch(n.Side), ch(n.OrdType), ch(n.TIF),
			n.Qty.String(), price, v.Base.String(), v.OKXType, v.Sent.UTC(), r.Node, int64(seq))
		return err
	case orders.KindOKXUpdate:
		var v orders.UpdateRecord
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		u := v.U
		if u.TradeID == "" || u.FillSz == "" || u.FillSz == "0" {
			return nil
		}
		_, err := tx.Exec(ctx, `INSERT INTO fills (inst_id, trade_id, okx_clordid, okx_ord_id, side, fill_px, fill_sz, fill_time, journal_seq,
			liquidity, fee, fee_ccy)
			VALUES ($1,$2,$3,$4,$5,$6::numeric,$7::numeric,$8,$9,$10,$11::numeric,$12)
			ON CONFLICT (inst_id, trade_id) DO UPDATE SET liquidity = EXCLUDED.liquidity, fee = EXCLUDED.fee, fee_ccy = EXCLUDED.fee_ccy
			WHERE fills.fee IS NULL AND EXCLUDED.fee IS NOT NULL`,
			u.InstID, u.TradeID, u.ClOrdID, u.OrdID, u.Side, u.FillPx, u.FillSz, msTime(u.FillTime), int64(seq),
			liq(u.ExecType), num(u.FillFee), u.FillFeeCcy)
		return err
	case orders.KindOKXFills:
		var v orders.FillsRecord
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		for _, f := range v.Fills {
			if _, err := tx.Exec(ctx, `INSERT INTO fills (inst_id, trade_id, okx_clordid, okx_ord_id, account, side, fill_px, fill_sz, fill_time, journal_seq,
				liquidity, fee, fee_ccy)
				VALUES ($1,$2,$3,$4,$5,$6,$7::numeric,$8::numeric,$9,$10,$11,$12::numeric,$13)
				ON CONFLICT (inst_id, trade_id) DO UPDATE SET
					account = CASE WHEN fills.account = '' THEN EXCLUDED.account ELSE fills.account END,
					liquidity = CASE WHEN fills.liquidity = '' THEN EXCLUDED.liquidity ELSE fills.liquidity END,
					fee = COALESCE(fills.fee, EXCLUDED.fee),
					fee_ccy = CASE WHEN fills.fee_ccy = '' THEN EXCLUDED.fee_ccy ELSE fills.fee_ccy END`,
				f.InstID, f.TradeID, f.ClOrdID, f.OrdID, v.Account, f.Side, f.FillPx, f.FillSz, msTime(f.Ts), int64(seq),
				liq(f.ExecType), num(f.Fee), f.FeeCcy); err != nil {
				return err
			}
		}
		return nil
	case orders.KindOutExec:
		var e orders.ExecReport
		if err := json.Unmarshal(r.Data, &e); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO execution_reports (session, exec_id, hub_clordid, orig_clordid, order_id, exec_type, ord_status,
			symbol, side, order_qty, price, cum_qty, leaves_qty, avg_px, last_px, last_qty, text, on_behalf_of, account, poss_resend,
			transact_time, journal_seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11::numeric,$12::numeric,$13::numeric,$14::numeric,$15::numeric,$16::numeric,
			$17,$18,$19,$20,$21,$22) ON CONFLICT (session, exec_id) DO NOTHING`,
			e.Session, e.ExecID, e.ClOrdID, e.OrigClOrdID, e.OrderID, ch(e.ExecType), ch(e.OrdStatus), e.Symbol, ch(e.Side),
			num(e.OrderQty), num(e.Price), num(e.CumQty), num(e.LeavesQty), num(e.AvgPx), num(e.LastPx), num(e.LastQty),
			e.Text, e.OnBehalfOf, e.Account, e.PossResend, e.TransactTime.UTC(), int64(seq))
		return err
	case orders.KindOutCxlRej:
		var c orders.CancelReject
		if err := json.Unmarshal(r.Data, &c); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO cancel_rejects (session, hub_clordid, orig_clordid, order_id, ord_status, response_to, reason,
			text, transact_time, journal_seq) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (session, hub_clordid) DO NOTHING`,
			c.Session, c.ClOrdID, c.OrigClOrdID, c.OrderID, ch(c.OrdStatus), ch(c.ResponseTo), c.Reason, c.Text, c.TransactTime.UTC(), int64(seq))
		return err
	case orders.KindOutUnexpl:
		var u orders.UnexplainedFill
		if err := json.Unmarshal(r.Data, &u); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO fills (inst_id, trade_id, okx_clordid, okx_ord_id, account, side, fill_px, fill_sz, fill_time, unexplained, journal_seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7::numeric,'0'::numeric,$8,true,$9)
			ON CONFLICT (inst_id, trade_id) DO UPDATE SET unexplained = true`,
			u.InstID, u.TradeID, u.ClOrdID, u.OrdID, u.Account, ch(u.Side), num(u.Px), u.Time.UTC(), int64(seq))
		return err
	}
	return nil
}
