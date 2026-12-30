// Package bridge wires the components together: instrument cache, dual OKX
// public feeds, the market data engine, OKX order links, the order router and
// the FIX acceptor. cmd/nexus-fix-bridge and the end-to-end tests both use it.
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quickfixgo/quickfix"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/fixserver"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/fixstore"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/marketdata"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/pgstore"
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
	// AccountPoll: OKX balance / positions poll interval (default 5 s).
	AccountPoll time.Duration
	// ConfigPath, if set, is re-read by ReloadRisk.
	ConfigPath string
	// LoadTest: extra latency hook and no OKX rate limiter (cmd/loadtest
	// against okx-fake only).
	LoadTestObserve      func(stage string, d time.Duration)
	LoadTestNoRateLimits bool
	// JournalWait bounds the retries of the first journal connection
	// (default 2 min).
	JournalWait time.Duration
	// MsgLog records FIX and OKX order messages for the console (nil: off).
	MsgLog *msglog.Log
	// ConfigHook is applied to the config file each time ReloadRisk reads
	// it (the console's settings overlay); an error refuses the reload.
	ConfigHook func(*config.Config) error
}

// Bridge is a running instance.
type Bridge struct {
	HA          ha.Elector
	MarketData  *marketdata.Engine
	Instruments *instruments.Service
	Feeds       []*okx.PublicWS
	Orders      *orders.Router
	Links       map[string]*okx.LinkPool // by account
	Clock       *okx.Clock               // local time corrected to OKX server time
	Trades      *fixserver.TradeHandler

	rest     *okx.RESTClient
	fees     spotFees
	bands    priceBands
	liveCfg  *config.Config // latest config applied by ReloadRisk (guarded by mu)
	creds    map[string]okx.Credentials
	accounts []config.Account
	recon    map[string]chan struct{} // reconciliation triggers by account
	metrics  *metrics
	cfg      *config.Config
	cfgPath  string
	cfgHook  func(*config.Config) error
	ep       okx.Endpoints
	sec      secrets.Store
	pollMu   sync.Mutex
	acctSnap map[string]orders.AccountSnapshot

	newFIX   func() (*fixserver.Server, error)
	journal  *journal.Journal
	fixStore *fixstore.Factory
	pg       *pgstore.Projector
	fillPool *pgxpool.Pool // fills written directly (no journal)
	fillCh   chan orders.FillRecord
	orderCh  chan orders.OrderRow
	ready    atomic.Bool // FIX Logons accepted (active and fully taken over)
	fixMu    sync.Mutex
	// passwords are FIX session passwords re-read after a change in the
	// console (by TargetCompID), under fixMu.
	passwords map[string]string
	fix       *fixserver.Server // nil while standby

	cancel   context.CancelFunc
	stopOnce sync.Once
	wg       sync.WaitGroup
	log      *slog.Logger

	mu         sync.Mutex
	feedState  map[string]bool
	fillsSince map[string]time.Time // per account: where the next fills read starts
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

	clock := &okx.Clock{}
	rest := &okx.RESTClient{BaseURL: ep.REST, Simulated: ep.Simulated, HTTP: o.HTTPClient, Clock: clock, MsgLog: o.MsgLog}
	// Sync before any signed request or login; on failure keep the local
	// clock (OKX tolerates 30 s) and retry in the sync loop.
	syncCtx, cancelSync := context.WithTimeout(ctx, 10*time.Second)
	if off, err := clock.Sync(syncCtx, rest); err != nil {
		o.Logger.Warn("okx clock sync failed; using the local clock until it succeeds", "err", err)
	} else {
		o.Logger.Info("okx clock synced", "offset", off)
	}
	cancelSync()
	inst := instruments.New(rest, c.Instruments, o.Logger)
	inst.SetMarkets(c.OKXMarkets)
	loadCtx, cancelLoad := context.WithTimeout(ctx, 30*time.Second)
	err := inst.Load(loadCtx)
	cancelLoad()
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	b := &Bridge{Instruments: inst, Clock: clock, cancel: cancel, log: o.Logger, feedState: map[string]bool{}, fillsSince: map[string]time.Time{}, cfg: c, cfgPath: o.ConfigPath, cfgHook: o.ConfigHook,
		acctSnap: map[string]orders.AccountSnapshot{}, ep: *ep, sec: o.Secrets}
	b.metrics = newMetrics(b)

	quotes := &fixserver.QuoteHandler{Log: o.Logger}
	eng := marketdata.New(marketdata.Config{
		Depth: c.MarketData.Depth, Throttle: c.MarketData.Throttle.Duration, StaleAfter: c.MarketData.StaleAfter.Duration,
	}, inst, quotes, o.Logger)
	eng.Offset = clock.Offset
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
	eng.Watch(tradingMarkets(c)...)

	// Order entry: one pool of logged-in private WS links per OKX account.
	creds := map[string]okx.Credentials{}
	posModes := map[string]string{}
	spotMargin := map[string]bool{}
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
		info, err := rest.AccountInfo(cfgCtx, creds[a.Name])
		cancelCfg()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("account %s: read OKX account config: %w", a.Name, err)
		}
		pm := info.PosMode
		// Multi-currency and portfolio margin refuse spot orders in cash
		// mode: spot goes as cross margin there (sells borrow the coin).
		spotMargin[a.Name] = info.AcctLv == "3" || info.AcctLv == "4"
		o.Logger.Info("okx account mode", "account", a.Name, "acct_lv", info.AcctLv, "pos_mode", pm, "spot_margin", spotMargin[a.Name])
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
				Now: clock.Now, MsgLog: o.MsgLog,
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
		Retain: c.Orders.Retain.Duration, FillsLookback: c.Orders.FillsLookback.Duration,
	}, orders.Deps{
		Instruments: inst, Prices: eng, Gateways: gateways,
		PosMode:    func(acct string) string { return posModes[acct] },
		SpotFee:    b.fees.get,
		SpotMargin: func(acct string) bool { return spotMargin[acct] },
		BuyLimit:   b.bands.buyLimit,
		Lookup:     lk, RESTCancel: lk,
		Reporter: reporter{trade: trades, dc: dropCopy}, IDs: ids, Log: o.Logger, LiveTest: liveCap,
		AccountLimit: acctLimits, Observe: b.metrics.observe, RequireAccountState: true,
		NoOKXRateLimits: o.LoadTestNoRateLimits, OKXNow: clock.Now,
	})
	if o.LoadTestObserve != nil {
		m := b.metrics.observe
		router.SetObserve(func(stage string, d time.Duration) { m(stage, d); o.LoadTestObserve(stage, d) })
	}
	trades.Orders = router
	router.SetRiskUnstarted(orders.RiskFromConfig(c))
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

	// Build once now so configuration errors fail the start on every node.
	if _, err := fixserver.BuildSettings(c); err != nil {
		cancel()
		return nil, err
	}
	var elector ha.Elector
	if c.HA.Mode == "lease" {
		// A JetStream cluster that is still forming (all nodes starting
		// together) times out stream creation: retry for up to 2 minutes
		// before giving up. The node takes no Logons meanwhile.
		deadline := time.Now().Add(o.journalWait())
		for attempt := 1; ; attempt++ {
			jctx, jcancel := context.WithTimeout(ctx, 30*time.Second)
			elector, err = b.connectJournal(jctx, c, o.Logger)
			jcancel()
			if err == nil || ctx.Err() != nil || time.Now().After(deadline) {
				break
			}
			o.Logger.Warn("journal not ready; retrying", "attempt", attempt, "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
		if err != nil {
			cancel()
			return nil, err
		}
		router.SetJournal(routerJournal{b.journal})
		if err := b.connectPostgres(ctx, c, o.Secrets, o.Logger); err != nil {
			b.journal.Close()
			cancel()
			return nil, err
		}
	} else {
		st, err := ha.NewStatic(ha.Role(c.HA.Role))
		if err != nil {
			cancel()
			return nil, err
		}
		elector = st
		// Without a journal Nexus writes each fill to Postgres itself.
		if err := b.connectFillStore(ctx, c, o.Secrets, o.Logger); err != nil {
			cancel()
			return nil, err
		}
	}
	if b.fillDB() != nil {
		// Fills and order states for the console's Fills and Orders tabs.
		b.fillCh, b.orderCh = make(chan orders.FillRecord, 10000), make(chan orders.OrderRow, 10000)
		router.SetOnFill(b.queueFill)
		router.SetOnOrder(b.queueOrder)
	}
	b.HA = elector
	router.SetFenced(true) // until this node has taken over (promote)
	b.newFIX = func() (*fixserver.Server, error) {
		opts := fixserver.Options{
			Config: c, Secrets: o.Secrets, Logger: o.Logger,
			Handlers: map[string]fixserver.Handler{config.RoleQuote: quotes, config.RoleTrade: trades,
				config.RoleDropCopy: dropCopy},
			MemoryStore: o.MemoryStore, NullLog: o.NullLog,
			AcceptLogon: b.ready.Load,
			MsgLog:      o.MsgLog,
		}
		if b.fixStore != nil {
			opts.Store = b.fixStore
		}
		return fixserver.New(opts)
	}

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
	b.goRun(func() { b.clockLoop(runCtx, 5*time.Minute) })
	b.goRun(func() { b.priceBandLoop(runCtx) })
	if c.HA.Mode == "lease" {
		b.goRun(func() { b.snapshotLoop(runCtx, c.Orders.SnapshotEvery.Duration) })
	}
	caaEvery := o.CAAEvery
	if caaEvery == 0 {
		caaEvery = 5 * time.Second
	}
	poll := o.AccountPoll
	if poll == 0 {
		poll = 5 * time.Second
	}
	for _, a := range b.accounts {
		b.goRun(func() { b.accountLoop(runCtx, a.Name, poll) })
		b.goRun(func() { b.spotFeeLoop(runCtx, a.Name) })
		b.goRun(func() { b.cancelAllAfterLoop(runCtx, a, caaEvery) })
		b.goRun(func() { b.reconcileLoop(runCtx, a.Name, c.Orders.ReconcileEvery.Duration) })
	}

	if elector.Role() == ha.Active { // static mode, configured active
		if err := b.promote(ctx); err != nil {
			b.Stop()
			return nil, err
		}
	} else {
		o.Logger.Warn("STANDBY: FIX ports closed, orders fenced; OKX feeds and order links kept warm", "ha_mode", elector.Mode())
	}
	b.goRun(func() { elector.Run(runCtx) })
	if b.pg != nil {
		b.goRun(func() { b.projectorLoop(runCtx) })
	}
	b.goRun(func() { b.haLoop(runCtx) })
	if b.fillCh != nil {
		b.goRun(func() { b.fillLoop(runCtx) })
	}
	return b, nil
}

// connectFillStore opens Postgres for fills when there is no journal.
func (b *Bridge) connectFillStore(ctx context.Context, c *config.Config, sec secrets.Store, log *slog.Logger) error {
	if c.Storage.PostgresDSNRef == "" {
		return nil
	}
	dsn, err := sec.Secret(c.Storage.PostgresDSNRef)
	if err != nil {
		log.Warn("fills are not stored: no database DSN", "ref", c.Storage.PostgresDSNRef, "err", err)
		return nil
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := pgstore.Migrate(mctx, pool); err != nil {
		pool.Close()
		return fmt.Errorf("postgres migrations: %w", err)
	}
	b.fillPool = pool
	return nil
}

// queueFill hands a fill to the writer without blocking the router.
func (b *Bridge) queueFill(f orders.FillRecord) {
	select {
	case b.fillCh <- f:
	default:
		b.log.Error("FILL NOT STORED: writer queue full (the fill is reported and stays at OKX; reconciliation keeps it)",
			"trade", f.TradeID, "inst", f.InstID)
	}
}

// queueOrder hands an order's state to the writer without blocking.
func (b *Bridge) queueOrder(o orders.OrderRow) {
	select {
	case b.orderCh <- o:
	default:
		b.log.Warn("order state not stored: writer queue full (Orders tab may lag)", "clordid", o.ClOrdID)
	}
}

// fillLoop writes queued fills and order states, retrying each until it
// is stored.
func (b *Bridge) fillLoop(ctx context.Context) {
	pool := b.fillDB()
	if b.fillPool != nil {
		defer b.fillPool.Close()
	}
	write := func(ctx context.Context, what string, f func(context.Context) error) error {
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return f(wctx)
	}
	store := func(what, id string, f func(context.Context) error) {
		for attempt := 0; ; attempt++ {
			err := write(ctx, what, f)
			if err == nil {
				return
			}
			if ctx.Err() != nil {
				if err := write(context.Background(), what, f); err != nil {
					b.log.Error(what+" not stored at shutdown", "id", id, "err", err)
				}
				return
			}
			if attempt%10 == 0 {
				b.log.Error("storing "+what+" failed; retrying", "id", id, "err", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	fill := func(f orders.FillRecord) {
		store("fill", f.TradeID, func(c context.Context) error { return pgstore.RecordFill(c, pool, f.Account, f) })
	}
	order := func(o orders.OrderRow) {
		store("order", o.Key, func(c context.Context) error { return pgstore.RecordOrder(c, pool, o) })
	}
	for {
		select {
		case <-ctx.Done():
			// Write what is queued before closing.
			for {
				select {
				case f := <-b.fillCh:
					fill(f)
				case o := <-b.orderCh:
					order(o)
				default:
					return
				}
			}
		case f := <-b.fillCh:
			fill(f)
		case o := <-b.orderCh:
			order(o)
		}
	}
}

// fillDB is the database holding fills, if any.
func (b *Bridge) fillDB() *pgxpool.Pool {
	if b.pg != nil {
		return b.pg.Pool
	}
	return b.fillPool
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
	for target, pw := range b.passwords {
		srv.SetPassword(target, pw)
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

// Ready reports whether this node accepts FIX Logons (active and taken over).
func (b *Bridge) Ready() bool { return b.ready.Load() }

// Active reports whether this node is the active node.
func (b *Bridge) Active() bool { return b.HA.Role() == ha.Active }

// haLoop applies role changes.
//
// Becoming standby fences first (nothing more goes to OKX), then refuses
// Logons and closes the FIX ports so the Hub fails over. Working orders stay
// at OKX; this node stops renewing Cancel All After.
//
// Becoming active: see promote.
func (b *Bridge) haLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-b.HA.Changes():
			switch r {
			case ha.Standby:
				b.demote()
			case ha.Active:
				if err := b.promote(ctx); err != nil {
					b.log.Error("promotion failed: stepping down", "err", err)
					b.demote()
					b.HA.Set(ha.Standby)
				}
			}
		}
	}
}

func (b *Bridge) demote() {
	b.Orders.SetFenced(true)
	b.ready.Store(false)
	b.stopFIX()
	if b.journal != nil {
		b.Trades.DropHeld() // the journal decides what the next active node resends
	}
	b.log.Warn("node is STANDBY: orders fenced, FIX ports closed")
}

// promote takes over as the active node, in this order:
//  1. (lease mode) rebuild order state by replaying the journal;
//  2. open the FIX acceptor (sessions restored from the shared FIX store)
//     but refuse Logons;
//  3. resend reports the journal holds that never reached the FIX store;
//  4. unfence and reconcile with OKX (missed fills reported, PossResend);
//  5. accept Logons.
func (b *Bridge) promote(ctx context.Context) error {
	start := time.Now()
	var outbox []orders.Outbox
	if b.journal != nil {
		if err := b.Orders.Reset(); err != nil {
			return err
		}
		var recs []orders.JournalRecord
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := b.journal.Replay(rctx, func(_ uint64, r journal.Record) error {
			recs = append(recs, orders.JournalRecord{Kind: r.Kind, Time: r.Time, Data: r.Data})
			return nil
		})
		cancel()
		if err != nil {
			return fmt.Errorf("replay journal: %w", err)
		}
		if outbox, err = b.Orders.Replay(recs); err != nil {
			return err
		}
		b.log.Warn("journal replayed", "records", len(recs), "reports", len(outbox))
	}
	// Limits may have been changed in the console while this node was a
	// standby: read them before taking orders.
	if b.cfgHook != nil && b.cfgPath != "" {
		if err := b.ReloadRisk("takeover"); err != nil {
			b.log.Error("reloading risk settings at takeover failed; keeping the settings this node has", "err", err)
		}
	}
	// FIX passwords may have been changed in the console too.
	if err := b.ReloadPasswords("takeover"); err != nil {
		b.log.Error("reloading FIX passwords at takeover failed; keeping the passwords this node has", "err", err)
	}
	if err := b.startFIX(); err != nil {
		return err
	}
	if len(outbox) > 0 {
		delivered, err := b.delivered()
		if err != nil {
			return fmt.Errorf("read FIX store: %w", err)
		}
		since, err := b.resetSince()
		if err != nil {
			return fmt.Errorf("read FIX store: %w", err)
		}
		var resend []orders.Outbox
		for _, it := range outbox {
			if delivered[it.Key] {
				continue
			}
			// Sessions that reset at every Logon (FXCubic) keep only the
			// messages since their last Logon: older reports were sent in
			// an earlier session and are not resent.
			if it.Exec != nil {
				if t, ok := since[it.Exec.Session]; ok && !it.At.After(t) {
					continue
				}
			}
			resend = append(resend, it)
		}
		if len(resend) > 0 {
			b.log.Warn("resending reports that never reached the Hub before the failover", "count", len(resend))
			b.Orders.Resend(resend)
		}
	}
	if b.HA.Role() != ha.Active {
		return errors.New("demoted during promotion")
	}
	b.Orders.SetFenced(false)
	b.mu.Lock()
	b.fillsSince = map[string]time.Time{} // first pass after takeover: full lookback
	b.mu.Unlock()
	for _, a := range b.accounts {
		if err := b.Reconcile(ctx, a.Name); err != nil {
			b.log.Error("reconciliation during promotion failed; continuing (alerts show breaks)", "account", a.Name, "err", err)
		}
		if err := b.PollAccount(ctx, a.Name); err != nil {
			b.log.Error("account state read during promotion failed; orders on it are rejected until it succeeds", "account", a.Name, "err", err)
		}
	}
	if n := b.Orders.EnforceKillSwitches(); n > 0 {
		b.log.Warn("kill switches enforced after takeover", "cancels", n)
	}
	if b.journal != nil {
		if err := b.Orders.Snapshot(); err != nil {
			b.log.Error("state snapshot after takeover failed; retried by the snapshot loop", "err", err)
		}
	}
	if b.HA.Role() != ha.Active {
		return errors.New("demoted during promotion")
	}
	// Accept Logons once every account has a logged-in order link (up to
	// 10 s; after that, orders on an account without one are rejected).
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		all := true
		for _, rt := range b.OrderLinksReady() {
			if rt[0] == 0 {
				all = false
			}
		}
		if all {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	b.ready.Store(true)
	b.log.Warn("node is ACTIVE: FIX Logons accepted, orders enabled", "took", time.Since(start))
	return nil
}

// resetSince returns, for each Trade session that resets its sequence
// numbers at every Logon, the time of its last reset.
func (b *Bridge) resetSince() (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if b.fixStore == nil {
		return out, nil
	}
	for _, s := range b.cfg.FIX.Sessions {
		if s.Role != config.RoleTrade || s.Dialect != config.DialectFXCubic {
			continue
		}
		id := quickfix.SessionID{BeginString: b.cfg.FIX.BeginStringOf(s), SenderCompID: s.SenderCompID, TargetCompID: s.TargetCompID}
		t, err := b.fixStore.CreationTime(id)
		if err != nil {
			return nil, err
		}
		out[id.String()] = t
	}
	return out, nil
}

// delivered returns the outbox keys of every message in the shared FIX
// store of the Trade and DropCopy sessions.
func (b *Bridge) delivered() (map[string]bool, error) {
	out := map[string]bool{}
	if b.fixStore == nil {
		return out, nil
	}
	for _, s := range b.cfg.FIX.Sessions {
		if s.Role != config.RoleTrade && s.Role != config.RoleDropCopy {
			continue
		}
		id := quickfix.SessionID{BeginString: b.cfg.FIX.BeginStringOf(s), SenderCompID: s.SenderCompID, TargetCompID: s.TargetCompID}
		role := s.Role
		err := b.fixStore.Delivered(id, func(m []byte) error {
			f := fixFields(m)
			switch {
			case f["35"] == "8" && role == config.RoleDropCopy:
				out[orders.OutboxKeyUnexplained(f["17"])] = true
			case f["35"] == "8":
				out[orders.OutboxKeyExec(id.String(), f["17"])] = true
			case f["35"] == "9":
				out[orders.OutboxKeyCxl(id.String(), f["11"])] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fixFields splits a raw FIX message into tag -> value (first occurrence).
func fixFields(m []byte) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Split(string(m), "\x01") {
		if k, v, ok := strings.Cut(f, "="); ok {
			if _, seen := out[k]; !seen {
				out[k] = v
			}
		}
	}
	return out
}

// connectPostgres opens the queryable store fed from the journal. Without
// a configured DSN secret it is disabled (an error in production).
func (b *Bridge) connectPostgres(ctx context.Context, c *config.Config, sec secrets.Store, log *slog.Logger) error {
	if c.Storage.PostgresDSNRef == "" {
		return nil
	}
	dsn, err := sec.Secret(c.Storage.PostgresDSNRef)
	if err != nil {
		if c.Environment == config.EnvProduction {
			return fmt.Errorf("postgres dsn: %w", err)
		}
		log.Warn("postgres projection disabled: no DSN secret", "ref", c.Storage.PostgresDSNRef)
		return nil
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := pgstore.Migrate(mctx, pool); err != nil {
		pool.Close()
		return fmt.Errorf("postgres migrations: %w", err)
	}
	b.pg = &pgstore.Projector{Pool: pool, JS: b.journal.JetStream(), Stream: b.journal.Stream(), Name: "pg-" + b.journal.Stream(), Log: log}
	return nil
}

// projectorLoop runs the Postgres projection while this node is active.
func (b *Bridge) projectorLoop(ctx context.Context) {
	var stop context.CancelFunc
	done := make(chan struct{})
	close(done)
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		active := b.Active() && b.Ready()
		switch {
		case active && stop == nil:
			var pctx context.Context
			pctx, stop = context.WithCancel(ctx)
			done = make(chan struct{})
			go func(d chan struct{}) { defer close(d); b.pg.Run(pctx) }(done)
		case !active && stop != nil:
			stop()
			<-done
			stop = nil
		}
		select {
		case <-ctx.Done():
			if stop != nil {
				stop()
			}
			<-done
			b.pg.Pool.Close()
			return
		case <-t.C:
		}
	}
}

// connectJournal connects the JetStream journal, the shared FIX store and
// the lease elector.
func (b *Bridge) connectJournal(ctx context.Context, c *config.Config, log *slog.Logger) (ha.Elector, error) {
	j, err := journal.Connect(ctx, journal.Config{
		URLs: c.Storage.JetStreamURLs, Prefix: c.Storage.JournalPrefix, Replicas: c.Storage.JournalReplicas,
		MaxAge: c.Storage.JournalMaxAge.Duration, Node: c.NodeID,
	}, log)
	if err != nil {
		return nil, err
	}
	quoteIDs := map[string]bool{}
	for _, s := range c.FIX.Sessions {
		if s.Role == config.RoleQuote {
			quoteIDs[s.SenderCompID+"|"+s.TargetCompID] = true
		}
	}
	fs, err := fixstore.NewFactory(ctx, j.JetStream(), c.Storage.JournalPrefix, c.Storage.JournalReplicas, func(id quickfix.SessionID) fixstore.Mode {
		if quoteIDs[id.SenderCompID+"|"+id.TargetCompID] {
			return fixstore.Checkpoint
		}
		return fixstore.Full
	})
	if err != nil {
		j.Close()
		return nil, err
	}
	lease, err := ha.NewLease(ctx, j.JetStream(), ha.LeaseConfig{
		Bucket: c.Storage.JournalPrefix + "-leader", Node: c.NodeID, TTL: c.HA.LeaseTTL.Duration, Replicas: c.Storage.JournalReplicas,
	}, log)
	if err != nil {
		j.Close()
		return nil, err
	}
	b.journal, b.fixStore = j, fs
	return lease, nil
}

// snapshotLoop journals live orders and kill switches (active node only;
// on a standby the router is fenced and Snapshot does nothing).
func (b *Bridge) snapshotLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := b.Orders.Snapshot(); err != nil {
			b.log.Error("state snapshot failed", "err", err)
		}
	}
}

// clockLoop resyncs the OKX clock (every node: a standby signs logins too).
// A failed sync keeps the last offset; the alert on the last-sync metric
// tells operations.
func (b *Bridge) clockLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		_ = b.SyncClock(ctx)
	}
}

// SyncClock measures the offset to OKX server time now.
func (b *Bridge) SyncClock(ctx context.Context) error {
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	prev := b.Clock.Offset()
	off, err := b.Clock.Sync(sctx, b.rest)
	switch {
	case err != nil:
		b.log.Warn("okx clock sync failed; keeping the last offset", "offset", prev, "err", err)
	case (off - prev).Abs() > 250*time.Millisecond:
		b.log.Warn("okx clock offset moved", "from", prev, "to", off)
	}
	return err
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

// accountLoop reads the OKX account (balance, positions) while active.
func (b *Bridge) accountLoop(ctx context.Context, account string, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !b.Active() {
			continue
		}
		err := b.PollAccount(ctx, account)
		switch {
		case err != nil && ctx.Err() == nil && !failing:
			failing = true
			b.log.Error("OKX account read failing; orders on the account are rejected once its data is 60 s old", "account", account, "err", err)
		case err == nil && failing:
			failing = false
			b.log.Info("OKX account read recovered", "account", account)
		}
	}
}

// PollAccount reads an account's balance and positions and hands them to
// the router (net position limits, free-margin floor, position report).
func (b *Bridge) PollAccount(ctx context.Context, account string) error {
	cr, ok := b.creds[account]
	if !ok {
		return fmt.Errorf("unknown account %s", account)
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	bal, err := b.rest.Balance(pctx, cr)
	if err != nil {
		return err
	}
	pos, err := b.rest.Positions(pctx, cr)
	if err != nil {
		return err
	}
	snap := orders.AccountSnapshot{Account: account, Time: start, Cash: map[string]decimal.Decimal{}, Contracts: map[string]decimal.Decimal{},
		SpotAvgPx: map[string]decimal.Decimal{}, SpotUpl: map[string]decimal.Decimal{}, PosAvgPx: map[string]decimal.Decimal{}, PosUpl: map[string]decimal.Decimal{}}
	dec := func(m map[string]decimal.Decimal, k, s string) {
		if v, err := decimal.NewFromString(s); err == nil && s != "" {
			m[k] = v
		}
	}
	if bal.AdjEq != "" {
		adj, err1 := decimal.NewFromString(bal.AdjEq)
		imr, err2 := decimal.NewFromString(orZero(bal.Imr))
		if err1 != nil || err2 != nil {
			return fmt.Errorf("okx balance: bad adjEq/imr %q/%q", bal.AdjEq, bal.Imr)
		}
		snap.FreeMargin = adj.Sub(imr)
	} else if v, err := decimal.NewFromString(orZero(bal.TotalEq)); err == nil {
		snap.FreeMargin = v
	} else {
		return fmt.Errorf("okx balance: bad totalEq %q", bal.TotalEq)
	}
	for _, d := range bal.Details {
		if v, err := decimal.NewFromString(orZero(d.CashBal)); err == nil {
			snap.Cash[d.Ccy] = v
		}
		dec(snap.SpotAvgPx, d.Ccy, d.OpenAvgPx)
		dec(snap.SpotUpl, d.Ccy, d.SpotUpl)
	}
	for _, p := range pos {
		v, err := decimal.NewFromString(orZero(p.Pos))
		if err != nil {
			continue
		}
		if p.PosSide != "" && p.PosSide != "net" {
			return fmt.Errorf("okx position %s is %s-side: account must be in net mode", p.InstID, p.PosSide)
		}
		snap.Contracts[p.InstID] = snap.Contracts[p.InstID].Add(v)
		dec(snap.PosAvgPx, p.InstID, p.AvgPx)
		dec(snap.PosUpl, p.InstID, p.Upl)
	}
	b.Orders.OnAccountState(snap)
	b.pollMu.Lock()
	b.acctSnap[account] = snap
	b.pollMu.Unlock()
	return nil
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// PositionReport is the positions view: per account and aggregated.
type PositionReport struct {
	ByAccount []orders.PositionView      `json:"by_account"`
	BySymbol  map[string]decimal.Decimal `json:"by_symbol"` // base units, all accounts
	Unknown   []string                   `json:"unknown_accounts,omitempty"`
}

// Positions reports positions per account and summed per symbol.
func (b *Bridge) Positions() PositionReport {
	rep := PositionReport{ByAccount: b.Orders.Positions(), BySymbol: map[string]decimal.Decimal{}}
	unknown := map[string]bool{}
	for _, p := range rep.ByAccount {
		if !p.Known {
			unknown[p.Account] = true
			continue
		}
		rep.BySymbol[p.Symbol] = rep.BySymbol[p.Symbol].Add(p.Position)
	}
	for a := range unknown {
		rep.Unknown = append(rep.Unknown, a)
	}
	return rep
}

// AccountSnapshots returns the last account reads.
func (b *Bridge) AccountSnapshots() map[string]orders.AccountSnapshot {
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	out := make(map[string]orders.AccountSnapshot, len(b.acctSnap))
	for k, v := range b.acctSnap {
		out[k] = v
	}
	return out
}

// ReloadRisk re-reads the config file and applies its risk settings
// (routes, client limits, free-margin floors, per-instrument limits and
// trading flags). Structural changes (accounts, instruments, sessions) need
// a restart and are refused. The change is logged and journaled (audit).
func (b *Bridge) ReloadRisk(by string) error {
	if b.cfgPath == "" {
		return errors.New("no config file to reload")
	}
	nc, err := config.Load(b.cfgPath)
	if err != nil {
		return err
	}
	if b.cfgHook != nil {
		if err := b.cfgHook(nc); err != nil {
			return fmt.Errorf("console settings: %w", err)
		}
	}
	if err := sameStructure(b.cfg, nc); err != nil {
		return fmt.Errorf("%w (restart needed)", err)
	}
	rc := orders.RiskFromConfig(nc)
	if !b.Orders.SetRisk(rc) {
		return errors.New("router busy")
	}
	b.MarketData.Watch(tradingMarkets(nc)...)
	b.mu.Lock()
	b.liveCfg = nc
	b.mu.Unlock()
	b.log.Warn("AUDIT risk settings reloaded", "by", by, "file", b.cfgPath)
	if b.journal != nil {
		if _, err := b.journal.Append("audit.risk", map[string]any{"by": by, "risk": nc.Risk, "routes": nc.Routes,
			"instruments": nc.Instruments, "accounts": nc.Accounts}); err != nil {
			b.log.Error("audit journal write failed", "err", err)
		}
	}
	return nil
}

// tradingMarkets lists the markets with trading switched on. Their OKX
// prices are followed even before a counterparty subscribes, so the console
// shows them and orders always have a fresh mid.
func tradingMarkets(c *config.Config) []string {
	var out []string
	for sym, m := range c.Risk.Markets {
		if m.Trading {
			out = append(out, sym)
		}
	}
	sort.Strings(out)
	return out
}

func sameStructure(a, b *config.Config) error {
	if len(a.Accounts) != len(b.Accounts) || len(a.Instruments) != len(b.Instruments) {
		return errors.New("accounts or instruments added or removed")
	}
	for i := range a.Accounts {
		x, y := a.Accounts[i], b.Accounts[i]
		if x.Name != y.Name || x.VaultRef != y.VaultRef || x.Enabled != y.Enabled || x.OrderLinks != y.OrderLinks {
			return fmt.Errorf("account %s changed beyond its limits", x.Name)
		}
	}
	for i := range a.Instruments {
		x, y := a.Instruments[i], b.Instruments[i]
		if x.HubSymbol != y.HubSymbol || x.InstID != y.InstID || x.InstType != y.InstType || x.TdMode != y.TdMode ||
			x.Account != y.Account || !x.LotMultiplier.Equal(y.LotMultiplier) {
			return fmt.Errorf("instrument %s changed beyond its limits", x.HubSymbol)
		}
	}
	return nil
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
	start := time.Now()
	// Working orders: one lookup each, within their own time budget, so a
	// long list never starves the open-orders and fills checks.
	lctx, lcancel := context.WithTimeout(ctx, 20*time.Second)
	var lookErr error
	for _, ref := range b.Orders.Working() {
		if ref.Account != account {
			continue
		}
		u, err := b.rest.GetOrder(lctx, cr, ref.InstID, ref.ClOrdID)
		switch {
		case errors.Is(err, okx.ErrOrderNotFound):
			continue // the router's own lookup decides an unacked order
		case err != nil:
			lookErr = fmt.Errorf("order %s: %w", ref.ClOrdID, err)
		}
		if lookErr != nil {
			break
		}
		b.Orders.OnReconciled(u)
	}
	lcancel()
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	open, err := b.rest.PendingOrders(rctx, cr)
	if err != nil {
		return fmt.Errorf("open orders: %w", err)
	}
	b.metrics.reconBreak.WithLabelValues(account).Set(float64(b.Orders.OnOpenOrders(account, open)))
	// First pass after a start or takeover: the full lookback. Later
	// passes: from 15 minutes before the previous pass started.
	since := time.Now().Add(-b.cfg.Orders.FillsLookback.Duration)
	b.mu.Lock()
	if t, ok := b.fillsSince[account]; ok {
		since = t
	}
	b.mu.Unlock()
	fills, err := b.rest.Fills(rctx, cr, since)
	if err != nil {
		return fmt.Errorf("fills: %w", err)
	}
	b.Orders.OnFills(account, fills)
	if lookErr != nil {
		return lookErr
	}
	b.mu.Lock()
	b.fillsSince[account] = start.Add(-15 * time.Minute)
	b.mu.Unlock()
	return nil
}

// crash stops the node abruptly, as a process kill would: no cancels, no
// Cancel All After disarm, no lease release (tests).
func (b *Bridge) crash() {
	b.stopOnce.Do(func() {
		if b.journal != nil {
			b.journal.Close() // nothing more reaches JetStream
		}
		b.Orders.SetFenced(true)
		b.ready.Store(false)
		b.stopFIX()
		b.cancel()
		b.wg.Wait()
	})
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
	b.ready.Store(false)
	b.stopFIX()
	b.cancel()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		b.log.Error("bridge stop timed out", "err", errors.New("background loops did not exit"))
	}
	if b.journal != nil {
		b.journal.Close()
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

// journalWait is how long Start keeps retrying the journal connection.
func (o Options) journalWait() time.Duration {
	if o.JournalWait > 0 {
		return o.JournalWait
	}
	return 2 * time.Minute
}

// routerJournal adapts the JetStream journal to the router's interfaces,
// including group commit (one message per batch).
type routerJournal struct{ j *journal.Journal }

func (a routerJournal) Append(kind string, v any) (uint64, error) { return a.j.Append(kind, v) }

func (a routerJournal) AppendBatch(items []orders.JournalItem) (orders.JournalAck, error) {
	its := make([]journal.Item, len(items))
	for i, it := range items {
		its[i] = journal.Item{Kind: it.Kind, Data: it.Data}
	}
	ack, err := a.j.AppendBatchAsync(its)
	if err != nil {
		return nil, err
	}
	return ack, nil
}

// ReloadPasswords re-reads every FIX session's password from the secret
// store and uses it at the session's next Logon, without a restart
// (sessions logged on now stay logged on). Nothing changes if any password
// cannot be read.
func (b *Bridge) ReloadPasswords(by string) error {
	pws := map[string]string{}
	var targets []string
	for _, s := range b.cfg.FIX.Sessions {
		if r, ok := b.sec.(secrets.Refresher); ok {
			r.Forget(s.PasswordRef)
		}
		pw, err := b.sec.Secret(s.PasswordRef)
		if err != nil {
			return fmt.Errorf("%s password: %w", s.TargetCompID, err)
		}
		pws[s.TargetCompID] = pw
		targets = append(targets, s.TargetCompID)
	}
	b.fixMu.Lock()
	b.passwords = pws
	if b.fix != nil {
		for target, pw := range pws {
			b.fix.SetPassword(target, pw)
		}
	}
	b.fixMu.Unlock()
	b.log.Warn("AUDIT FIX session passwords reloaded", "by", by, "sessions", targets)
	if b.journal != nil {
		// Never the passwords.
		if _, err := b.journal.Append("audit.passwords", map[string]any{"by": by, "sessions": targets}); err != nil {
			b.log.Error("audit journal write failed", "err", err)
		}
	}
	return nil
}
