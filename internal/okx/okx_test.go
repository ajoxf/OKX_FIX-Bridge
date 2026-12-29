package okx

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

var (
	spotBTC = InstrumentSpec{InstID: "BTC-USDT", InstType: "SPOT", State: "live", TickSz: d("0.1"), LotSz: d("0.00000001"), MinSz: d("0.00001")}
	swapBTC = InstrumentSpec{InstID: "BTC-USDT-SWAP", InstType: "SWAP", State: "live", TickSz: d("0.1"), LotSz: d("0.01"), MinSz: d("0.01"), CtVal: d("0.01"), CtValCcy: "BTC", CtType: "linear"}
)

func TestParseInstruments(t *testing.T) {
	raw := json.RawMessage(`[{"instId":"BTC-USDT-SWAP","instType":"SWAP","state":"live","tickSz":"0.1","lotSz":"0.01","minSz":"0.01","ctVal":"0.01","ctValCcy":"BTC","ctType":"linear"},
	                         {"instId":"BTC-USDT","instType":"SPOT","state":"live","tickSz":"0.1","lotSz":"0.00000001","minSz":"0.00001","ctVal":"","ctValCcy":"","ctType":""}]`)
	specs, err := ParseInstruments(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 || !specs[0].CtVal.Equal(d("0.01")) || specs[1].IsDerivative() {
		t.Fatalf("unexpected specs: %+v", specs)
	}
}

// OKX lists every instrument of a type; one Nexus cannot trade (inverse, or
// a field left empty) is marked, not fatal, so the others still load.
func TestParseInstrumentsMarksUnusable(t *testing.T) {
	raw := json.RawMessage(`[{"instId":"BTC-USD-SWAP","instType":"SWAP","state":"live","tickSz":"0.1","lotSz":"1","minSz":"1","ctVal":"100","ctValCcy":"USD","ctType":"inverse"},
	                         {"instId":"NEW-USDT-SWAP","instType":"SWAP","state":"preopen","tickSz":"","lotSz":"1","minSz":"1","ctVal":"1","ctValCcy":"NEW","ctType":"linear"},
	                         {"instId":"BTC-USDT-SWAP","instType":"SWAP","state":"live","tickSz":"0.1","lotSz":"0.01","minSz":"0.01","ctVal":"0.01","ctValCcy":"BTC","ctType":"linear"}]`)
	specs, err := ParseInstruments(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 3 || !strings.Contains(specs[0].Problem, "inverse") || !strings.Contains(specs[1].Problem, "tickSz") || specs[2].Problem != "" {
		t.Fatalf("specs: %+v", specs)
	}
}

func TestBaseToSzSwap(t *testing.T) {
	cases := []struct {
		base, want string
		err        error
	}{
		{"0.5", "50", nil}, // 0.5 BTC = 50 contracts
		{"1", "100", nil},
		{"0.0001", "0.01", nil}, // 0.01 contracts, on the lot grid
		{"0.00001", "", ErrBelowMinimum},
		{"0.000105", "", ErrNotLotMultiple}, // 0.0105 contracts: off the 0.01 lot grid
		{"0", "", ErrNotPositive},
	}
	for _, c := range cases {
		got, err := swapBTC.BaseToSz(d(c.base))
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("BaseToSz(%s) err = %v, want %v", c.base, err, c.err)
			}
			continue
		}
		if err != nil || !got.Equal(d(c.want)) {
			t.Errorf("BaseToSz(%s) = %s, %v; want %s", c.base, got, err, c.want)
		}
	}
	if b := swapBTC.SzToBase(d("50")); !b.Equal(d("0.5")) {
		t.Errorf("SzToBase(50) = %s", b)
	}
}

