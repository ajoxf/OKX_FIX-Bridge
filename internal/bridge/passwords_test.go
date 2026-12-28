package bridge

import (
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// A password made in the console applies without a restart: the session
// logged on now keeps trading; its next Logon needs the new password.
func TestPasswordReloadLive(t *testing.T) {
	e := setup(t)
	e.br.sec = secrets.EnvStore{Lookup: func(k string) (string, bool) {
		if k == secrets.EnvName("fix/okx_live_t") {
			return "t-new", true
		}
		return testSecrets.Lookup(k)
	}}
	if err := e.br.ReloadPasswords("test"); err != nil {
		t.Fatal(err)
	}
	xs := send(t, e, hubsim.Order{ClOrdID: "p1", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1"})
	if len(xs) == 0 || xs[0].ClOrdID != "p1" {
		t.Fatalf("connected session got no report: %+v", xs)
	}

	tr, _ := e.cfg.Session(config.RoleTrade)
	e.hub.Stop()
	logon := func(pw string) error {
		c, err := hubsim.Start(quiet(), 5, "../../spec/ONEZERO44.xml", []hubsim.Session{
			{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: tr.Port, Password: pw}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Stop()
		return c.WaitLogon(3*time.Second, "trade")
	}
	if err := logon("t"); err == nil {
		t.Fatal("old password still accepted")
	}
	if err := logon("t-new"); err != nil {
		t.Fatalf("new password refused: %v", err)
	}
	// A missing password changes nothing.
	e.br.sec = secrets.EnvStore{Lookup: func(string) (string, bool) { return "", false }}
	if err := e.br.ReloadPasswords("test"); err == nil {
		t.Fatal("reload without passwords succeeded")
	}
	if err := logon("t-new"); err != nil {
		t.Fatalf("failed reload changed the password: %v", err)
	}
}

// FXCubic's ONEZERO provider: a second counterparty on sessions of its own
// in the oneZero format, beside the Hub. Same ClOrdID on both is fine.
func TestTwoOneZeroCounterparties(t *testing.T) {
	var q2, t2 config.FIXSession
	e := setupWith(t, func(c *config.Config) {
		q2 = config.FIXSession{Role: config.RoleQuote, SenderCompID: "NEXUS_Q", TargetCompID: "FXCUBIC_Q", Port: freePort(t), PasswordRef: "fix/fxcubic_q"}
		t2 = config.FIXSession{Role: config.RoleTrade, SenderCompID: "NEXUS_T", TargetCompID: "FXCUBIC_T", Port: freePort(t), PasswordRef: "fix/fxcubic_t"}
		c.FIX.Sessions = append(c.FIX.Sessions, q2, t2)
	})
	fx, err := hubsim.Start(quiet(), 5, "../../spec/ONEZERO44.xml", []hubsim.Session{
		{Name: "quote", SenderCompID: q2.TargetCompID, TargetCompID: q2.SenderCompID, Host: "127.0.0.1", Port: q2.Port, Password: "fq"},
		{Name: "trade", SenderCompID: t2.TargetCompID, TargetCompID: t2.SenderCompID, Host: "127.0.0.1", Port: t2.Port, Password: "ft"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fx.Stop)
	if err := fx.WaitLogon(10*time.Second, "quote", "trade"); err != nil {
		t.Fatal(err)
	}
	for _, h := range []*hubsim.Client{e.hub, fx} {
		if err := h.SubscribeMD("quote", "md", "1", 5, "BTCUSD"); err != nil {
			t.Fatal(err)
		}
		waitQuote(t, h, 5*time.Second, "live BTCUSD", func(q hubsim.Quote) bool { return q.Symbol == "BTCUSD" && len(q.Bids) > 0 })
	}
	o := hubsim.Order{ClOrdID: "same", Symbol: "BTCUSD", Side: "1", OrdType: "2", TIF: "3", Qty: "0.1", Price: "50000.1", Account: "book1"}
	for _, h := range []*hubsim.Client{e.hub, fx} {
		if err := h.SendOrder("trade", o); err != nil {
			t.Fatal(err)
		}
		xs := execsUntilFinal(t, h, "same")
		if last := xs[len(xs)-1]; last.OrdStatus != "2" {
			t.Fatalf("not filled: %+v", xs)
		}
	}
}
