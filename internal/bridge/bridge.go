// Package bridge wires the components together: instrument cache, dual OKX
// public feeds, the market data engine, OKX order links, the order router and
// the FIX acceptor. cmd/okx-fix-bridge and the end-to-end tests both use it.
package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/fixserver"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/marketdata"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// restLookup adapts the REST client to orders.Lookup.
type restLookup struct {
	rest  *okx.RESTClient
	creds map[string]okx.Credentials
}

func (l restLookup) GetOrder(ctx context.Context, account, instID, clOrdID string) (okx.OrderUpdate, error) {
	cr, ok := l.creds[account]
	if !ok {
		return okx.OrderUpdate{}, fmt.Errorf("no credentials for account %s", account)
	}
	return l.rest.GetOrder(ctx, cr, instID, clOrdID)
}

// CancelOrder implements orders.RESTCanceler.
func (l restLookup) CancelOrder(ctx context.Context, account string, a okx.CancelArgs) error {
	cr, ok := l.creds[account]
	if !ok {
		return fmt.Errorf("no credentials for account %s", account)
	}
	return l.rest.CancelOrder(ctx, cr, a)
}

// reporter sends reports to the Trade session and mirrors them to the drop
// copy.
type reporter struct {
	trade *fixserver.TradeHandler
	dc    *fixserver.DropCopyHandler
}

func (r reporter) Report(e orders.ExecReport) {
	r.trade.Report(e)
	r.dc.Mirror(e)
}

func (r reporter) CancelReject(c orders.CancelReject) { r.trade.CancelReject(c) }

func (r reporter) Unexplained(u orders.UnexplainedFill) { r.dc.Unexplained(u) }

// Options for Start.
type Options struct {
	Config  *config.Config
	Secrets secrets.Store
	Logger  *slog.Logger
	// Endpoints overrides the resolved OKX endpoints (tests, okx-fake).
	Endpoints *okx.Endpoints
	// HTTPClient for OKX REST (tests may inject one).
	HTTPClient *http.Client
	// Test-only switches for the FIX layer.
	MemoryStore, NullLog bool
	// InstrumentRefresh interval (default 1 h).
	InstrumentRefresh time.Duration
	// CAAEvery: Cancel All After renewal interval (default 5 s; tests).
	CAAEvery time.Duration
}

// Bridge is a running instance.
type Bridge struct {
	HA          *ha.Static
	MarketData  *marketdata.Engine
	Instruments *instruments.Service
	Feeds       []*okx.PublicWS
	Orders      *orders.Router
	Links       map[string]*okx.LinkPool // by account
	Trades      *fixserver.TradeHandler

	rest     *okx.RESTClient
	creds    map[string]okx.Credentials
	accounts []config.Account
	recon    map[string]chan struct{} // reconciliation triggers by account
	metrics  *metrics

	newFIX func() (*fixserver.Server, error)
	fixMu  sync.Mutex
	fix    *fixserver.Server // nil while standby

	cancel   context.CancelFunc
	stopOnce sync.Once
	wg       sync.WaitGroup
	log      *slog.Logger

	mu        sync.Mutex
	feedState map[string]bool
}

