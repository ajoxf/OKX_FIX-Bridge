package okx

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestParseSpotFees(t *testing.T) {
	f, err := ParseSpotFees([]byte(`[{"level":"Lv1","taker":"-0.001","maker":"-0.0008","instType":"SPOT",
	  "feeGroup":[{"groupId":"1","taker":"-0.001","maker":"-0.0008"},{"groupId":"2","taker":"-0.0015","maker":"-0.001"},{"groupId":"3","taker":"0.0001","maker":"0.0002"}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	if !f.Taker("1").Equal(decimal.RequireFromString("0.001")) || !f.Taker("2").Equal(decimal.RequireFromString("0.0015")) ||
		!f.Taker("3").IsZero() || !f.Taker("").Equal(decimal.RequireFromString("0.0015")) || !f.Taker("9").Equal(f.Max) {
		t.Fatalf("fees: %+v", f)
	}
	if _, err := ParseSpotFees([]byte(`[{"taker":""}]`)); err == nil {
		t.Fatal("empty rates accepted")
	}
}

func TestGrossUpBuy(t *testing.T) {
	spot := InstrumentSpec{InstType: "SPOT", LotSz: decimal.RequireFromString("0.00000001")}
	d := decimal.RequireFromString
	for _, c := range []struct{ base, fee string }{
		{"0.001", "0.001"}, {"1", "0.001"}, {"0.12345678", "0.0015"}, {"0.5", "0"},
	} {
		got := GrossUpBuy(spot, d(c.base), d(c.fee))
		// Received after the fee must cover the base asked for.
		if got.Mul(decimal.NewFromInt(1).Sub(d(c.fee))).LessThan(d(c.base)) {
			t.Fatalf("%s: %s leaves less than asked after the fee", c.base, got)
		}
		if !got.Mod(spot.LotSz).IsZero() {
			t.Fatalf("%s: %s not on the lot", c.base, got)
		}
		if c.fee == "0" && !got.Equal(d(c.base)) {
			t.Fatalf("no fee changed %s to %s", c.base, got)
		}
	}
	if got := GrossUpBuy(spot, d("0.001"), d("0.001")); got.String() != "0.00100101" {
		t.Fatalf("0.001 -> %s", got)
	}
	swap := InstrumentSpec{InstType: "SWAP", LotSz: d("0.01")}
	if !GrossUpBuy(swap, d("1"), d("0.001")).Equal(d("1")) {
		t.Fatal("swap changed")
	}
}
