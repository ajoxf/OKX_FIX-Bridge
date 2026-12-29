package bridge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/console"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// ConsoleBackend gives the operations console access to a running bridge.
type ConsoleBackend struct{ B *Bridge }

var _ console.Backend = ConsoleBackend{}

// Monitor returns everything the Monitor tab shows.
func (c ConsoleBackend) Monitor() any {
	b := c.B
	return map[string]any{
		"time":          time.Now().UTC(),
		"ha":            c.HA(),
		"sessions":      b.Sessions(),
		"feeds":         b.FeedStatus(),
		"quotes":        b.MarketData.Quotes(),
		"marketdata":    b.MarketData.Stats(),
		"orders":        b.Orders.Stats(),
		"order_links":   b.OrderLinksReady(),
		"open_orders":   nonNilOpen(b.Orders.OpenOrders()),
		"order_timings": b.Orders.Timings(),
		"throttle_ms":   b.cfg.MarketData.Throttle.Duration.Milliseconds(),
		"positions":     b.Positions(),
		"accounts":      b.AccountSnapshots(),
		"kill_switches": nonNilKills(b.Orders.KillSwitches()),
		"clock": map[string]any{
			"offset_ms": b.Clock.Offset().Milliseconds(), "last_sync": b.Clock.LastSync().UTC(),
		},
	}
}

func nonNilOpen(o []orders.OpenOrder) []orders.OpenOrder {
	if o == nil {
		return []orders.OpenOrder{}
	}
	sort.Slice(o, func(i, j int) bool { return o[i].Sent.After(o[j].Sent) })
	return o
}

func nonNilKills(k []orders.KillSwitch) []orders.KillSwitch {
	if k == nil {
		return []orders.KillSwitch{}
	}
	return k
}

// KillSwitches lists the switches that are on.
func (c ConsoleBackend) KillSwitches() []orders.KillSwitch {
	return nonNilKills(c.B.Orders.KillSwitches())
}

// SetKill turns a kill switch on or off.
func (c ConsoleBackend) SetKill(k orders.KillSwitch) (int, error) {
	if !c.B.Active() {
		return 0, errors.New("this node is the standby; use the console of the active node")
	}
	return c.B.Orders.SetKillSwitch(k)
}

// CancelAll cancels every working order.
func (c ConsoleBackend) CancelAll(reason string) int { return c.B.Orders.CancelAll(reason) }

// ReloadRisk re-reads the config file and the console's limits.
func (c ConsoleBackend) ReloadRisk(by string) error { return c.B.ReloadRisk(by) }

// OpenOrders implements console.Backend.
func (c ConsoleBackend) OpenOrders() int { return int(c.B.Orders.Stats().Open) }

// ReloadPasswords implements console.Backend.
func (c ConsoleBackend) ReloadPasswords(by string) error { return c.B.ReloadPasswords(by) }

// LogonStatus implements console.Backend.
func (c ConsoleBackend) LogonStatus() map[string]console.LinkLive {
	out := map[string]console.LinkLive{}
	for _, s := range c.B.Sessions() {
		target := s.SessionID
		if i := strings.LastIndex(target, "->"); i >= 0 {
			target = target[i+2:]
		}
		out[target] = console.LinkLive{LoggedOn: s.LoggedOn, LogonRejects: s.LogonRejects}
	}
	return out
}

// HA returns the node's role.
func (c ConsoleBackend) HA() console.HAStatus {
	b := c.B
	return console.HAStatus{Node: b.cfg.NodeID, Mode: b.HA.Mode(), Role: string(b.HA.Role()), Since: b.HA.Since().UTC(),
		Ready: b.Ready(), Fenced: b.Orders.Fenced()}
}

// Demote steps this node down (refused while orders work unless forced).
func (c ConsoleBackend) Demote(force bool) error {
	if n := c.B.Orders.Stats().Open; n > 0 && !force {
		return fmt.Errorf("%d orders are working at OKX; cancel them first or force the switch", n)
	}
	c.B.HA.Set(ha.Standby)
	return nil
}

// Promote makes this node active (static mode only).
func (c ConsoleBackend) Promote() error {
	if c.B.HA.Mode() == "lease" {
		return errors.New("promotion is automatic in lease mode: demote the active node instead")
	}
	c.B.HA.Set(ha.Active)
	return nil
}

// Exchanges lists the OKX accounts this node runs.
func (c ConsoleBackend) Exchanges() []console.ExchangeStatus {
	b := c.B
	env := "live"
	if b.cfg.OKX.Demo {
		env = "demo"
	}
	links := b.OrderLinksReady()
	snaps := b.AccountSnapshots()
	killed := map[string]bool{}
	for _, k := range b.Orders.KillSwitches() {
		if k.Scope == "account" {
			killed[k.Value] = true
		}
	}
	syms := map[string][]string{}
	for _, in := range b.cfg.Instruments {
		syms[in.Account] = append(syms[in.Account], in.HubSymbol)
	}
	for _, r := range b.cfg.Routes {
		what := "route"
		if r.Symbol != "" {
			what = r.Symbol
		}
		if r.OnBehalfOf != "" {
			what += " for " + r.OnBehalfOf
		}
		syms[r.Account] = append(syms[r.Account], what)
	}
	var out []console.ExchangeStatus
	for _, a := range b.cfg.Accounts {
		e := console.ExchangeStatus{Name: a.Name, Exchange: "OKX", Environment: env, Domain: b.cfg.OKX.Domain, VaultRef: a.VaultRef, VaultName: b.cfg.Secrets.Prefix + a.VaultRef,
			OrderLinks: a.OrderLinks, LinksUp: links[a.Name][0], MaxOrdersPer2s: a.MaxOrdersPer2s, CancelAllAfterS: a.CancelAllAfterS,
			Enabled: a.Enabled, Disabled: killed[a.Name], FreeMarginFloor: a.FreeMarginFloor, Symbols: syms[a.Name]}
		if e.Symbols == nil {
			e.Symbols = []string{}
		}
		if s, ok := snaps[a.Name]; ok {
			fm := s.FreeMargin
			at := s.Time.UTC()
			e.FreeMargin, e.AccountAsOf = &fm, &at
		}
		out = append(out, e)
	}
	return out
}

