// Command live-check runs a short order test suite through a running bridge,
// the way the oneZero Hub would: it logs on like hub-sim, takes a quote and
// sends real orders. Use it against the OKX demo, or against a LIVE test
// account with the bridge in live-test mode (docs/LIVE_TESTING.md).
//
// By default every order is passive: priced at the deepest visible level on
// its own side of the book (5 levels away), so it should not fill even if the
// market moves a little. -fill adds one tiny round trip that really trades
// (IOC buy limited at the 5th ask, then IOC sell limited at the 5th bid) and
// costs the spread plus fees.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

type result struct {
	name, detail string
	ok           bool
}

func main() {
	host := flag.String("host", "127.0.0.1", "bridge host")
	qPort := flag.Int("quote-port", 10528, "quote session port")
	tPort := flag.Int("trade-port", 10529, "trade session port")
	hubQ := flag.String("hub-quote-compid", "API-MentoMarkets_OKX_Q", "Hub CompID on the quote session")
	hubT := flag.String("hub-trade-compid", "API-MentoMarkets_OKX_T", "Hub CompID on the trade session")
	brQ := flag.String("bridge-quote-compid", "OKXBridge_Q", "bridge CompID on the quote session")
	brT := flag.String("bridge-trade-compid", "OKXBridge_T", "bridge CompID on the trade session")
	dict := flag.String("dict", "spec/FIX44.xml", "FIX data dictionary")
	symbol := flag.String("symbol", "BTCUSD", "Hub symbol to test")
	qty := flag.String("qty", "0.0001", "order quantity in Hub units (keep it at the instrument minimum)")
	fill := flag.Bool("fill", false, "also run one real round trip (buy at ask, sell at bid): trades and pays fees")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	c, err := hubsim.Start(log, 30, *dict, []hubsim.Session{
		{Name: "quote", SenderCompID: *hubQ, TargetCompID: *brQ, Host: *host, Port: *qPort, Password: os.Getenv("HUBSIM_QUOTE_PASSWORD")},
		{Name: "trade", SenderCompID: *hubT, TargetCompID: *brT, Host: *host, Port: *tPort, Password: os.Getenv("HUBSIM_TRADE_PASSWORD")},
	})
	if err != nil {
		fatal(err)
	}
	defer c.Stop()
	if err := c.WaitLogon(15*time.Second, "quote", "trade"); err != nil {
		fatal(err)
	}
	if err := c.SubscribeMD("quote", "live-check", "1", 5, *symbol); err != nil {
		fatal(err)
	}
	quote := func() hubsim.Quote {
		deadline := time.After(10 * time.Second)
		for {
			select {
			case q := <-c.Quotes:
				if q.Rejected {
					fatal(fmt.Errorf("market data rejected: %s", q.Text))
				}
				if q.Symbol == *symbol && len(q.Bids) > 0 && len(q.Asks) > 0 {
					return q
				}
			case <-deadline:
				fatal(fmt.Errorf("no live quote for %s", *symbol))
			}
		}
	}
	q := quote()
	fmt.Printf("quote %s: bid %s x %s | ask %s x %s\n", *symbol, q.Bids[0].Px, q.Bids[0].Qty, q.Asks[0].Px, q.Asks[0].Qty)

	run := time.Now().Unix()
	n := 0
	send := func(side, ordType, tif, qty, px string) []hubsim.Exec {
		n++
		id := fmt.Sprintf("LC%d-%d", run, n)
		if err := c.SendOrder("trade", hubsim.Order{ClOrdID: id, Symbol: *symbol, Side: side, OrdType: ordType, TIF: tif, Qty: qty, Price: px, Account: "live-check"}); err != nil {
			fatal(err)
		}
		var got []hubsim.Exec
		deadline := time.After(15 * time.Second)
		for {
			select {
			case x := <-c.Execs:
				if x.ClOrdID != id {
					continue
				}
				got = append(got, x)
				if x.OrdStatus == "2" || x.OrdStatus == "4" || x.OrdStatus == "8" {
					return got
				}
			case <-deadline:
				return got
			}
		}
	}
	final := func(xs []hubsim.Exec) hubsim.Exec {
		if len(xs) == 0 {
			return hubsim.Exec{OrdStatus: "?", Text: "no report within 15 s"}
		}
		return xs[len(xs)-1]
	}

	var res []result
	check := func(name string, ok bool, x hubsim.Exec) {
		res = append(res, result{name, fmt.Sprintf("status=%s cum=%s text=%q", x.OrdStatus, x.CumQty, x.Text), ok})
	}

	deepBid := func(q hubsim.Quote) string { return q.Bids[len(q.Bids)-1].Px }
	deepAsk := func(q hubsim.Quote) string { return q.Asks[len(q.Asks)-1].Px }

	// 1. Passive IOC buy below the bid: should be cancelled unfilled.
	x := final(send("1", "2", "3", *qty, deepBid(q)))
	check("passive IOC buy is cancelled unfilled", x.OrdStatus == "4" && isZero(x.CumQty), x)
	// 2. Passive FOK sell above the ask: should be killed.
	q = quote()
	x = final(send("2", "2", "4", *qty, deepAsk(q)))
	check("passive FOK sell is killed", x.OrdStatus == "4" && isZero(x.CumQty), x)
	// 3. Price far outside the collar: the bridge rejects before OKX.
	far := mustDec(q.Bids[0].Px).Mul(decimal.RequireFromString("0.5")).Round(0).String()
	x = final(send("1", "2", "3", *qty, far))
	check("price outside the collar is rejected by the bridge", x.OrdStatus == "8" && strings.Contains(x.Text, "collar"), x)

	if *fill {
		q = quote()
		buy := final(send("1", "2", "3", *qty, deepAsk(q)))
		check("aggressive IOC buy fills", !isZero(buy.CumQty), buy)
		if !isZero(buy.CumQty) {
			q = quote()
			sell := final(send("2", "2", "3", buy.CumQty, deepBid(q)))
			check("IOC sell at bid flattens the position", sell.CumQty == buy.CumQty, sell)
			if sell.CumQty != buy.CumQty {
				fmt.Printf("WARNING: position not flat: bought %s, sold %s. Flatten manually on OKX.\n", buy.CumQty, sell.CumQty)
			}
		}
	}

	failed := 0
	for _, r := range res {
		mark := "PASS"
		if !r.ok {
			mark = "FAIL"
			failed++
		}
		fmt.Printf("%s  %-52s %s\n", mark, r.name, r.detail)
	}
	if failed > 0 {
		os.Exit(1)
	}
}

func isZero(s string) bool {
	d, err := decimal.NewFromString(s)
	return err == nil && d.IsZero()
}

func mustDec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		fatal(err)
	}
	return d
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "live-check:", err)
	os.Exit(2)
}
