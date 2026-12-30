package console

import (
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

func TestSlippage(t *testing.T) {
	rows := []orders.OrderRow{
		{Symbol: "BTC-USDT", Side: "buy", Price: "50000", AvgPx: "50010", Filled: "0.1", Status: "filled"},      // paid 10 more: worse
		{Symbol: "BTC-USDT", Side: "sell", Price: "50000", AvgPx: "50005", Filled: "0.1", Status: "filled"},     // sold 5 higher: better
		{Symbol: "BTC-USDT-SWAP", Side: "buy", Price: "50000", AvgPx: "50000", Filled: "0.2", Status: "filled"}, // same
		{Symbol: "BTC-USDT", Side: "buy", Price: "50000", AvgPx: "0", Filled: "0", Status: "rejected"},          // not measured
		{Symbol: "BTC-USDT", Side: "buy", Price: "", AvgPx: "50000", Filled: "0.1", Status: "filled"},           // no order price
	}
	v := viewOrders(rows, nil)
	if v[0].SlipBps != "-2" || v[0].SlipAmt != "-1" || v[0].SlipCcy != "USDT" || v[1].SlipBps != "1" || v[1].SlipAmt != "0.5" ||
		v[2].SlipBps != "0" || v[3].SlipBps != "" || v[4].SlipBps != "" {
		t.Fatalf("rows %+v", v)
	}
	s := summarizeSlippage(rows)
	// Weighted by value: (-2*5000 + 1*5000 + 0*10000) / 20000 = -0.25 bps.
	if s.Measured != 3 || s.Better != 1 || s.Same != 1 || s.Worse != 1 || s.AvgBps != "-0.25" || s.WorstBps != "-2" || s.BestBps != "1" ||
		len(s.Net) != 1 || s.Net[0].Amount != "-0.5" {
		t.Fatalf("summary %+v", s)
	}
}

func TestOrderFees(t *testing.T) {
	fills := []FillRow{
		{FillView: orders.FillView{ClOrdID: "a", Fee: "-0.000001", FeeCcy: "BTC", Liquidity: "taker"}},
		{FillView: orders.FillView{ClOrdID: "a", Fee: "-0.0000005", FeeCcy: "BTC", Liquidity: "taker"}},
		{FillView: orders.FillView{ClOrdID: "b", Fee: "-0.04", FeeCcy: "USDT", Liquidity: "maker"}},
		{FillView: orders.FillView{ClOrdID: "b", Fee: "-0.05", FeeCcy: "USDT", Liquidity: "taker"}},
	}
	rows := []orders.OrderRow{{ClOrdID: "a", Filled: "0.001"}, {ClOrdID: "b", Filled: "0.002"}, {ClOrdID: "c", Filled: "0"}}
	v := viewOrders(rows, feesByOrder(fills))
	if v[0].Fee != "-0.0000015 BTC" || v[0].Liquidity != "taker" || v[1].Fee != "-0.09 USDT" || v[1].Liquidity != "mixed" || v[2].Fee != "" {
		t.Fatalf("fees %+v", v)
	}
}
