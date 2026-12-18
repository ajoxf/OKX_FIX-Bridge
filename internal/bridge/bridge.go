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
}

// Bridge is a running instance.
type Bridge struct {
	FIX         *fixserver.Server
	MarketData  *marketdata.Engine
	Instruments *instruments.Service
	Feeds       []*okx.PublicWS
	Orders      *orders.Router
	Links       map[string]*okx.LinkPool // by account

	cancel context.CancelFunc
	wg     sync.WaitGroup
	log    *slog.Logger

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
	trades := &fixserver.TradeHandler{Log: o.Logger}
	router := orders.New(orders.Config{
		QueueSize: c.Orders.QueueSize, ExpTime: c.Orders.ExpTime.Duration,
		AckTimeout: c.Orders.AckTimeout.Duration, LookupWindow: c.Orders.LookupWindow.Duration,
	}, orders.Deps{
		Instruments: inst, Prices: eng, Gateways: gateways,
		PosMode:  func(acct string) string { return posModes[acct] },
		Lookup:   restLookup{rest: rest, creds: creds},
		Reporter: trades, IDs: ids, Log: o.Logger, LiveTest: liveCap,
	})
	trades.Orders = router
	b.Orders = router
	for _, pool := range b.Links {
		for _, l := range pool.Links() {
			l.OnResponse, l.OnOrder = router.OnResponse, router.OnOrder
		}
	}

	srv, err := fixserver.New(fixserver.Options{
		Config: c, Secrets: o.Secrets, Logger: o.Logger,
		Handlers:    map[string]fixserver.Handler{config.RoleQuote: quotes, config.RoleTrade: trades},
		MemoryStore: o.MemoryStore, NullLog: o.NullLog,
	})
	if err != nil {
		cancel()
		return nil, err
	}
	b.FIX = srv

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

	if err := srv.Start(); err != nil {
		b.Stop()
		return nil, fmt.Errorf("start fix acceptor: %w", err)
	}
	return b, nil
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

// Stop shuts down in order: FIX sessions log out first (the Hub stops using
// our prices), then feeds and background loops.
func (b *Bridge) Stop() {
	if b.FIX != nil {
		b.FIX.Stop()
	}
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
