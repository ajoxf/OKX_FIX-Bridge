// Command okx-fake serves a fake OKX (instruments REST + public WebSocket
// books5) so the bridge can be run end to end without OKX access. Prices
// random-walk around a start value.
//
//	okx-fake -listen 127.0.0.1:8443
//	nexus-fix-bridge -config configs/bridge.example.json -okx-base http://127.0.0.1:8443
package main

import (
	"flag"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8443", "listen address")
	retain := flag.Duration("retain", 0, "forget finished orders and fills older than this (long soak runs); 0 keeps all")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	fake := okxfake.New()
	fake.Interval = 100 * time.Millisecond
	go walk(fake, "BTC-USDT", decimal.NewFromInt(50000), decimal.RequireFromString("0.1"), "1.25")
	go walk(fake, "ETH-USDT", decimal.NewFromInt(3000), decimal.RequireFromString("0.01"), "10")
	go walk(fake, "BTC-USDT-SWAP", decimal.NewFromInt(50010), decimal.RequireFromString("0.1"), "250")
	go walk(fake, "XAU-USDT-SWAP", decimal.NewFromInt(2600), decimal.RequireFromString("0.01"), "500")
	if *retain > 0 {
		go func() {
			for range time.Tick(time.Minute) {
				fake.Prune(*retain)
			}
		}()
	}

	log.Info("okx-fake listening", "addr", *listen)
	srv := &http.Server{Addr: *listen, Handler: fake.Handler(), ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}

// walk moves a mid price by whole ticks and publishes a 5-level book.
func walk(f *okxfake.Server, inst string, mid, tick decimal.Decimal, size string) {
	for {
		mid = mid.Add(tick.Mul(decimal.NewFromInt(int64(rand.IntN(5) - 2))))
		var bids, asks []okxfake.Level
		for i := int64(1); i <= 5; i++ {
			bids = append(bids, okxfake.Level{mid.Sub(tick.Mul(decimal.NewFromInt(i))).String(), size})
			asks = append(asks, okxfake.Level{mid.Add(tick.Mul(decimal.NewFromInt(i))).String(), size})
		}
		f.SetBook(inst, bids, asks)
		time.Sleep(200 * time.Millisecond)
	}
}
