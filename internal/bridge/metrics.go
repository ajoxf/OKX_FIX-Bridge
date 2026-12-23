package bridge

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const ns = "okxbridge"

// metrics holds the instruments the bridge updates as it runs. Counters that
// live elsewhere (router, market data, sessions) are read at scrape time by
// snapshotCollector, so the hot path does no extra work for them.
type metrics struct {
	reg        *prometheus.Registry
	latency    *prometheus.HistogramVec
	caa        *prometheus.CounterVec
	caaArmed   *prometheus.GaugeVec
	recon      *prometheus.CounterVec
	reconLast  *prometheus.GaugeVec
	reconBreak *prometheus.GaugeVec
}

func newMetrics(b *Bridge) *metrics {
	m := &metrics{reg: prometheus.NewRegistry()}
	m.latency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "order_stage_seconds",
		Help:    "Order path latency by stage: fix_to_okx (FIX order received to OKX request written), okx_ack (written to OKX acknowledgement).",
		Buckets: []float64{50e-6, 100e-6, 250e-6, 500e-6, 1e-3, 2.5e-3, 5e-3, 10e-3, 25e-3, 50e-3, 100e-3, 250e-3, 500e-3, 1, 2.5},
	}, []string{"stage"})
	m.caa = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "cancel_all_after_renewals_total",
		Help: "Cancel All After renewals sent to OKX, by result."}, []string{"account", "result"})
	m.caaArmed = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "cancel_all_after_armed",
		Help: "1 while this node keeps OKX's Cancel All After armed for the account."}, []string{"account"})
	m.recon = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "reconciliations_total",
		Help: "Reconciliation passes with OKX, by result."}, []string{"account", "result"})
	m.reconLast = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "reconciliation_last_success_timestamp_seconds",
		Help: "Unix time of the last successful reconciliation."}, []string{"account"})
	m.reconBreak = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "reconciliation_unknown_open_orders",
		Help: "Open orders at OKX the bridge does not know (last reconciliation)."}, []string{"account"})
	m.reg.MustRegister(m.latency, m.caa, m.caaArmed, m.recon, m.reconLast, m.reconBreak,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		snapshotCollector{b})
	return m
}

func (m *metrics) observe(stage string, d time.Duration) {
	m.latency.WithLabelValues(stage).Observe(d.Seconds())
}

// MetricsHandler serves Prometheus metrics.
func (b *Bridge) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(b.metrics.reg, promhttp.HandlerOpts{})
}

// snapshotCollector reads the bridge's state at scrape time.
type snapshotCollector struct{ b *Bridge }

var (
	descActive   = prometheus.NewDesc(ns+"_active", "1 if this node is the active node, 0 if standby.", nil, nil)
	descSession  = prometheus.NewDesc(ns+"_fix_session_up", "1 while the FIX session is logged on.", []string{"role", "session"}, nil)
	descFeed     = prometheus.NewDesc(ns+"_okx_feed_up", "1 while the OKX public feed is connected.", []string{"feed"}, nil)
	descLinks    = prometheus.NewDesc(ns+"_okx_order_links_ready", "OKX order links logged in and subscribed.", []string{"account"}, nil)
	descClockOff = prometheus.NewDesc(ns+"_okx_clock_offset_seconds", "OKX server time minus local time at the last sync (applied to every signature and expTime).", nil, nil)
	descClockAt  = prometheus.NewDesc(ns+"_okx_clock_last_sync_timestamp_seconds", "Unix time of the last successful OKX clock sync (0 = never).", nil, nil)
	descHoldDrop = prometheus.NewDesc(ns+"_fix_held_reports_dropped_total", "Execution reports for a down FXCubic Trade session not held because its hold queue was full.", nil, nil)
	descLinksTot = prometheus.NewDesc(ns+"_okx_order_links", "OKX order links configured.", []string{"account"}, nil)
	descOrders   = prometheus.NewDesc(ns+"_orders_total", "Order events.", []string{"event"}, nil)
	descRejects  = prometheus.NewDesc(ns+"_order_rejects_total", "Orders rejected (by the bridge or OKX), by reason class.", []string{"reason"}, nil)
	descOpen     = prometheus.NewDesc(ns+"_orders_open", "Orders working at OKX.", nil, nil)
	descHeadroom = prometheus.NewDesc(ns+"_rate_limit_headroom", "Requests left in each OKX rate-limit bucket (kind|account|instId; A|account for the account limit).", []string{"bucket"}, nil)
	descMD       = prometheus.NewDesc(ns+"_marketdata_total", "Market data events.", []string{"event"}, nil)
	descProjLag  = prometheus.NewDesc(ns+"_journal_projection_lag", "Journal entries not yet copied to Postgres (active node).", nil, nil)
	descJournal  = prometheus.NewDesc(ns+"_journal_enabled", "1 when the JetStream journal is in use (lease mode).", nil, nil)
	descKills    = prometheus.NewDesc(ns+"_kill_switches_active", "Kill switches turned on.", []string{"scope", "value"}, nil)
	descKillsN   = prometheus.NewDesc(ns+"_kill_switches_active_count", "Number of kill switches turned on.", nil, nil)
	descMargin   = prometheus.NewDesc(ns+"_account_free_margin", "OKX account free margin (USD) at the last read.", []string{"account"}, nil)
	descFloor    = prometheus.NewDesc(ns+"_account_free_margin_floor", "Configured free-margin floor (USD).", []string{"account"}, nil)
	descAcctAge  = prometheus.NewDesc(ns+"_account_state_age_seconds", "Age of the last OKX account read.", []string{"account"}, nil)
	descPosition = prometheus.NewDesc(ns+"_position", "Net position in base units (account read plus fills since).", []string{"account", "symbol"}, nil)
)