func TestBaseToSzSpot(t *testing.T) {
	if sz, err := spotBTC.BaseToSz(d("0.12345678")); err != nil || spotBTC.FormatSz(sz) != "0.12345678" {
		t.Fatalf("got %s %v", sz, err)
	}
	if _, err := spotBTC.BaseToSz(d("0.123456789")); !errors.Is(err, ErrNotLotMultiple) {
		t.Fatalf("expected lot error, got %v", err)
	}
	// Tiny sizes must never print in exponent form.
	tiny := InstrumentSpec{InstID: "X-USDT", InstType: "SPOT", TickSz: d("0.0001"), LotSz: d("0.00000001"), MinSz: d("0.00000001")}
	if s := tiny.FormatSz(d("0.00000001")); s != "0.00000001" {
		t.Fatalf("FormatSz = %s", s)
	}
}

func TestCheckPrice(t *testing.T) {
	if s, err := swapBTC.CheckPrice(d("50912.4")); err != nil || s != "50912.4" {
		t.Fatalf("got %s %v", s, err)
	}
	if s, err := swapBTC.CheckPrice(d("50912")); err != nil || s != "50912.0" {
		t.Fatalf("got %s %v", s, err)
	}
	if _, err := swapBTC.CheckPrice(d("50912.45")); !errors.Is(err, ErrOffTick) {
		t.Fatalf("expected off-tick error, got %v", err)
	}
}

