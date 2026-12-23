// Command loadtest measures the bridge's order throughput and latency in one
// process: okx-fake, a JetStream cluster (embedded, 3 nodes, R3 journal),
// the bridge in lease mode, and hub-sim sending IOC orders that fill.
//
//	go run ./cmd/loadtest -orders 20000 -rate 5000 -inflight 2000
//
// It prints orders/s completed, client round-trip latency and the bridge's
// internal FIX-in to OKX-out latency (p50 / p99 / max). OKX rate limits are
// switched off in the bridge for this run (okx-fake has none); real OKX
// limits are per instrument and sub-account, so production throughput
// comes from spreading orders across sub-accounts and instruments.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/bridge"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// runT satisfies jstest.T outside a test.
type runT struct {
	dirs     []string
	cleanups []func()
}

func (r *runT) Helper()                   {}
func (r *runT) Fatal(a ...any)            { fmt.Fprintln(os.Stderr, a...); os.Exit(2) }
func (r *runT) Fatalf(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...); os.Exit(2) }
func (r *runT) Cleanup(f func())          { r.cleanups = append(r.cleanups, f) }
func (r *runT) TempDir() string {
	d, _ := os.MkdirTemp("", "loadtest")
	r.dirs = append(r.dirs, d)
	return d
}
func (r *runT) done() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
	for _, d := range r.dirs {
		_ = os.RemoveAll(d)
	}
}

