package fixserver

import (
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	b, err := os.ReadFile("../../configs/bridge.example.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	c.FIX.DataDictionary = "../../spec/FIX44.xml"
	c.FIX.StoreDir = t.TempDir()
	c.FIX.LogDir = t.TempDir()
	for i := range c.FIX.Sessions {
		c.FIX.Sessions[i].Port = freePort(t)
	}
	return c
}

var testSecrets = secrets.EnvStore{Lookup: func(k string) (string, bool) {
	m := map[string]string{
		secrets.EnvName("fix/okx_live_q"):   "quote-pw",
		secrets.EnvName("fix/okx_live_t"):   "trade-pw",
		secrets.EnvName("fix/okx_dropcopy"): "dc-pw",
	}
	v, ok := m[k]
	return v, ok
}}

func startServer(t *testing.T, c *config.Config) *Server {
	t.Helper()
	srv, err := New(Options{Config: c, Secrets: testSecrets, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), MemoryStore: true, NullLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	return srv
}

func hubSessions(c *config.Config, quotePw, tradePw string) []hubsim.Session {
	q, _ := c.Session(config.RoleQuote)
	tr, _ := c.Session(config.RoleTrade)
	return []hubsim.Session{
		{Name: "quote", SenderCompID: q.TargetCompID, TargetCompID: q.SenderCompID, Host: "127.0.0.1", Port: q.Port, Password: quotePw},
		{Name: "trade", SenderCompID: tr.TargetCompID, TargetCompID: tr.SenderCompID, Host: "127.0.0.1", Port: tr.Port, Password: tradePw},
	}
}

func TestHubLogsOnToQuoteAndTrade(t *testing.T) {
	c := testConfig(t)
	srv := startServer(t, c)

	hub, err := hubsim.Start(slog.New(slog.NewTextHandler(io.Discard, nil)), 5, "../../spec/FIX44.xml", hubSessions(c, "quote-pw", "trade-pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Stop()
	if err := hub.WaitLogon(10*time.Second, "quote", "trade"); err != nil {
		t.Fatal(err)
	}

	// The server reports both sessions logged on; dropcopy is configured but idle.
	deadline := time.Now().Add(5 * time.Second)
	for {
		on := map[string]bool{}
		for _, s := range srv.Status() {
			on[s.Role] = s.LoggedOn
		}
		if on["quote"] && on["trade"] && !on["dropcopy"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected status: %+v", srv.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestBadPasswordIsRejected(t *testing.T) {
	c := testConfig(t)
	srv := startServer(t, c)

	hub, err := hubsim.Start(slog.New(slog.NewTextHandler(io.Discard, nil)), 5, "../../spec/FIX44.xml", hubSessions(c, "quote-pw", "WRONG"))
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Stop()

	// Quote logs on; trade must not within the window.
	if err := hub.WaitLogon(10*time.Second, "quote"); err != nil {
		t.Fatal(err)
	}
	if err := hub.WaitLogon(3*time.Second, "trade"); err == nil {
		t.Fatal("trade session logged on with a wrong password")
	}
	for _, s := range srv.Status() {
		if s.Role == "trade" && (s.LoggedOn || s.LogonRejects == 0) {
			t.Fatalf("trade status wrong: %+v", s)
		}
	}
}

func TestMissingPasswordFailsStartup(t *testing.T) {
	c := testConfig(t)
	_, err := New(Options{Config: c, Secrets: secrets.EnvStore{Lookup: func(string) (string, bool) { return "", false }}, MemoryStore: true, NullLog: true})
	if err == nil {
		t.Fatal("expected startup to fail without session passwords")
	}
}

func TestRedactFIX(t *testing.T) {
	soh := "\x01"
	in := "8=FIX.4.4" + soh + "35=A" + soh + "1554=keep" + soh + "554=secret" + soh + "925=newsecret" + soh + "10=000" + soh
	got := string(RedactFIX([]byte(in)))
	want := "8=FIX.4.4" + soh + "35=A" + soh + "1554=keep" + soh + "554=***" + soh + "925=***" + soh + "10=000" + soh
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if string(RedactFIX([]byte("35=0"+soh))) != "35=0"+soh {
		t.Fatal("message without secrets must be unchanged")
	}
}
