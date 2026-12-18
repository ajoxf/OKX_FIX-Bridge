package bridge

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

func portOpen(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 200*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// A standby keeps OKX warm but does not listen; promotion opens the ports
// and trading works; demotion closes them again and fences orders.
func TestStandbyPromoteDemote(t *testing.T) {
	e := setupWith(t, func(c *config.Config) { c.HA.Role = "standby" })
	tr, _ := e.cfg.Session(config.RoleTrade)
	if portOpen(tr.Port) {
		t.Fatal("standby is listening on the trade port")
	}
	if e.br.Active() || !e.br.Orders.Fenced() {
		t.Fatal("standby is not fenced")
	}
	waitFor(t, "warm feeds", func() bool {
		for _, up := range e.br.FeedStatus() {
			if up {
				return true
			}
		}
		return false
	})
	if calls, _ := e.fake.CancelAllAfter(); len(calls) != 0 {
		t.Fatalf("standby touched Cancel All After: %v", calls)
	}

	e.br.HA.Set(ha.Active)
	waitFor(t, "ports open", func() bool { return portOpen(tr.Port) })
	e.hub = startHub(t, e.cfg)
	if err := e.hub.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
		t.Fatal(err)
	}
	waitQuote(t, e.hub, 5*time.Second, "quote", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	xs := send(t, e, hubsim.Order{ClOrdID: "a1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if xs[len(xs)-1].OrdStatus != "2" {
		t.Fatalf("order on promoted node: %+v", xs)
	}

	e.br.HA.Set(ha.Standby)
	waitFor(t, "ports closed", func() bool { return !portOpen(tr.Port) && e.br.Orders.Fenced() })
	// Promote again: a fresh acceptor must start (sessions re-register).
	e.br.HA.Set(ha.Active)
	waitFor(t, "ports open again", func() bool { return portOpen(tr.Port) && !e.br.Orders.Fenced() })
}

func TestStandbyShutdownSendsNothing(t *testing.T) {
	e := setupWith(t, func(c *config.Config) { c.HA.Role = "standby" })
	e.br.Stop()
	if calls, _ := e.fake.CancelAllAfter(); len(calls) != 0 {
		t.Fatalf("standby sent Cancel All After on shutdown: %v", calls)
	}
}