func freePort() int {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Result is the JSON summary.
type Result struct {
	Mode            string  `json:"mode"`
	Orders          int     `json:"orders"`
	Completed       int     `json:"completed"`
	Rejected        int     `json:"rejected"`
	Seconds         float64 `json:"seconds"`
	OrdersPerSecond float64 `json:"orders_per_second"`
	ClientP50ms     float64 `json:"client_p50_ms"`
	ClientP99ms     float64 `json:"client_p99_ms"`
	FixToOKXP50ms   float64 `json:"fix_to_okx_p50_ms"`
	FixToOKXP99ms   float64 `json:"fix_to_okx_p99_ms"`
	FixToOKXMaxms   float64 `json:"fix_to_okx_max_ms"`
	HeapMB          float64 `json:"heap_mb"`
	Goroutines      int     `json:"goroutines"`
}

func main() {
	orders := flag.Int("orders", 5000, "orders to send")
	rate := flag.Int("rate", 2000, "target send rate (orders/s)")
	inflight := flag.Int("inflight", 1000, "max orders awaiting a final report")
	mode := flag.String("mode", "lease", "lease (3-node JetStream journal) or static (no journal)")
	cfgPath := flag.String("config", "configs/bridge.example.json", "base config")
	dict := flag.String("dict", "spec/ONEZERO44.xml", "FIX data dictionary")
	minRate := flag.Float64("min-rate", 0, "exit 1 if completed orders/s is below this")
	cpuProfile := flag.String("cpuprofile", "", "write a CPU profile of the run")
	verbose := flag.Bool("v", false, "log the bridge's warnings and errors to stderr")
	jsURLs := flag.String("jetstream", "", "comma-separated URLs of an existing 3-node JetStream cluster (lease mode); default: start one in this process")
	flag.Parse()

	rt := &runT{}
	defer rt.done()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	brLog := quiet
	if *verbose {
		brLog = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}

	fake := okxfake.New()
	fake.SetBook("BTC-USDT", []okxfake.Level{{"50000", "1000000"}}, []okxfake.Level{{"50000.1", "1000000"}})
	fake.SetBook("BTC-USDT-SWAP", []okxfake.Level{{"50010", "100000000"}}, []okxfake.Level{{"50010.5", "100000000"}})
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	ep := &okx.Endpoints{REST: srv.URL, WSPublic: ws + "/ws/v5/public", WSPrivate: ws + "/ws/v5/private", Simulated: true}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		rt.Fatal(err)
	}
	cfg.FIX.DataDictionary = *dict
	cfg.FIX.StoreDir, cfg.FIX.LogDir = rt.TempDir(), rt.TempDir()
	for i := range cfg.FIX.Sessions {
		cfg.FIX.Sessions[i].Port = freePort()
	}
	cfg.Risk = config.Risk{}
	for i := range cfg.Instruments {
		cfg.Instruments[i].MaxNetPosition = cfg.Instruments[i].MaxNetPosition.Mul(cfg.Instruments[i].MaxNetPosition).Mul(cfg.Instruments[i].MaxNetPosition)
	}
	cfg.Orders.QueueSize = 100000
	if *mode == "lease" {
		cfg.HA.Mode = "lease"
		if *jsURLs != "" {
			cfg.Storage.JetStreamURLs = strings.Split(*jsURLs, ",")
		} else {
			cfg.Storage.JetStreamURLs = jstest.Start(rt, 3).AllURLs()
		}
		cfg.Storage.JournalReplicas = 3
		cfg.Storage.JournalPrefix = fmt.Sprintf("load%d", time.Now().UnixNano())
	}

	var mu sync.Mutex
	var fixToOKX []time.Duration
	sec := secrets.EnvStore{Lookup: func(k string) (string, bool) {
		m := map[string]string{
			secrets.EnvName("fix/okx_live_q"): "q", secrets.EnvName("fix/okx_live_t"): "t", secrets.EnvName("fix/okx_dropcopy"): "d",
			secrets.EnvName("okx/uat-demo") + "_API_KEY": okxfake.FakeAPIKey, secrets.EnvName("okx/uat-demo") + "_SECRET_KEY": okxfake.FakeSecret,
			secrets.EnvName("okx/uat-demo") + "_PASSPHRASE": okxfake.FakePassphrase,
		}
		v, ok := m[k]
		return v, ok
	}}
	br, err := bridge.Start(context.Background(), bridge.Options{Config: cfg, Secrets: sec, Logger: brLog, Endpoints: ep, NullLog: true,
		MemoryStore: true, LoadTestNoRateLimits: true,
		LoadTestObserve: func(stage string, d time.Duration) {
			if stage == "fix_to_okx" {
				mu.Lock()
				fixToOKX = append(fixToOKX, d)
				mu.Unlock()
			}
		}})
	if err != nil {
		rt.Fatal(err)
	}
	defer br.Stop()
	for deadline := time.Now().Add(20 * time.Second); !(br.Active() && br.Ready()); {
		if time.Now().After(deadline) {
			rt.Fatal("bridge did not become active")
		}
		time.Sleep(50 * time.Millisecond)
	}

	q, _ := cfg.Session(config.RoleQuote)
	tr, _ := cfg.Session(config.RoleTrade)
	hub, err := hubsim.Start(quiet, 30, *dict, []hubsim.Session{
		{Name: "quote", SenderCompID: q.TargetCompID, TargetCompID: q.SenderCompID, Host: "127.0.0.1", Port: q.Port, Password: "q"},
		{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: tr.Port, Password: "t"},
	})
	if err != nil {
		rt.Fatal(err)
	}
	defer hub.Stop()
	if err := hub.WaitLogon(15*time.Second, "quote", "trade"); err != nil {
		rt.Fatal(err)
	}
	if err := hub.SubscribeMD("quote", "md", "1", 1, "BTCUSD"); err != nil {
		rt.Fatal(err)
	}
	for got := false; !got; {
		select {
		case qt := <-hub.Quotes:
			got = qt.Symbol == "BTCUSD" && len(qt.Bids) > 0
		case <-time.After(10 * time.Second):
			rt.Fatal("no market data")
		}
	}
	go func() { // keep draining quotes
		for range hub.Quotes {
		}
	}()

	sent := make(map[string]time.Time, *orders)
	var sentMu sync.Mutex
	slots := make(chan struct{}, *inflight)
	var rtts []time.Duration
	completed, rejected := 0, 0
	done := make(chan struct{})
	go func() {
		for x := range hub.Execs {
			if x.OrdStatus != "2" && x.OrdStatus != "4" && x.OrdStatus != "8" {
				continue
			}
			sentMu.Lock()
			t0, ok := sent[x.ClOrdID]
			delete(sent, x.ClOrdID)
			sentMu.Unlock()
			if !ok {
				continue
			}
			rtts = append(rtts, time.Since(t0))
			completed++
			if x.OrdStatus == "8" {
				rejected++
				if rejected <= 3 {
					fmt.Fprintln(os.Stderr, "reject:", x.Text)
				}
			}
			<-slots
			if completed == *orders {
				close(done)
				return
			}
		}
	}()

	if *cpuProfile != "" {
		f, err := os.Create(*cpuProfile)
		if err != nil {
			rt.Fatal(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			rt.Fatal(err)
		}
	}
	start := time.Now()
	interval := time.Second / time.Duration(*rate)
	next := start
	for i := 0; i < *orders; i++ {
		slots <- struct{}{}
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
		next = next.Add(interval)
		id := fmt.Sprintf("L%d", i)
		side, px := "1", "50000.1"
		if i%2 == 1 {
			side, px = "2", "50000"
		}
		sentMu.Lock()
		sent[id] = time.Now()
		sentMu.Unlock()
		if err := hub.SendOrder("trade", hubsim.Order{ClOrdID: id, Symbol: "BTCUSD", Side: side, OrdType: "2", TIF: "3", Qty: "0.001", Price: px, OnBehalfOf: "LOAD"}); err != nil {
			rt.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Minute):
		fmt.Fprintf(os.Stderr, "timed out: %d of %d completed\n", completed, *orders)
	}
	elapsed := time.Since(start)
	if *cpuProfile != "" {
		pprof.StopCPUProfile()
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	mu.Lock()
	res := Result{Mode: *mode, Orders: *orders, Completed: completed, Rejected: rejected, Seconds: elapsed.Seconds(),
		OrdersPerSecond: float64(completed) / elapsed.Seconds(),
		ClientP50ms:     pct(rtts, 0.50), ClientP99ms: pct(rtts, 0.99),
		FixToOKXP50ms: pct(fixToOKX, 0.50), FixToOKXP99ms: pct(fixToOKX, 0.99), FixToOKXMaxms: pct(fixToOKX, 1),
		HeapMB: float64(ms.HeapAlloc) / (1 << 20), Goroutines: runtime.NumGoroutine()}
	mu.Unlock()
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
	if rejected > 0 || completed < *orders || (*minRate > 0 && res.OrdersPerSecond < *minRate) {
		os.Exit(1)
	}
}

func pct(ds []time.Duration, p float64) float64 {
	if len(ds) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := int(float64(len(s)-1) * p)
	return float64(s[i].Microseconds()) / 1000
}
