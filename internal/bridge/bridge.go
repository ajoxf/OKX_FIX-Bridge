// Package bridge wires the components together: instrument cache, dual OKX
// public feeds, the market data engine and the FIX acceptor. cmd/okx-fix-bridge
// and the end-to-end tests both use it.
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
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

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

	srv, err := fixserver.New(fixserver.Options{
		Config: c, Secrets: o.Secrets, Logger: o.Logger,
		Handlers:    map[string]fixserver.Handler{config.RoleQuote: quotes},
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
