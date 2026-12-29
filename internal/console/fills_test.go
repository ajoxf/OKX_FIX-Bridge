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

func TestOrdersTab(t *testing.T) {
	e := newEnv(t)
	_, vs := e.onboard("vic", RoleViewer)
	viewer := e.login("vic", vs)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	e.be.orderRows = []orders.OrderRow{
		{Key: "s|c3", ClOrdID: "c3", Symbol: "BTC-USDT", Status: "rejected", Text: "order quantity 0.002 exceeds the limit of 0.001 for BTC-USDT", First: at, Last: at},
		{Key: "s|c2", ClOrdID: "c2", Symbol: "BTC-USDT", Status: "rejected", Text: "order quantity 0.005 exceeds the limit of 0.001 for BTC-USDT", First: at, Last: at},
		{Key: "s|c1", ClOrdID: "=c1", Symbol: "BTC-USDT", Status: "filled", Filled: "0.001", AvgPx: "94000", First: at, Last: at},
	}
	st, v := viewer.do("GET", "/api/orders?day=2026-12-29&status=rejected&symbol=btc", nil)
	if st != 200 || v["total_rows"].(float64) != 3 {
		t.Fatalf("orders: %d %v", st, v)
	}
	if q := e.be.lastOrderQuery; q.Status != "rejected" || q.Symbol != "btc" || !q.From.Equal(at.Truncate(24*time.Hour)) {
		t.Fatalf("query: %+v", q)
	}
	sum := v["summary"].(map[string]any)
	reasons := sum["reasons"].([]any)
	if sum["by_status"].(map[string]any)["rejected"].(float64) != 2 || len(reasons) != 1 ||
		reasons[0].(map[string]any)["count"].(float64) != 2 || !strings.Contains(reasons[0].(map[string]any)["text"].(string), "exceeds the limit") {
		t.Fatalf("summary: %v", sum)
	}
	if st, _ := viewer.do("GET", "/api/orders?status=lost", nil); st != 400 {
		t.Fatalf("bad status: %d", st)
	}
	req, _ := http.NewRequest("GET", viewer.e.srv.URL+"/api/orders.csv?day=2026-12-29", nil)
	resp, err := viewer.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if resp.StatusCode != 200 || len(lines) != 4 || !strings.Contains(lines[1], "'=c1") || !strings.Contains(lines[0], "received_utc") {
		t.Fatalf("csv:\n%s", b)
	}
	if a := e.audits("orders.export"); len(a) != 1 {
		t.Fatalf("audit: %+v", a)
	}
}
