package bridge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/console"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// Hint turns a start-up or connection error into what to do, in plain words.
// "" when there is nothing more specific to say than the error itself.
func Hint(err error) string {
	if err == nil {
		return ""
	}
	e := err.Error()
	has := func(s ...string) bool {
		for _, x := range s {
			if strings.Contains(e, x) {
				return true
			}
		}
		return false
	}
	switch {
	case has("50111", "Invalid OK-ACCESS-KEY"):
		return "OKX does not recognise the API key. In the secret, api_key must be the API key (not the secret key), copied whole, from a key that still exists"
	case has("50113", "Invalid Sign"):
		return "OKX rejected the signature: secret_key in the secret is wrong. Copy the secret key again"
	case has("50105", "PASSPHRASE"):
		return "The passphrase is wrong: passphrase in the secret must be the one chosen when the key was made"
	case has("50110", "IP"):
		return "OKX refused this server's address: bind the key to this server's Elastic IP in the OKX API settings"
	case has("50101", "environment"):
		return "The key is for the other OKX environment (a demo-trading key on live, or the reverse)"
	case has("50102", "Timestamp", "timestamp"):
		return "The server's clock is too far from OKX's; restart the server, or tell the developers"
	case has("position mode"):
		return "In the OKX sub-account's settings, set the position mode to One-way (net mode)"
	case has("no credentials", "instance role", "instance metadata"):
		return "Nexus cannot reach AWS Secrets Manager: attach the IAM role to the EC2 server (Actions > Security > Modify IAM role) and set its metadata hop limit to 2 (Actions > Instance settings > Modify instance metadata options)"
	case has("secretsmanager") && has("dial tcp", "timeout", "no such host", "connection refused", "Post \""):
		return "Nexus cannot reach AWS Secrets Manager over the network: check the server's internet access and the region in bridge.json"
	case has("access denied", "AccessDenied"):
		return "The server's IAM role may not read this secret: check the role's policy covers the secret's name"
	case errors.Is(err, secrets.ErrNotFound), has("secret not found"):
		return "Create the secret in AWS Secrets Manager under exactly the name shown (for an OKX key: three key/value pairs api_key, secret_key, passphrase)"
	case has("not found on OKX"):
		return "An instrument in the settings does not exist on OKX: check inst_id in bridge.json"
	}
	return ""
}

// SetupBackend serves the console while Nexus cannot start trading: it
// shows why, runs the Exchanges connection test against the vault, and
// does nothing else. Trading, FIX and kill switches are off: nothing runs.
type SetupBackend struct {
	cfg   *config.Config
	sec   secrets.Store
	ep    okx.Endpoints
	rest  *okx.RESTClient
	clock *okx.Clock
	err   error
}

// NewSetupBackend makes the backend for a node that failed to start with err.
func NewSetupBackend(cfg *config.Config, sec secrets.Store, ep okx.Endpoints, err error) *SetupBackend {
	clock := &okx.Clock{}
	rest := &okx.RESTClient{BaseURL: ep.REST, Simulated: ep.Simulated, HTTP: &http.Client{Timeout: 15 * time.Second}, Clock: clock}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, _ = clock.Sync(ctx, rest)
	cancel()
	return &SetupBackend{cfg: cfg, sec: sec, ep: ep, rest: rest, clock: clock, err: err}
}

var errNotRunning = errors.New("Nexus is not running (setup mode): fix the problem shown at the top of the page, then press Retry")

// Problem is the start-up error and what to do about it.
func (s *SetupBackend) Problem() (string, string) { return s.err.Error(), Hint(s.err) }

func (s *SetupBackend) Monitor() any                           { return nil }
func (s *SetupBackend) Quotes() any                            { return nil }
func (s *SetupBackend) KillSwitches() []orders.KillSwitch      { return []orders.KillSwitch{} }
func (s *SetupBackend) SetKill(orders.KillSwitch) (int, error) { return 0, errNotRunning }
func (s *SetupBackend) CancelAll(string) int                   { return 0 }
func (s *SetupBackend) ReloadRisk(string) error                { return errNotRunning }
func (s *SetupBackend) Demote(bool) error                      { return errNotRunning }
func (s *SetupBackend) Promote() error                         { return errNotRunning }
func (s *SetupBackend) ReloadPasswords(string) error           { return nil } // used at the next start
func (s *SetupBackend) LogonStatus() map[string]console.LinkLive {
	return map[string]console.LinkLive{}
}
func (s *SetupBackend) OpenOrders() int { return 0 }

// HA implements console.Backend.
func (s *SetupBackend) HA() console.HAStatus {
	return console.HAStatus{Node: s.cfg.NodeID, Mode: s.cfg.HA.Mode, Role: "setup"}
}

// Exchanges implements console.Backend: the configured accounts, none up.
func (s *SetupBackend) Exchanges() []console.ExchangeStatus {
	env := "live"
	if s.cfg.OKX.Demo {
		env = "demo"
	}
	var out []console.ExchangeStatus
	for _, a := range s.cfg.Accounts {
		e := console.ExchangeStatus{Name: a.Name, Exchange: "OKX", Environment: env, Domain: s.cfg.OKX.Domain, VaultRef: a.VaultRef,
			VaultName: s.cfg.Secrets.Prefix + a.VaultRef, OrderLinks: a.OrderLinks, MaxOrdersPer2s: a.MaxOrdersPer2s,
			CancelAllAfterS: a.CancelAllAfterS, Enabled: a.Enabled, FreeMarginFloor: a.FreeMarginFloor, Symbols: []string{}}
		for _, in := range s.cfg.Instruments {
			if in.Account == a.Name {
				e.Symbols = append(e.Symbols, in.HubSymbol)
			}
		}
		if strings.Contains(s.err.Error(), "account "+a.Name+":") || strings.Contains(s.err.Error(), "account "+a.Name+" ") {
			e.Problem = s.err.Error()
			e.Hint = Hint(s.err)
		}
		out = append(out, e)
	}
	return out
}

// TestAccount implements console.Backend.
func (s *SetupBackend) TestAccount(ctx context.Context, vaultRef string) console.TestReport {
	return testAccount(ctx, s.sec, s.ep.WSPrivate, s.rest, s.clock, vaultRef)
}

// Symbols implements console.Backend: the configured map, without OKX's
// rules (not loaded in setup mode).
func (s *SetupBackend) Symbols() []console.SymbolStatus {
	out := []console.SymbolStatus{}
	for _, in := range s.cfg.Instruments {
		out = append(out, console.SymbolStatus{Config: in})
	}
	return out
}

// FillHistory implements console.Backend (not trading: nothing to show).
func (s *SetupBackend) FillHistory(context.Context, console.FillQuery) (console.FillHistory, error) {
	return console.FillHistory{Rows: []console.FillRow{}, Source: "memory"}, nil
}

// OrderHistory implements console.Backend (not trading: nothing to show).
func (s *SetupBackend) OrderHistory(context.Context, console.OrderQuery) (console.OrderHistory, error) {
	return console.OrderHistory{Source: "memory"}, nil
}
