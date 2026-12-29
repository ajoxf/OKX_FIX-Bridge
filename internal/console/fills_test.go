package console

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

func TestFillsTab(t *testing.T) {
	e := newEnv(t)
	_, vs := e.onboard("vic", RoleViewer)
	viewer := e.login("vic", vs)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	e.be.fillRows = []FillRow{
		{FillView: orders.FillView{Time: at.Add(time.Minute), ClOrdID: "=cmd", Client: "MM-1", Symbol: "BTC-USDT", Side: "sell", Qty: "0.5",
			Px: "100", Liquidity: "maker", Fee: "-0.04", FeeCcy: "USDT", TradeID: "t2", Account: "A"}, InstID: "BTC-USDT"},
		{FillView: orders.FillView{Time: at, ClOrdID: "c1", Client: "MM-1", Symbol: "BTC-USDT", Side: "buy", Qty: "1", Px: "90",
			Liquidity: "taker", Fee: "-0.001", FeeCcy: "BTC", TradeID: "t1", Account: "A"}, InstID: "BTC-USDT"},
		{FillView: orders.FillView{Time: at, ClOrdID: "c0", Symbol: "BTC-USDT", Side: "buy", Qty: "1", Px: "110", TradeID: "t0"}, InstID: "BTC-USDT"},
	}
	st, v := viewer.do("GET", "/api/fills?day=2026-12-29&symbol=btc&liquidity=maker", nil)
	if st != 200 || v["source"] != "database" || v["total_rows"].(float64) != 3 {
		t.Fatalf("fills: %d %v", st, v)
	}
	q := e.be.lastFillQuery
	if !q.From.Equal(time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)) || !q.To.Equal(q.From.AddDate(0, 0, 1)) || q.Symbol != "btc" || q.Liquidity != "maker" {
		t.Fatalf("query: %+v", q)
	}
	sum := v["summary"].(map[string]any)
	fees := sum["fees"].(map[string]any)
	if sum["maker"].(float64) != 1 || sum["taker"].(float64) != 1 || sum["unknown"].(float64) != 1 || fees["USDT"] != "-0.04" || fees["BTC"] != "-0.001" {
		t.Fatalf("summary: %v", sum)
	}
	s0 := sum["symbols"].([]any)[0].(map[string]any)
	if s0["bought"] != "2" || s0["buy_avg"] != "100" || s0["sold"] != "0.5" || s0["sell_avg"] != "100" {
		t.Fatalf("by symbol: %v", s0)
	}
	for _, bad := range []string{"day=29-12-2026", "day=2026-01-01&to=2026-06-01", "liquidity=x", "day=2026-02-01&to=2026-01-01"} {
		if st, _ := viewer.do("GET", "/api/fills?"+bad, nil); st != 400 {
			t.Errorf("%s accepted: %d", bad, st)
		}
	}

	// CSV: oldest first, formulas neutralised, export audited.
	req, _ := http.NewRequest("GET", viewer.e.srv.URL+"/api/fills.csv?day=2026-12-29&to=2026-12-30", nil)
	resp, err := viewer.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), "nexus-fills-2026-12-29-to-2026-12-30.csv") ||
		len(lines) != 4 || !strings.HasPrefix(lines[0], "time_utc,symbol") || !strings.Contains(lines[1], "t0") || !strings.Contains(lines[3], "'=cmd") ||
		!strings.Contains(lines[2], "taker,-0.001,BTC") {
		t.Fatalf("csv %d %q:\n%s", resp.StatusCode, resp.Header.Get("Content-Disposition"), b)
	}
	if a := e.audits("fills.export"); len(a) != 1 {
		t.Fatalf("audit: %+v", a)
	}
}
