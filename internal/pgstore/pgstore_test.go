package pgstore

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

// testPool connects to OKXBRIDGE_TEST_PG_DSN in a fresh schema, or skips.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("OKXBRIDGE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("OKXBRIDGE_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func count(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestProjection(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil { // idempotent
		t.Fatal(err)
	}
	c := jstest.Start(t, 1)
	j, err := journal.Connect(ctx, journal.Config{URLs: c.URLs(), Prefix: "pgt", Replicas: 1, Node: "a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	n := orders.NewOrder{Session: "S", ClOrdID: "o1", Symbol: "BTCUSD", Side: '1', OrdType: '2', TIF: '1',
		Qty: decimal.RequireFromString("0.5"), Price: decimal.RequireFromString("49990")}
	must := func(_ uint64, err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(j.Append(orders.KindHubNew, orders.NewRecord{N: n, OKXID: "BA1", OKXType: "limit", Base: n.Qty, Sent: time.Now()}))
	fill := okx.OrderUpdate{InstID: "BTC-USDT", ClOrdID: "BA1", OrdID: "500", Side: "buy", TradeID: "t1", FillPx: "49990", FillSz: "0.5", FillTime: "1700000000000",
		ExecType: "T", FillFee: "-0.0005", FillFeeCcy: "BTC"}
	must(j.Append(orders.KindOKXUpdate, orders.UpdateRecord{U: fill}))
	must(j.Append(orders.KindOKXUpdate, orders.UpdateRecord{U: fill})) // the same push from a second link
	rep := orders.ExecReport{Session: "S", ClOrdID: "o1", OrderID: "500", ExecID: "T-BA1-t1", ExecType: 'F', OrdStatus: '2',
		Symbol: "BTCUSD", Side: '1', OrderQty: "0.5", CumQty: "0.5", LeavesQty: "0", AvgPx: "49990", LastPx: "49990", LastQty: "0.5", TransactTime: time.Now()}
	must(j.Append(orders.KindOutExec, rep))
	must(j.Append(orders.KindOutExec, rep)) // resent after a failover
	must(j.Append(orders.KindOKXFills, orders.FillsRecord{Account: "OKX-UAT", Fills: []okx.Fill{
		{InstID: "BTC-USDT", TradeID: "t1", ClOrdID: "BA1", FillPx: "49990", FillSz: "0.5"},
		{InstID: "BTC-USDT-SWAP", TradeID: "x9", FillPx: "50010", FillSz: "7", Side: "sell", ExecType: "M", Fee: "-2.8", FeeCcy: "USDT"},
	}}))
	must(j.Append(orders.KindOutUnexpl, orders.UnexplainedFill{Account: "OKX-UAT", InstID: "BTC-USDT-SWAP", TradeID: "x9", Px: "50010", Qty: "0.07", Side: '2', Time: time.Now()}))
	must(j.Append(orders.KindOutCxlRej, orders.CancelReject{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1", OrderID: "500", OrdStatus: '2', ResponseTo: '1', Reason: 0, Text: "too late", TransactTime: time.Now()}))

	p := &Projector{Pool: pool, JS: j.JetStream(), Stream: j.Stream()}
	for i := 0; i < 5; i++ {
		if _, err := p.Step(ctx, 3, 200*time.Millisecond); err != nil { // small batches
			t.Fatal(err)
		}
	}
	if p.Lag() != 0 || p.Applied() != 8 {
		t.Fatalf("lag %d applied %d", p.Lag(), p.Applied())
	}
	if got := count(t, pool, `SELECT count(*) FROM order_requests WHERE okx_clordid='BA1' AND hub_clordid='o1' AND price=49990`); got != 1 {
		t.Fatalf("order_requests = %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM fills WHERE trade_id='t1' AND account='OKX-UAT' AND fill_sz=0.5`); got != 1 {
		t.Fatalf("fills t1 = %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM fills WHERE trade_id='t1' AND liquidity='taker' AND fee=-0.0005 AND fee_ccy='BTC'`); got != 1 {
		t.Fatalf("t1 fee: %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM fills WHERE trade_id='x9' AND liquidity='maker' AND fee=-2.8 AND fee_ccy='USDT'`); got != 1 {
		t.Fatalf("x9 fee: %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM fills WHERE trade_id='x9' AND unexplained AND fill_sz=7`); got != 1 {
		t.Fatalf("unexplained fill = %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM execution_reports WHERE exec_id='T-BA1-t1' AND last_qty=0.5`); got != 1 {
		t.Fatalf("execution_reports = %d", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM cancel_rejects WHERE hub_clordid='c1'`); got != 1 {
		t.Fatalf("cancel_rejects = %d", got)
	}
	// A new projector (another node) resumes from the stored position.
	p2 := &Projector{Pool: pool, JS: j.JetStream(), Stream: j.Stream()}
	if n, err := p2.Step(ctx, 100, 200*time.Millisecond); err != nil || n != 0 {
		t.Fatalf("re-projected %d entries (%v)", n, err)
	}
}
