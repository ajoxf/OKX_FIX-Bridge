package okx

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestParseInstIDCode(t *testing.T) {
	data := []byte(`[
	 {"instId":"BTC-USDT","instType":"SPOT","state":"live","tickSz":"0.1","lotSz":"0.00000001","minSz":"0.00001","instIdCode":1000123},
	 {"instId":"ETH-USDT","instType":"SPOT","state":"live","tickSz":"0.01","lotSz":"0.000001","minSz":"0.0001","instIdCode":"2000456"},
	 {"instId":"SOL-USDT","instType":"SPOT","state":"live","tickSz":"0.01","lotSz":"0.000001","minSz":"0.0001","instIdCode":null},
	 {"instId":"XRP-USDT","instType":"SPOT","state":"live","tickSz":"0.0001","lotSz":"0.000001","minSz":"0.0001"}]`)
	specs, err := ParseInstruments(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{1000123, 2000456, 0, 0}
	for i, s := range specs {
		if s.InstIDCode != want[i] {
			t.Errorf("%s: instIdCode %d, want %d", s.InstID, s.InstIDCode, want[i])
		}
	}
	a, err := BuildOrderArgs(OrderInput{Spec: specs[0], TdMode: "cash", PosMode: PosModeNet, ClOrdID: "abc123", Side: Buy,
		OrdType: OrdIOC, BaseQty: decimal.RequireFromString("0.001"), LimitPx: decimal.RequireFromString("50000")})
	if err != nil || a.InstIDCode != 1000123 || a.InstID != "BTC-USDT" {
		t.Fatalf("order args: %+v %v", a, err)
	}
}
