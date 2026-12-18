package bridge

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

func scrape(t *testing.T, b *Bridge) string {
	t.Helper()
	rec := httptest.NewRecorder()
	b.MetricsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)
	return string(body)
}

func TestMetrics(t *testing.T) {
	e := tradeEnv(t)
	send(t, e, hubsim.Order{ClOrdID: "m1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	send(t, e, hubsim.Order{ClOrdID: "m2", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "52000"})
	waitFor(t, "CAA armed", func() bool {
		return strings.Contains(scrape(t, e.br), `okxbridge_cancel_all_after_armed{account="OKX-UAT"} 1`)
	})
	m := scrape(t, e.br)
	for _, want := range []string{
		"okxbridge_active 1",
		`okxbridge_fix_session_up{role="trade"`,
		`okxbridge_okx_order_links_ready{account="OKX-UAT"} 2`,
		`okxbridge_orders_total{event="filled"} 1`,
		`okxbridge_order_rejects_total{reason="price_collar"} 1`,
		`okxbridge_order_stage_seconds_count{stage="fix_to_okx"} 1`,
		`okxbridge_order_stage_seconds_count{stage="okx_ack"} 1`,
		`okxbridge_rate_limit_headroom{bucket="o|OKX-UAT|BTC-USDT"}`,
		`okxbridge_marketdata_total{event="published"}`,
		"go_goroutines",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %q in:\n%s", want, grepLines(m, "stage_seconds_count"))
		}
	}

	// Every metric the shipped alert rules use must exist.
	if err := e.br.Reconcile(context.Background(), "OKX-UAT"); err != nil {
		t.Fatal(err)
	}
	m = scrape(t, e.br)
	rules, err := os.ReadFile("../../deploy/prometheus/alerts.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range regexp.MustCompile(`okxbridge_[a-z_]+`).FindAllString(string(rules), -1) {
		base := strings.TrimSuffix(name, "_bucket")
		if !strings.Contains(m, "# TYPE "+base+" ") {
			t.Errorf("alert rules use %s, which the bridge does not export", name)
		}
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
