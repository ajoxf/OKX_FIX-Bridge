// Command hub-sim connects to the bridge the way the oneZero Hub does: a Quote
// and a Trade session with Logon passwords, then subscribes to market data
// and prints every quote. Passwords come from the HUBSIM_QUOTE_PASSWORD and
// HUBSIM_TRADE_PASSWORD environment variables.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

func main() {
	host := flag.String("host", "127.0.0.1", "bridge host")
	qPort := flag.Int("quote-port", 10528, "quote session port")
	tPort := flag.Int("trade-port", 10529, "trade session port")
	hubQ := flag.String("hub-quote-compid", "API-MentoMarkets_OKX_Q", "Hub CompID on the quote session")
	hubT := flag.String("hub-trade-compid", "API-MentoMarkets_OKX_T", "Hub CompID on the trade session")
	brQ := flag.String("bridge-quote-compid", "OKXBridge_Q", "bridge CompID on the quote session")
	brT := flag.String("bridge-trade-compid", "OKXBridge_T", "bridge CompID on the trade session")
	dict := flag.String("dict", "spec/ONEZERO44.xml", "FIX data dictionary")
	symbols := flag.String("symbols", "BTCUSD", "comma-separated Hub symbols to subscribe (empty: none)")
	depth := flag.Int("depth", 5, "market depth to request")
	altHost := flag.String("alt-host", "", "standby bridge host (host list failover), same ports")
	flag.Parse()
	var altHosts []string
	var altQ, altT []int
	if *altHost != "" {
		altHosts, altQ, altT = []string{*altHost}, []int{*qPort}, []int{*tPort}
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	c, err := hubsim.Start(log, 30, *dict, []hubsim.Session{
		{Name: "quote", SenderCompID: *hubQ, TargetCompID: *brQ, Host: *host, Port: *qPort, AltHosts: altHosts, AltPorts: altQ,
			Password: os.Getenv("HUBSIM_QUOTE_PASSWORD")},
		{Name: "trade", SenderCompID: *hubT, TargetCompID: *brT, Host: *host, Port: *tPort, AltHosts: altHosts, AltPorts: altT,
			Password: os.Getenv("HUBSIM_TRADE_PASSWORD")},
	})
	if err != nil {
		log.Error("start", "err", err)
		os.Exit(1)
	}
	defer c.Stop()
	if err := c.WaitLogon(15*time.Second, "quote", "trade"); err != nil {
		log.Error("logon", "err", err)
		os.Exit(1)
	}
	log.Info("both sessions logged on; Ctrl+C to exit")
	if *symbols != "" {
		if err := c.SubscribeMD("quote", "hubsim-1", "1", *depth, strings.Split(*symbols, ",")...); err != nil {
			log.Error("subscribe", "err", err)
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	for {
		select {
		case e := <-c.Events:
			log.Info("event", "session", e.Session, "logged_on", e.LoggedOn, "text", e.Text)
		case q := <-c.Quotes:
			switch {
			case q.Rejected:
				fmt.Printf("REJECT  %s %s\n", q.MDReqID, q.Text)
			case len(q.Bids) == 0 && len(q.Asks) == 0:
				fmt.Printf("%-12s PULLED (no price)\n", q.Symbol)
			default:
				bid, ask := "-", "-"
				if len(q.Bids) > 0 {
					bid = q.Bids[0].Qty + " @ " + q.Bids[0].Px
				}
				if len(q.Asks) > 0 {
					ask = q.Asks[0].Px + " x " + q.Asks[0].Qty
				}
				fmt.Printf("%-12s %24s | %-24s (%d/%d levels)\n", q.Symbol, bid, ask, len(q.Bids), len(q.Asks))
			}
		case <-sig:
			return
		}
	}
}