func TestMapOrdType(t *testing.T) {
	cases := []struct {
		ord, tif byte
		inst     string
		want     string
		bad      bool
	}{
		{'2', '3', "", OrdIOC, false},
		{'2', '4', "", OrdFOK, false},
		{'2', '1', "", OrdLimit, false},
		{'2', 0, "", OrdLimit, false},
		{'2', '1', "6", OrdPostOnly, false},
		{'1', '3', "", OrdMarket, false},
		{'2', '3', "6", "", true},
		{'1', '1', "6", "", true},
		{'3', '1', "", "", true}, // stop
		{'2', '6', "", "", true}, // GTD
	}
	for _, c := range cases {
		got, err := MapOrdType(c.ord, c.tif, c.inst)
		if c.bad {
			if !errors.Is(err, ErrUnsupportedOrder) {
				t.Errorf("MapOrdType(%c,%c,%q) err = %v, want unsupported", c.ord, c.tif, c.inst, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("MapOrdType(%c,%c,%q) = %s, %v; want %s", c.ord, c.tif, c.inst, got, err, c.want)
		}
	}
}

func baseInput() OrderInput {
	return OrderInput{Spec: swapBTC, TdMode: "cross", PosMode: PosModeNet, ClOrdID: "BAabc0001", Side: Buy, OrdType: OrdIOC, BaseQty: d("0.5"), LimitPx: d("50000.1"), QuoteCcy: "USDT"}
}

func TestBuildOrderArgsSwapIOC(t *testing.T) {
	a, err := BuildOrderArgs(baseInput())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(a)
	want := `{"instId":"BTC-USDT-SWAP","tdMode":"cross","clOrdId":"BAabc0001","side":"buy","ordType":"ioc","sz":"50.00","px":"50000.1"}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestBuildOrderArgsSpotMarketCash(t *testing.T) {
	in := baseInput()
	in.Spec, in.TdMode, in.OrdType, in.LimitPx = spotBTC, "cash", OrdMarket, decimal.Zero
	a, err := BuildOrderArgs(in)
	if err != nil {
		t.Fatal(err)
	}
	if a.TgtCcy != "base_ccy" || a.Px != "" || a.Sz != "0.50000000" {
		t.Fatalf("unexpected args %+v", a)
	}
}

func TestBuildOrderArgsGuards(t *testing.T) {
	mut := map[string]func(*OrderInput){
		"hedge mode":        func(i *OrderInput) { i.PosMode = PosModeLongShort },
		"bad clOrdId":       func(i *OrderInput) { i.ClOrdID = "has-dash" },
		"long clOrdId":      func(i *OrderInput) { i.ClOrdID = strings.Repeat("a", 33) },
		"swap cash":         func(i *OrderInput) { i.TdMode = "cash" },
		"market with price": func(i *OrderInput) { i.OrdType = OrdMarket },
		"off tick":          func(i *OrderInput) { i.LimitPx = d("50000.15") },
		"suspended":         func(i *OrderInput) { i.Spec.State = "suspend" },
		"margin spot mkt buy": func(i *OrderInput) {
			i.Spec, i.TdMode, i.OrdType, i.LimitPx = spotBTC, "cross", OrdMarket, decimal.Zero
		},
	}
	for name, f := range mut {
		in := baseInput()
		f(&in)
		if _, err := BuildOrderArgs(in); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestMarginSpotLimitCarriesCcy(t *testing.T) {
	in := baseInput()
	in.Spec, in.TdMode, in.BaseQty = spotBTC, "cross", d("0.5")
	a, err := BuildOrderArgs(in)
	if err != nil || a.Ccy != "USDT" || a.TgtCcy != "" {
		t.Fatalf("got %+v %v", a, err)
	}
}

func TestClOrdIDGen(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	g, err := NewClOrdIDGen("BA", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i := 0; i < 5000; i++ { // more than one millisecond's worth at a fixed clock
		id := g.Next()
		if !ValidClOrdID(id) {
			t.Fatalf("invalid id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if _, err := NewClOrdIDGen("1A", nil); err == nil {
		t.Fatal("tag must start with a letter")
	}
	if _, err := NewClOrdIDGen("B-", nil); err == nil {
		t.Fatal("expected bad tag error")
	}
}

func TestClOrdIDGenClockBackwards(t *testing.T) {
	ts := time.Unix(1_700_000_000, 0)
	g, _ := NewClOrdIDGen("BB", func() time.Time { return ts })
	a := g.Next()
	ts = ts.Add(-time.Second)
	b := g.Next()
	if a == b {
		t.Fatal("clock going backwards produced a duplicate")
	}
}

func TestExplainCancel(t *testing.T) {
	if got := ExplainCancel("14", ""); !strings.Contains(got, "IOC order: unfilled part cancelled (OKX cancelSource 14)") {
		t.Errorf("got %q", got)
	}
	if got := ExplainCancel("31", "This post-only order will take liquidity"); !strings.HasPrefix(got, "This post-only") {
		t.Errorf("OKX text must win, got %q", got)
	}
	// OKX's table: 20 is Cancel All After, 31 is the post-only cancel.
	if got := ExplainCancel("20", ""); !strings.Contains(got, "Cancel All After triggered") {
		t.Errorf("code 20: got %q", got)
	}
	if got := ExplainCancel("31", ""); !strings.Contains(got, "post-only order would have taken liquidity") {
		t.Errorf("code 31: got %q", got)
	}
	if got := ExplainReject("51008", "Order failed. Insufficient balance"); got != "OKX 51008: Order failed. Insufficient balance" {
		t.Errorf("got %q", got)
	}
}

func TestResolveEndpoints(t *testing.T) {
	e, err := ResolveEndpoints("www.okx.com", false, "")
	if err != nil || e.WSPrivate != "wss://ws.okx.com:443/ws/v5/private" || e.Simulated || e.REST != "https://openapi.okx.com" {
		t.Fatalf("got %+v %v", e, err)
	}
	e, err = ResolveEndpoints("www.okx.com", true, "")
	if err != nil || e.WSPublic != "wss://wspap.okx.com:443/ws/v5/public" || !e.Simulated || e.REST != "https://openapi.okx.com" {
		t.Fatalf("got %+v %v", e, err)
	}
	if _, err := ResolveEndpoints("eea.okx.com", false, ""); err == nil {
		t.Fatal("eea without ws host must error")
	}
	if e, err := ResolveEndpoints("eea.okx.com", false, "wseea.okx.com"); err != nil || e.REST != "https://eea.okx.com" {
		t.Fatalf("regional REST must stay on its domain: %+v %v", e, err)
	}
}

func TestWindowLimiter(t *testing.T) {
	for _, n := range []int{3, 60, 1000} {
		l := WindowLimiter(n, 2*time.Second)
		start := time.Unix(1000, 0)
		got := 0
		// Hammer every millisecond for one window: never more than n.
		for ms := 0; ms <= 2000; ms++ {
			if l.AllowN(start.Add(time.Duration(ms)*time.Millisecond), 1) {
				got++
			}
		}
		if got > n || got < n-1 {
			t.Errorf("n=%d: %d allowed in one window", n, got)
		}
	}
}