func (c snapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descActive, descSession, descFeed, descLinks, descLinksTot, descOrders, descRejects, descOpen, descHeadroom, descMD, descProjLag, descJournal, descKills, descKillsN, descMargin, descFloor, descAcctAge, descPosition, descClockOff, descClockAt, descHoldDrop} {
		ch <- d
	}
}

func (c snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	b := c.b
	gauge := func(d *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, l...)
	}
	counter := func(d *prometheus.Desc, v uint64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), l...)
	}
	gauge(descActive, b2f(b.Active()))
	if b.Trades != nil {
		counter(descHoldDrop, b.Trades.HeldReportsDropped())
	}
	if b.Clock != nil {
		gauge(descClockOff, b.Clock.Offset().Seconds())
		at := 0.0
		if t := b.Clock.LastSync(); !t.IsZero() {
			at = float64(t.UnixNano()) / 1e9
		}
		gauge(descClockAt, at)
	}
	for _, s := range b.Sessions() {
		gauge(descSession, b2f(s.LoggedOn), s.Role, s.SessionID)
	}
	for f, up := range b.FeedStatus() {
		gauge(descFeed, b2f(up), f)
	}
	for a, rt := range b.OrderLinksReady() {
		gauge(descLinks, float64(rt[0]), a)
		gauge(descLinksTot, float64(rt[1]), a)
	}
	st := b.Orders.Stats()
	for ev, v := range map[string]uint64{"received": st.Received, "sent": st.Sent, "filled": st.Filled, "canceled": st.Canceled,
		"replaced": st.Replaced, "rejected": st.Rejected, "cancel_rejected": st.CancelRejects, "lookups": st.Lookups,
		"unexplained": st.Unexplained, "rate_limited": st.RateLimited, "journal_errors": st.JournalErrors} {
		counter(descOrders, v, ev)
	}
	for r, v := range st.RejectsBy {
		counter(descRejects, v, r)
	}
	gauge(descOpen, float64(st.Open))
	for k, v := range b.Orders.Headroom() {
		gauge(descHeadroom, v, k)
	}
	gauge(descJournal, b2f(b.journal != nil))
	kills := b.Orders.KillSwitches()
	gauge(descKillsN, float64(len(kills)))
	for _, k := range kills {
		gauge(descKills, 1, k.Scope, k.Value)
	}
	for _, a := range b.cfg.Accounts {
		if a.Enabled {
			gauge(descFloor, a.FreeMarginFloor.InexactFloat64(), a.Name)
		}
	}
	for a, sn := range b.AccountSnapshots() {
		gauge(descMargin, sn.FreeMargin.InexactFloat64(), a)
		gauge(descAcctAge, time.Since(sn.Time).Seconds(), a)
	}
	for _, p := range b.Orders.Positions() {
		if p.Known {
			gauge(descPosition, p.Position.InexactFloat64(), p.Account, p.Symbol)
		}
	}
	lag := 0.0
	if b.pg != nil {
		lag = float64(b.pg.Lag())
	}
	gauge(descProjLag, lag)
	md := b.MarketData.Stats()
	for ev, v := range map[string]uint64{"books_in": md.BooksIn, "duplicates": md.Duplicates, "crossed": md.Crossed,
		"published": md.Published, "stale_pulls": md.StalePulls} {
		counter(descMD, v, ev)
	}
}

func b2f(v bool) float64 {
	if v {
		return 1
	}
	return 0
}
