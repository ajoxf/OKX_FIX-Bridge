package fixserver

import (
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

func TestSymbolMap(t *testing.T) {
	m := NewSymbolMap(map[string]string{"BTCUSD": "BTC/USD", "ETHUSD": "ETHUSD", "XAUUSD": ""})
	fx := Dialect{Name: config.DialectFXCubic, Symbols: m}
	oz := Dialect{Name: config.DialectOneZero, Symbols: m}
	cases := []struct{ got, want string }{
		{fx.ToHub("BTC/USD"), "BTCUSD"}, {fx.FromHub("BTCUSD"), "BTC/USD"},
		{fx.ToHub("ETHUSD"), "ETHUSD"}, {fx.FromHub("XAUUSD"), "XAUUSD"}, {fx.ToHub("EURUSD"), "EURUSD"},
		{oz.ToHub("BTC/USD"), "BTC/USD"}, {oz.FromHub("BTCUSD"), "BTCUSD"},
		{Dialect{Name: config.DialectFXCubic}.FromHub("BTCUSD"), "BTCUSD"},
	}
	for i, c := range cases {
		if c.got != c.want {
			t.Errorf("case %d: %q, want %q", i, c.got, c.want)
		}
	}
	m.Set(map[string]string{"BTCUSD": "XBT"})
	if fx.FromHub("BTCUSD") != "XBT" || fx.ToHub("BTC/USD") != "BTC/USD" {
		t.Fatal("Set did not replace the names")
	}
}