// Start loads instruments, starts the OKX feeds and the market data engine,
// then opens the FIX acceptor. It fails fast if OKX instruments cannot be
// loaded or a configured instrument does not exist.
func Start(ctx context.Context, o Options) (*Bridge, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	c := o.Config
	ep := o.Endpoints
	if ep == nil {
		e, err := okx.ResolveEndpoints(c.OKX.Domain, c.OKX.Demo, c.OKX.WSHost)
		if err != nil {
			return nil, err
		}
		ep = &e
	}

	rest := &okx.RESTClient{BaseURL: ep.REST, Simulated: ep.Simulated, HTTP: o.HTTPClient}
	inst := instruments.New(rest, c.Instruments, o.Logger)
	loadCtx, cancelLoad := context.WithTimeout(ctx, 30*time.Second)
	err := inst.Load(loadCtx)
	cancelLoad()
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	b := &Bridge{Instruments: inst, cancel: cancel, log: o.Logger, feedState: map[string]bool{}}
	b.metrics = newMetrics(b)

	quotes := &fixserver.QuoteHandler{Log: o.Logger}
	eng := marketdata.New(marketdata.Config{
		Depth: c.MarketData.Depth, Throttle: c.MarketData.Throttle.Duration, StaleAfter: c.MarketData.StaleAfter.Duration,
	}, inst, quotes, o.Logger)
	quotes.Engine = eng
	b.MarketData = eng

	names := []string{"A", "B", "C", "D"}
	n := c.MarketData.FeedsPerShard
	if n > len(names) {
		n = len(names)
	}
	for i := 0; i < n; i++ {
		f := okx.NewPublicWS(okx.PublicWSConfig{Name: names[i], URL: ep.WSPublic, Channel: c.MarketData.Channel}, o.Logger)
		f.OnBook = eng.OnBook
		f.OnState = b.onFeedState
		b.Feeds = append(b.Feeds, f)
	}
	eng.OnSubscribe = func(ids ...string) {
		for _, f := range b.Feeds {
			if err := f.Subscribe(ids...); err != nil {
				o.Logger.Warn("okx subscribe failed; will retry on reconnect", "err", err)
			}
		}
	}
	eng.OnUnsubscribe = func(ids ...string) {
		for _, f := range b.Feeds {
			_ = f.Unsubscribe(ids...)
		}
	}

	// Order entry: one pool of logged-in private WS links per OKX account.
	creds := map[string]okx.Credentials{}
	posModes := map[string]string{}
	gateways := map[string]orders.Gateway{}
	b.Links = map[string]*okx.LinkPool{}
	for _, a := range c.Accounts {
		if !a.Enabled {
			continue
		}
		cr, err := o.Secrets.OKX(a.VaultRef)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("account %s: %w", a.Name, err)
		}
		creds[a.Name] = okx.Credentials{APIKey: cr.APIKey, SecretKey: cr.SecretKey, Passphrase: cr.Passphrase}
		cfgCtx, cancelCfg := context.WithTimeout(ctx, 15*time.Second)
		pm, err := rest.AccountConfig(cfgCtx, creds[a.Name])
		cancelCfg()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("account %s: read OKX account config: %w", a.Name, err)
		}
		if pm != okx.PosModeNet {
			cancel()
			return nil, fmt.Errorf("account %s is in OKX position mode %q; the bridge requires net_mode", a.Name, pm)
		}
		posModes[a.Name] = pm
		var links []*okx.PrivateWS
		for i := 1; i <= a.OrderLinks; i++ {
			l := okx.NewPrivateWS(okx.PrivateWSConfig{
				Name: fmt.Sprintf("%s/%d", a.Name, i), URL: ep.WSPrivate,
				APIKey: cr.APIKey, SecretKey: cr.SecretKey, Passphrase: cr.Passphrase,
			}, o.Logger)
			links = append(links, l)
		}
		pool := okx.NewLinkPool(links...)
		b.Links[a.Name] = pool
		gateways[a.Name] = pool
	}

	ids, err := okx.NewClOrdIDGen(c.Orders.ClOrdIDPrefix, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	var liveCap *orders.LiveTestCap
	if c.LiveTest.Enabled {
		liveCap = &orders.LiveTestCap{MaxNotional: c.LiveTest.MaxOrderNotional, Symbols: map[string]bool{}}
		for _, s := range c.LiveTest.Symbols {
			liveCap.Symbols[s] = true
		}
		o.Logger.Warn("LIVE TEST MODE: trading real funds on OKX with caps",
			"max_order_notional", c.LiveTest.MaxOrderNotional.String(), "symbols", c.LiveTest.Symbols)
	}
	acctLimits := map[string]int{}
	for _, a := range c.Accounts {
		acctLimits[a.Name] = a.MaxOrdersPer2s
	}
	trades := &fixserver.TradeHandler{Log: o.Logger}
	dropCopy := &fixserver.DropCopyHandler{Log: o.Logger}
	lk := restLookup{rest: rest, creds: creds}
	router := orders.New(orders.Config{
		QueueSize: c.Orders.QueueSize, ExpTime: c.Orders.ExpTime.Duration,
		AckTimeout: c.Orders.AckTimeout.Duration, LookupWindow: c.Orders.LookupWindow.Duration,
	}, orders.Deps{
		Instruments: inst, Prices: eng, Gateways: gateways,
		PosMode: func(acct string) string { return posModes[acct] },
		Lookup:  lk, RESTCancel: lk,
		Reporter: reporter{trade: trades, dc: dropCopy}, IDs: ids, Log: o.Logger, LiveTest: liveCap,
		AccountLimit: acctLimits, Observe: b.metrics.observe,
	})
	trades.Orders = router
	b.Orders, b.Trades, b.rest, b.creds = router, trades, rest, creds
	b.recon = map[string]chan struct{}{}
	for _, a := range c.Accounts {
		if a.Enabled {
			b.accounts = append(b.accounts, a)
			b.recon[a.Name] = make(chan struct{}, 1)
		}
	}
	for name, pool := range b.Links {
		trigger := b.recon[name]
		for _, l := range pool.Links() {
			l.OnResponse, l.OnOrder = router.OnResponse, router.OnOrder
			// Every (re)connect may have missed pushes: reconcile.
			l.OnState = func(_ string, ready bool) {
				if ready {
					select {
					case trigger <- struct{}{}:
					default:
					}
				}
			}
		}
	}

	b.newFIX = func() (*fixserver.Server, error) {
		return fixserver.New(fixserver.Options{
			Config: c, Secrets: o.Secrets, Logger: o.Logger,
			Handlers: map[string]fixserver.Handler{config.RoleQuote: quotes, config.RoleTrade: trades,
				config.RoleDropCopy: dropCopy},
			MemoryStore: o.MemoryStore, NullLog: o.NullLog,
		})
	}
	// Build once now so configuration errors fail the start on every node.
	if _, err := fixserver.BuildSettings(c); err != nil {
		cancel()
		return nil, err
	}
	elector, err := ha.NewStatic(ha.Role(c.HA.Role))
	if err != nil {
		cancel()
		return nil, err
	}
	b.HA = elector
	router.SetFenced(elector.Role() != ha.Active)

	for _, f := range b.Feeds {
		b.goRun(func() { f.Run(runCtx) })
	}
	b.goRun(func() { eng.Run(runCtx) })
	b.goRun(func() { router.Run(runCtx) })
	for _, pool := range b.Links {
		for _, l := range pool.Links() {
			b.goRun(func() { l.Run(runCtx) })
		}
	}
	every := o.InstrumentRefresh
	if every == 0 {
		every = time.Hour
	}
	b.goRun(func() { inst.Refresh(runCtx, every) })
	caaEvery := o.CAAEvery
	if caaEvery == 0 {
		caaEvery = 5 * time.Second
	}
	for _, a := range b.accounts {
		b.goRun(func() { b.cancelAllAfterLoop(runCtx, a, caaEvery) })
		b.goRun(func() { b.reconcileLoop(runCtx, a.Name, c.Orders.ReconcileEvery.Duration) })
	}

	if elector.Role() == ha.Active {
		if err := b.startFIX(); err != nil {
			b.Stop()
			return nil, err
		}
	} else {
		o.Logger.Warn("STANDBY: FIX ports closed, orders fenced; OKX feeds and order links kept warm")
	}
	b.goRun(func() { elector.Run(runCtx) })
	b.goRun(func() { b.haLoop(runCtx) })
	return b, nil
}

