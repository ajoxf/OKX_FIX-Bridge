// Command hub-sim connects to the bridge the way the oneZero Hub does: a Quote
// and a Trade session with Logon passwords. Passwords come from the
// HUBSIM_QUOTE_PASSWORD and HUBSIM_TRADE_PASSWORD environment variables.
package main

import (
	"flag"
	"log/slog"
	"os"
	"os/signal"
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
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	c, err := hubsim.Start(log, 30, []hubsim.Session{
		{Name: "quote", SenderCompID: *hubQ, TargetCompID: *brQ, Host: *host, Port: *qPort, Password: os.Getenv("HUBSIM_QUOTE_PASSWORD")},
		{Name: "trade", SenderCompID: *hubT, TargetCompID: *brT, Host: *host, Port: *tPort, Password: os.Getenv("HUBSIM_TRADE_PASSWORD")},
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

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	for {
		select {
		case e := <-c.Events:
			log.Info("event", "session", e.Session, "logged_on", e.LoggedOn, "text", e.Text)
		case <-sig:
			return
		}
	}
}
