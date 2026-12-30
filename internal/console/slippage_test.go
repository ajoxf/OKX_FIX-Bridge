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
	v := viewOrders(rows)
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