func (b *Bridge) startFIX() error {
	b.fixMu.Lock()
	defer b.fixMu.Unlock()
	if b.fix != nil {
		return nil
	}
	srv, err := b.newFIX()
	if err != nil {
		return err
	}
	if err := srv.Start(); err != nil {
		return fmt.Errorf("start fix acceptor: %w", err)
	}
	b.fix = srv
	return nil
}

func (b *Bridge) stopFIX() {
	b.fixMu.Lock()
	srv := b.fix
	b.fix = nil
	b.fixMu.Unlock()
	if srv != nil {
		srv.Stop()
	}
}

// Sessions returns the FIX session status (empty while standby).
func (b *Bridge) Sessions() []fixserver.SessionStatus {
	b.fixMu.Lock()
	defer b.fixMu.Unlock()
	if b.fix == nil {
		return []fixserver.SessionStatus{}
	}
	return b.fix.Status()
}

// Active reports whether this node is the active node.
func (b *Bridge) Active() bool { return b.HA.Role() == ha.Active }

// haLoop applies role changes.
//
// Becoming standby fences first (nothing more goes to OKX), then closes the
// FIX ports so the Hub fails over. Working orders stay at OKX; Cancel All
// After is no longer renewed by this node.
//
// Becoming active reconciles with OKX first, then unfences and opens the FIX
// ports, so the Hub never reaches a node that does not know OKX's state.
func (b *Bridge) haLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-b.HA.Changes():
			switch r {
			case ha.Standby:
				b.Orders.SetFenced(true)
				b.stopFIX()
				b.log.Warn("node is STANDBY: orders fenced, FIX ports closed")
			case ha.Active:
				for _, a := range b.accounts {
					if err := b.Reconcile(ctx, a.Name); err != nil {
						b.log.Error("reconciliation before promotion failed; promoting anyway (alerts will show breaks)", "account", a.Name, "err", err)
					}
				}
				if b.HA.Role() != ha.Active { // demoted again meanwhile
					continue
				}
				b.Orders.SetFenced(false)
				if err := b.startFIX(); err != nil {
					b.log.Error("promotion failed: could not open FIX ports; staying fenced", "err", err)
					b.Orders.SetFenced(true)
					continue
				}
				b.log.Warn("node is ACTIVE: FIX ports open, orders enabled")
			}
		}
	}
}