// TestAccount checks an OKX key: vault entry, private WebSocket login, key
// permissions and IP binding, position mode, clock offset and balance.
func (c ConsoleBackend) TestAccount(ctx context.Context, vaultRef string) console.TestReport {
	return testAccount(ctx, c.B.sec, c.B.ep.WSPrivate, c.B.rest, c.B.Clock, vaultRef)
}

// testAccount runs the Exchanges page's connection test (also in setup mode).
func testAccount(ctx context.Context, sec secrets.Store, wsPrivate string, rest *okx.RESTClient, clock *okx.Clock, vaultRef string) console.TestReport {
	rep := console.TestReport{VaultRef: vaultRef, OK: true}
	add := func(name string, ok bool, detail string) {
		rep.Checks = append(rep.Checks, console.TestCheck{Name: name, OK: ok, Detail: detail})
		if !ok {
			rep.OK = false
		}
	}
	if sec == nil {
		add("vault entry found", false, "no secrets store")
		return rep
	}
	if r, ok := sec.(secrets.Refresher); ok {
		r.Forget(vaultRef) // the key may just have been changed in the vault
	}
	sc, err := sec.OKX(vaultRef)
	if err != nil {
		add("vault entry found", false, withHint(err))
		return rep
	}
	add("vault entry found", true, "key, secret and passphrase present")
	cr := okx.Credentials{APIKey: sc.APIKey, SecretKey: sc.SecretKey, Passphrase: sc.Passphrase}

	if err := okx.TestLogin(ctx, wsPrivate, cr, clock.Now(), nil); err != nil {
		add("private WebSocket login", false, withHint(err))
	} else {
		add("private WebSocket login", true, "logged in")
	}
	info, err := rest.AccountInfo(ctx, cr)
	if err != nil {
		add("read account settings", false, withHint(err))
	} else {
		add("trade permission on", info.Can("trade"), "key permissions: "+info.Perm)
		add("withdraw permission off", !info.Can("withdraw"), "key permissions: "+info.Perm)
		bound := strings.TrimSpace(info.IP) != ""
		detail := "bound to " + info.IP
		if !bound {
			detail = "the key is not bound to IP addresses: bind it to the servers' Elastic IPs"
		}
		add("key bound to IP addresses", bound, detail)
		add("position mode net", info.PosMode == okx.PosModeNet, "position mode: "+info.PosMode)
	}
	off := clock.Offset()
	okClock := off < 5*time.Second && off > -5*time.Second
	add("clock offset to OKX", okClock, fmt.Sprintf("%d ms (last sync %s)", off.Milliseconds(), clock.LastSync().UTC().Format(time.RFC3339)))
	bal, err := rest.Balance(ctx, cr)
	if err != nil {
		add("free balance", false, err.Error())
	} else {
		fm := freeMargin(bal)
		add("free balance", fm.IsPositive(), "free margin (USD): "+fm.StringFixed(2))
	}
	return rep
}

// withHint is the error plus what to do, when there is a hint for it.
func withHint(err error) string {
	if h := Hint(err); h != "" {
		return err.Error() + ". " + h
	}
	return err.Error()
}

// freeMargin is adjEq - imr, or totalEq in simple mode (as the poller).
func freeMargin(bal okx.Balance) decimal.Decimal {
	if bal.AdjEq != "" {
		adj, _ := decimal.NewFromString(bal.AdjEq)
		imr, _ := decimal.NewFromString(orZero(bal.Imr))
		return adj.Sub(imr)
	}
	v, _ := decimal.NewFromString(orZero(bal.TotalEq))
	return v
}

// Symbols implements console.Backend.
func (c ConsoleBackend) Symbols() []console.SymbolStatus {
	var out []console.SymbolStatus
	for _, e := range c.B.Instruments.All() {
		o := console.OKXInstrumentOf(e.Spec)
		out = append(out, console.SymbolStatus{Config: e.Config, OKX: &o})
	}
	if out == nil {
		out = []console.SymbolStatus{}
	}
	return out
}

// LookupInstrument implements console.Backend.
func (c ConsoleBackend) LookupInstrument(ctx context.Context, instID string) (console.OKXInstrument, error) {
	sp, err := c.B.Instruments.Lookup(ctx, instID)
	if err != nil {
		return console.OKXInstrument{}, err
	}
	return console.OKXInstrumentOf(sp), nil
}
