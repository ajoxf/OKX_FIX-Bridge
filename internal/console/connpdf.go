package console

import (
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

// connectionPDF serves the FIX connection details document for
// counterparties: host, ports, CompIDs, session settings, symbols and the
// markets open for trading with their limits. It never contains passwords.
func (c *Console) connectionPDF(w http.ResponseWriter, r *http.Request, who *caller) {
	cfg, err := c.effectiveConfig(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	cp := r.URL.Query().Get("counterparty")
	var sess []config.FIXSession
	for _, s := range cfg.FIX.Sessions {
		if cp == "" || counterpartyOf(s.TargetCompID) == cp {
			sess = append(sess, s)
		}
	}
	if len(sess) == 0 {
		fail(w, 404, "Counterparty not found: "+cp)
		return
	}
	cfg.FIX.Sessions = sess
	now := time.Now().UTC()
	b := connectionDoc(cfg, host, now, who.user.Username, cp)
	c.audit(r, who, "", "", "fix.details.download", "connection details "+cp, "ok", nil)
	name := "Nexus FIX connection details"
	if cp != "" {
		name += " " + safeFileName(cp)
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+" "+now.Format("2006-01-02")+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// counterpartyOf groups a counterparty's sessions: its TargetCompID without
// a trailing _Q, _T, _D or _DC (FXCUBIC_Q and FXCUBIC_T -> FXCUBIC).
func counterpartyOf(target string) string {
	for _, suf := range []string{"_DC", "_Q", "_T", "_D", "-DC", "-Q", "-T", "-D"} {
		if len(target) > len(suf) && strings.HasSuffix(strings.ToUpper(target), suf) {
			return target[:len(target)-len(suf)]
		}
	}
	return target
}

func safeFileName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == ' ' {
			return r
		}
		return '_'
	}, s)
}

func connectionDoc(cfg *config.Config, host string, now time.Time, by, counterparty string) []byte {
	title := "FIX connection details"
	if counterparty != "" {
		title += ": " + counterparty
	}
	d := newPDF("Nexus FIX Bridge - " + title + " - Confidential")
	d.title(title,
		"OKX liquidity through Nexus FIX Bridge. Generated "+now.Format("2 January 2006, 15:04")+" UTC by "+by+
			". The settings below are current at the time of generation.")

	ssl := "No"
	if cfg.FIX.TLS.Enabled {
		ssl = "Yes (TLS 1.2 or later)"
	}
	d.heading("1. Connection")
	d.kv([][2]string{
		{"Host", host},
		{"SSL / TLS", ssl},
		{"Connection type", "Nexus is the acceptor; your system initiates the connection"},
		{"Heartbeat interval", strconv.Itoa(cfg.FIX.HeartBtInt) + " seconds"},
		{"Session hours", "24 hours, 7 days a week (no scheduled reset)"},
		{"Timestamps", "UTC, millisecond precision"},
	}, false)

	d.heading("2. Sessions")
	d.para("Enter these values in your LP settings. SenderCompID and TargetCompID are shown from your side. " +
		"For FXCubic, use the ONEZERO provider type.")
	rows := [][]string{}
	for _, s := range cfg.FIX.Sessions {
		role := "Trade"
		switch s.Role {
		case config.RoleQuote:
			role = "Price"
		case config.RoleDropCopy:
			role = "Drop copy"
		}
		reset := "N"
		user := "-"
		format := "oneZero"
		if s.Dialect == config.DialectFXCubic {
			reset, format = "Y", "FXCubic API"
			if s.Username != "" {
				user = s.Username
			}
		}
		rows = append(rows, []string{role, format + ", " + cfg.FIX.BeginStringOf(s), strconv.Itoa(s.Port),
			s.TargetCompID, s.SenderCompID, user, reset})
	}
	d.table([]pdfCol{
		{"Session", 0.10, false}, {"Format", 0.17, false}, {"Port", 0.08, true},
		{"Your SenderCompID", 0.27, true}, {"Your TargetCompID", 0.19, true}, {"Username", 0.11, true}, {"Reset", 0.08, false},
	}, rows)
	d.para("Reset: ResetOnLogon (141). Passwords (tag 554) are given separately by telephone. " +
		"They are never included in this document or sent by email.")

	d.heading("3. Symbols and prices")
	d.para("Symbols use the OKX market names exactly, for example BTC-USDT (spot), BTC-USDT-SWAP (perpetual swap) " +
		"and BTC-USDT-250328 (dated future). Map each instrument 1:1 to its OKX name.")
	md := cfg.MarketData
	d.kv([][2]string{
		{"Price messages", "Market Data Request (V); Snapshot / Full Refresh (W); Request Reject (Y)"},
		{"Depth", strconv.Itoa(md.Depth) + " level(s) per side"},
		{"Update rate", "At most one snapshot per symbol every " + strconv.FormatInt(md.Throttle.Milliseconds(), 10) + " ms (latest price wins)"},
		{"Quantities", "Base currency (for example BTC), including swaps and futures"},
		{"Stale prices", "Withdrawn if OKX sends no update for " + strconv.FormatFloat(md.StaleAfter.Seconds(), 'f', -1, 64) + " s"},
	}, false)

	d.heading("4. Markets open for trading")
	type mk struct {
		sym string
		l   config.MarketLimits
	}
	var ms []mk
	for sym, l := range cfg.Risk.Markets {
		if l.Trading {
			ms = append(ms, mk{sym, l})
		}
	}
	for _, in := range cfg.Instruments {
		if in.Trading {
			ms = append(ms, mk{in.HubSymbol, limitsOf(cfg, in.HubSymbol)})
		}
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].sym < ms[j].sym })
	if len(ms) == 0 {
		d.para("No market is open for trading at present. Prices are available for every OKX market.")
	} else {
		d.para("Prices are available for every OKX market. Orders are accepted only for the markets below, within these limits:")
		rows = rows[:0]
		for _, m := range ms {
			rows = append(rows, []string{m.sym, orDash(m.l.MaxOrderQty.String()), orDash(m.l.MaxNetPosition.String()),
				orDash(m.l.PriceCollarPct.String()) + " %"})
		}
		d.table([]pdfCol{{"Symbol", 0.34, true}, {"Max order (base)", 0.22, false}, {"Max net position (base)", 0.26, false}, {"Price collar", 0.18, false}}, rows)
	}
	if cfg.LiveTest.Enabled && cfg.LiveTest.MaxOrderNotional.IsPositive() {
		d.para("Test period: each order is also limited to a value of " + cfg.LiveTest.MaxOrderNotional.String() + " in the quote currency (for example USDT).")
	}

	d.heading("5. Orders")
	d.kv([][2]string{
		{"Order types", "Limit (40=2) and market (40=1)"},
		{"Time in force", "IOC (59=3), FOK (59=4) and GTC (59=1); post-only with ExecInst 18=6"},
		{"Reports", "Execution Report (8) for every state change; ExecID is the OKX trade ID"},
		{"Cancel / replace", "Order Cancel Request (F), Cancel/Replace (G), Status Request (H)"},
		{"Rejections", "Rejected with the reason in Text (58); sizes and prices are never rounded"},
		{"Price collar", "Limit prices further than the collar from the OKX mid price are rejected"},
	}, false)
	if hasFXCubic(cfg) {
		d.para("Sessions in FXCubic API format: every order is fill-or-kill; market orders must carry a price (44); " +
			"cancel, replace and status requests are not supported.")
	}
	d.para("Nexus never re-prices, chases or resends an order. Unfilled IOC and FOK quantities are reported as cancelled with the OKX reason.")

	d.heading("6. First test")
	d.para("1. Log on to the price session and subscribe to one symbol open for trading; confirm prices arrive.\n" +
		"2. Log on to the trade session and send one small IOC buy within the limits above; confirm the fill report.\n" +
		"3. Sell the same quantity to close.\n" +
		"4. Send one order above the max order size; confirm it is rejected with a reason.")
	return d.bytes()
}

func orDash(s string) string {
	if s == "" || s == "0" {
		return "-"
	}
	return s
}

func hasFXCubic(cfg *config.Config) bool {
	for _, s := range cfg.FIX.Sessions {
		if strings.EqualFold(s.Dialect, config.DialectFXCubic) {
			return true
		}
	}
	return false
}