func (b *Bridge) goRun(f func()) {
	b.wg.Add(1)
	go func() { defer b.wg.Done(); f() }()
}

func (b *Bridge) onFeedState(feed string, up bool) {
	b.mu.Lock()
	b.feedState[feed] = up
	b.mu.Unlock()
}

// FeedStatus returns which OKX feeds are connected.
func (b *Bridge) FeedStatus() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]bool, len(b.feedState))
	for k, v := range b.feedState {
		out[k] = v
	}
	return out
}

// cancelAllAfterLoop keeps OKX's dead-man switch armed while a Trade
// session is logged on. If the Hub disconnects, or the bridge dies, renewals
// stop and OKX cancels every open order of the account after the timeout.
func (b *Bridge) cancelAllAfterLoop(ctx context.Context, a config.Account, every time.Duration) {
	// Poll the session state often so the switch is armed within moments of
	// the Hub logging on; renew every `every`.
	poll := every / 5
	if poll > time.Second {
		poll = time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	var last time.Time
	armed, failing := false, false
	for {
		if b.Trades.Up() && b.Active() {
			if !armed || failing || time.Since(last) >= every {
				cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := b.rest.CancelAllAfter(cctx, b.creds[a.Name], a.CancelAllAfterS)
				cancel()
				last = time.Now()
				if ctx.Err() == nil {
					res := "ok"
					if err != nil {
						res = "error"
					}
					b.metrics.caa.WithLabelValues(a.Name, res).Inc()
				}
				switch {
				case err != nil && ctx.Err() == nil:
					if !failing {
						b.log.Error("cancel all after renewal failed: OKX will cancel open orders when the timer runs out",
							"account", a.Name, "err", err)
					}
					failing = true
				case err == nil:
					if !armed || failing {
						b.log.Info("cancel all after armed", "account", a.Name, "timeout_s", a.CancelAllAfterS)
					}
					armed, failing = true, false
					b.metrics.caaArmed.WithLabelValues(a.Name).Set(1)
				}
			}
		} else if armed {
			b.log.Warn("trade session down: cancel all after no longer renewed; OKX cancels open orders after the timeout",
				"account", a.Name, "timeout_s", a.CancelAllAfterS)
			armed = false
			b.metrics.caaArmed.WithLabelValues(a.Name).Set(0)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// reconcileLoop compares the bridge's orders with OKX on every order-link
// (re)connect and every interval: working orders are looked up by clOrdId,
// fills of the last 3 days are matched by tradeId. Missed reports are sent
// with PossResend=Y; fills the bridge did not cause are reported to the
// drop copy and logged as alerts.
func (b *Bridge) reconcileLoop(ctx context.Context, account string, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-b.recon[account]:
			// Let the link settle and pushes in flight arrive first.
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		if !b.Active() {
			continue // a standby has no orders and never talks to OKX's trade API
		}
		if err := b.Reconcile(ctx, account); err != nil && ctx.Err() == nil {
			b.log.Error("reconciliation failed; will retry", "account", account, "err", err)
		}
	}
}

// Reconcile runs one reconciliation pass for an account.
func (b *Bridge) Reconcile(ctx context.Context, account string) error {
	err := b.reconcile(ctx, account)
	if ctx.Err() == nil {
		if err != nil {
			b.metrics.recon.WithLabelValues(account, "error").Inc()
		} else {
			b.metrics.recon.WithLabelValues(account, "ok").Inc()
			b.metrics.reconLast.WithLabelValues(account).SetToCurrentTime()
		}
	}
	return err
}

func (b *Bridge) reconcile(ctx context.Context, account string) error {
	cr, ok := b.creds[account]
	if !ok {
		return fmt.Errorf("unknown account %s", account)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, ref := range b.Orders.Working() {
		if ref.Account != account {
			continue
		}
		u, err := b.rest.GetOrder(rctx, cr, ref.InstID, ref.ClOrdID)
		switch {
		case errors.Is(err, okx.ErrOrderNotFound):
			continue // the router's own lookup decides an unacked order
		case err != nil:
			return fmt.Errorf("order %s: %w", ref.ClOrdID, err)
		}
		b.Orders.OnReconciled(u)
	}
	open, err := b.rest.PendingOrders(rctx, cr)
	if err != nil {
		return fmt.Errorf("open orders: %w", err)
	}
	b.metrics.reconBreak.WithLabelValues(account).Set(float64(b.Orders.OnOpenOrders(account, open)))
	fills, err := b.rest.Fills(rctx, cr, time.Now().Add(-72*time.Hour))
	if err != nil {
		return fmt.Errorf("fills: %w", err)
	}
	b.Orders.OnFills(account, fills)
	return nil
}

// Stop shuts down in order: reject new orders and cancel working orders at
// OKX, give OKX a moment to confirm (so the Hub gets the cancels), disarm
// Cancel All After, log out the FIX sessions, then stop background loops.
func (b *Bridge) Stop() { b.stopOnce.Do(b.stop) }

func (b *Bridge) stop() {
	if b.Orders != nil && !b.Orders.Fenced() {
		if n := b.Orders.Drain(); n > 0 {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && b.Orders.Stats().Open > 0 {
				time.Sleep(50 * time.Millisecond)
			}
			if open := b.Orders.Stats().Open; open > 0 {
				b.log.Error("orders still working at OKX after shutdown cancel", "count", open)
			}
		}
		for _, a := range b.accounts {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := b.rest.CancelAllAfter(ctx, b.creds[a.Name], 0); err != nil {
				b.log.Warn("could not disarm cancel all after", "account", a.Name, "err", err)
			}
			cancel()
		}
	}
	b.stopFIX()
	b.cancel()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		b.log.Error("bridge stop timed out", "err", errors.New("background loops did not exit"))
	}
}

// OrderLinksReady returns ready/total order links per account.
func (b *Bridge) OrderLinksReady() map[string][2]int {
	out := map[string][2]int{}
	for name, p := range b.Links {
		out[name] = [2]int{p.Ready(), len(p.Links())}
	}
	return out
}
