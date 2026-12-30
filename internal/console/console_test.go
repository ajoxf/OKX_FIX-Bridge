package console

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
)

const examplePath = "../../configs/bridge.example.json"

func TestMain(m *testing.M) {
	bcryptCost = 4 // bcrypt.MinCost: keeps the tests fast
	os.Exit(m.Run())
}

type fakeBackend struct {
	mu      sync.Mutex
	kills   []orders.KillSwitch
	reloads []string
	st      Store
	start   StartSettings
	applied *config.Config
	demoted bool
	// counterparties
	cpApplied      []string
	cpErr          error
	open           int
	cfgPath        string // "" = examplePath
	fillRows       []FillRow
	lastFillQuery  FillQuery
	orderRows      []orders.OrderRow
	lastOrderQuery OrderQuery
}

func (b *fakeBackend) path() string {
	if b.cfgPath != "" {
		return b.cfgPath
	}
	return examplePath
}

func (b *fakeBackend) Monitor() any { return map[string]string{"status": "fine"} }
func (b *fakeBackend) Quotes() any  { return map[string]any{"quotes": []any{}} }
func (b *fakeBackend) KillSwitches() []orders.KillSwitch {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]orders.KillSwitch(nil), b.kills...)
}
func (b *fakeBackend) SetKill(k orders.KillSwitch) (int, error) {
	if k.Scope == "account" && k.Value != "OKX-UAT" {
		return 0, fmt.Errorf("no OKX account %q", k.Value)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.kills = append(b.kills, k)
	return 2, nil
}
func (b *fakeBackend) CancelAll(string) int { return 3 }
func (b *fakeBackend) OrderHistory(_ context.Context, q OrderQuery) (OrderHistory, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastOrderQuery = q
	return OrderHistory{Rows: b.orderRows, Source: "database"}, nil
}
func (b *fakeBackend) FillHistory(_ context.Context, q FillQuery) (FillHistory, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastFillQuery = q
	return FillHistory{Rows: b.fillRows, Source: "database"}, nil
}
func (b *fakeBackend) Symbols() []SymbolStatus {
	cfg, _ := config.Load(b.path())
	out := []SymbolStatus{}
	have := map[string]bool{}
	for _, in := range cfg.Instruments {
		o := OKXInstrumentOf(fakeSpec(in.InstID))
		out = append(out, SymbolStatus{Config: in, OKX: &o})
		have[in.InstID] = true
	}
	if cfg.OKXMarkets.Enabled {
		for _, id := range []string{"SOL-USDT", "BTC-USDT-SWAP", "XAU-USDT-SWAP", "BTC-USDT-250627"} {
			if !have[id] {
				sp := fakeSpec(id)
				o := OKXInstrumentOf(sp)
				out = append(out, SymbolStatus{Config: instruments.MarketConfig(sp, cfg.OKXMarkets), OKX: &o})
			}
		}
	}
	return out
}

func fakeSpec(id string) okx.InstrumentSpec {
	sp := okx.InstrumentSpec{InstID: id, InstType: instruments.TypeOf(id), State: "live", TickSz: decimal.RequireFromString("0.1"),
		LotSz: decimal.RequireFromString("0.0001"), MinSz: decimal.RequireFromString("0.0001")}
	if sp.InstType != "SPOT" {
		sp.LotSz, sp.MinSz, sp.CtVal, sp.CtValCcy = decimal.RequireFromString("1"), decimal.RequireFromString("1"), decimal.RequireFromString("0.01"), "BTC"
	}
	return sp
}
func (b *fakeBackend) ReloadRisk(by string) error {
	cfg, err := config.Load(b.path())
	if err != nil {
		return err
	}
	if err := ApplyConsoleSettings(b.st, b.start, cfg, nil); err != nil {
		return err
	}
	b.mu.Lock()
	b.reloads = append(b.reloads, by)
	b.applied = cfg
	b.mu.Unlock()
	return nil
}
func (b *fakeBackend) Exchanges() []ExchangeStatus {
	return []ExchangeStatus{{Name: "OKX-UAT", VaultRef: "okx/uat-demo", OrderLinks: 2, Enabled: true}}
}
func (b *fakeBackend) TestAccount(_ context.Context, ref string) TestReport {
	return TestReport{VaultRef: ref, OK: ref == "okx/good", Checks: []TestCheck{{Name: "vault entry found", OK: ref == "okx/good"}}}
}
func (b *fakeBackend) HA() HAStatus { return HAStatus{Node: "n1", Mode: "static", Role: "active"} }
func (b *fakeBackend) Demote(force bool) error {
	if !force {
		return fmt.Errorf("2 orders working")
	}
	b.demoted = true
	return nil
}
func (b *fakeBackend) Promote() error { return nil }
func (b *fakeBackend) ReloadPasswords(by string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cpApplied = append(b.cpApplied, by)
	return b.cpErr
}
func (b *fakeBackend) OpenOrders() int { b.mu.Lock(); defer b.mu.Unlock(); return b.open }
func (b *fakeBackend) LogonStatus() map[string]LinkLive {
	return map[string]LinkLive{"FXCUBIC_Q": {LoggedOn: true}}
}

type env struct {
	t     *testing.T
	st    *MemStore
	be    *fakeBackend
	con   *Console
	srv   *httptest.Server
	clock *time.Time
	mu    sync.Mutex
}

func newEnv(t *testing.T, nets ...string) *env {
	t.Helper()
	return newEnvOpts(t, nil, nets...)
}

func newEnvOpts(t *testing.T, opt func(*Options), nets ...string) *env {
	t.Helper()
	clock := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	e := &env{t: t, st: NewMemStore(), clock: &clock}
	e.be = &fakeBackend{st: e.st}
	seal, _ := NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	var allowed []*net.IPNet
	for _, n := range nets {
		_, ipn, _ := net.ParseCIDR(n)
		allowed = append(allowed, ipn)
	}
	ml := msglog.New(100)
	ml.RecordFIX("in", "FIX.4.4:A->B", "8=FIX.4.4\x0135=D\x0111=CL1\x01")
	o := Options{Store: e.st, Sealer: seal, Backend: e.be, MsgLog: ml, Node: "n1", ConfigPath: examplePath, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		AllowedNets: allowed, Now: e.now}
	if opt != nil {
		opt(&o)
	}
	con, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	e.con = con
	e.srv = httptest.NewServer(con.Handler())
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return *e.clock
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	*e.clock = e.clock.Add(d)
	e.mu.Unlock()
}

type client struct {
	e    *env
	http *http.Client
	csrf string
}

func (e *env) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, http: &http.Client{Jar: jar}}
}

func (c *client) do(method, path string, body any) (int, map[string]any) {
	c.e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.e.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		out["_raw"] = string(raw)
	}
	if t, ok := out["csrf"].(string); ok && t != "" {
		c.csrf = t
	}
	return resp.StatusCode, out
}

func (e *env) code(secret string) string {
	key, _ := decodeTOTPSecret(secret)
	return totpCode(key, e.now().Unix()/30)
}

// onboard creates a user and takes it through first login; it returns a
// logged-in client and the authenticator secret.
func (e *env) onboard(name, role string) (*client, string) {
	e.t.Helper()
	_, temp, err := CreateUser(context.Background(), e.st, name, role, "test", e.now())
	if err != nil {
		e.t.Fatal(err)
	}
	c := e.client()
	st, out := c.do("POST", "/api/login", map[string]string{"username": name, "password": temp})
	if st != 200 || out["setup_only"] != true {
		e.t.Fatalf("first login: %d %v", st, out)
	}
	if st, _ := c.do("GET", "/api/monitor", nil); st != 403 {
		e.t.Fatalf("setup session reached monitor: %d", st)
	}
	pw := "a long new password " + name
	if st, out := c.do("POST", "/api/setup/password", map[string]string{"current": temp, "new": pw}); st != 200 || out["setup_only"] != true {
		e.t.Fatalf("password: %d %v", st, out)
	}
	st, out = c.do("POST", "/api/setup/totp/begin", map[string]string{})
	secret, _ := out["secret"].(string)
	if st != 200 || secret == "" || !strings.HasPrefix(out["uri"].(string), "otpauth://totp/") {
		e.t.Fatalf("totp begin: %d %v", st, out)
	}
	if st, _ := c.do("POST", "/api/setup/totp/confirm", map[string]string{"secret": secret, "code": "000000"}); st != 400 {
		e.t.Fatalf("wrong code accepted: %d", st)
	}
	st, out = c.do("POST", "/api/setup/totp/confirm", map[string]string{"secret": secret, "code": e.code(secret)})
	if st != 200 || out["setup_only"] != false {
		e.t.Fatalf("totp confirm: %d %v", st, out)
	}
	e.advance(31 * time.Second) // next code
	return c, secret
}

func (e *env) login(name, secret string) *client {
	e.t.Helper()
	c := e.client()
	if st, out := c.do("POST", "/api/login", map[string]string{"username": name, "password": "a long new password " + name, "code": e.code(secret)}); st != 200 {
		e.t.Fatalf("login %s: %d %v", name, st, out)
	}
	e.advance(31 * time.Second)
	return c
}

func (e *env) audits(action string) []AuditEntry {
	all, _ := e.st.Audit(context.Background(), 0, 1000)
	var out []AuditEntry
	for _, a := range all {
		if a.Action == action {
			out = append(out, a)
		}
	}
	return out
}

func TestFirstLoginSetupAndLogin(t *testing.T) {
	e := newEnv(t)
	admin, secret := e.onboard("alice", RoleAdmin)
	if st, out := admin.do("GET", "/api/quotes", nil); st != 200 || out["quotes"] == nil {
		t.Fatalf("quotes: %d %v", st, out)
	}
	if st, out := admin.do("GET", "/api/monitor", nil); st != 200 || out["status"] != "fine" {
		t.Fatalf("monitor: %d %v", st, out)
	}
	// Second login needs the code; a replayed code is refused.
	c := e.client()
	code := e.code(secret)
	if st, _ := c.do("POST", "/api/login", map[string]string{"username": "alice", "password": "a long new password alice", "code": code}); st != 200 {
		t.Fatalf("login: %d", st)
	}
	if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "alice", "password": "a long new password alice", "code": code}); st != 401 {
		t.Fatalf("replayed code accepted: %d", st)
	}
	if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "alice", "password": "a long new password alice"}); st != 401 {
		t.Fatalf("login without code accepted: %d", st)
	}
	// Logout ends the session.
	if st, _ := c.do("POST", "/api/logout", map[string]string{}); st != 200 {
		t.Fatal("logout")
	}
	if st, _ := c.do("GET", "/api/monitor", nil); st != 401 {
		t.Fatalf("after logout: %d", st)
	}
	if len(e.audits("login")) < 3 || len(e.audits("authenticator.enrol")) != 1 {
		t.Fatalf("audit: %+v", e.audits("login"))
	}
}

func TestLockoutAndUnknownUser(t *testing.T) {
	e := newEnv(t)
	_, secret := e.onboard("bob", RoleViewer)
	for i := 0; i < 5; i++ {
		if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "bob", "password": "wrong password!!"}); st != 401 {
			t.Fatalf("attempt %d: %d", i, st)
		}
	}
	// Locked: even the right password and code fail.
	if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "bob", "password": "a long new password bob", "code": e.code(secret)}); st != 401 {
		t.Fatalf("locked account logged in: %d", st)
	}
	e.advance(16 * time.Minute)
	e.login("bob", secret)
	if st, out := e.client().do("POST", "/api/login", map[string]string{"username": "nobody", "password": "whatever123456"}); st != 401 || !strings.Contains(out["error"].(string), "invalid username, password or code") {
		t.Fatalf("unknown user: %d %v", st, out)
	}
}

func TestIPRateLimit(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < loginsPerWindow; i++ {
		e.client().do("POST", "/api/login", map[string]string{"username": "x", "password": "y"})
	}
	if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "x", "password": "y"}); st != 429 {
		t.Fatalf("no rate limit: %d", st)
	}
}

func TestCSRFAndRoles(t *testing.T) {
	e := newEnv(t)
	_, vs := e.onboard("vic", RoleViewer)
	_, ds := e.onboard("dan", RoleDealer)
	viewer, dealer := e.login("vic", vs), e.login("dan", ds)

	// Viewer: read only.
	if st, _ := viewer.do("GET", "/api/messages?q=CL1", nil); st != 200 {
		t.Fatalf("viewer messages: %d", st)
	}
	if st, _ := viewer.do("POST", "/api/kill", map[string]any{"scope": "symbol", "value": "BTCUSD", "on": true, "reason": "x"}); st != 403 {
		t.Fatalf("viewer kill: %d", st)
	}
	if st, _ := viewer.do("GET", "/api/audit", nil); st != 403 {
		t.Fatalf("viewer audit: %d", st)
	}
	// Missing CSRF token: refused.
	tok := dealer.csrf
	dealer.csrf = ""
	if st, _ := dealer.do("POST", "/api/kill", map[string]any{"scope": "symbol", "value": "BTCUSD", "on": true, "reason": "x"}); st != 403 {
		t.Fatalf("no csrf: %d", st)
	}
	dealer.csrf = tok
	// Dealer: symbol kill yes, global no, needs a reason.
	if st, _ := dealer.do("POST", "/api/kill", map[string]any{"scope": "symbol", "value": "BTCUSD", "on": true}); st != 400 {
		t.Fatalf("kill without reason: %d", st)
	}
	if st, out := dealer.do("POST", "/api/kill", map[string]any{"scope": "symbol", "value": "BTCUSD", "on": true, "reason": "bad prints"}); st != 200 || out["cancels_sent"] != float64(2) {
		t.Fatalf("dealer kill: %d %v", st, out)
	}
	if st, _ := dealer.do("POST", "/api/kill", map[string]any{"scope": "global", "on": true, "reason": "x"}); st != 403 {
		t.Fatalf("dealer global: %d", st)
	}
	// Dealer may disable an account but not enable it again.
	if st, _ := dealer.do("POST", "/api/kill", map[string]any{"scope": "account", "value": "OKX-UAT", "on": true, "reason": "maintenance"}); st != 200 {
		t.Fatalf("dealer disable account: %d", st)
	}
	if st, _ := dealer.do("POST", "/api/kill", map[string]any{"scope": "account", "value": "OKX-UAT", "on": false}); st != 403 {
		t.Fatalf("dealer enable account: %d", st)
	}
	if st, _ := dealer.do("POST", "/api/risk/changes", map[string]any{"limits": RiskView{}, "reason": "x"}); st != 403 {
		t.Fatalf("dealer risk request: %d", st)
	}
	if k := e.be.KillSwitches(); len(k) != 2 || k[0].By != "dan (console)" {
		t.Fatalf("kills: %+v", k)
	}
	if len(e.audits("denied")) < 3 || len(e.audits("kill.on")) != 2 {
		t.Fatalf("audit denied=%d kill=%d", len(e.audits("denied")), len(e.audits("kill.on")))
	}
}

func TestRiskChangeAppliedAtOnce(t *testing.T) {
	e := newEnv(t)
	_, rs := e.onboard("rita", RoleRisk)
	_, as := e.onboard("ann", RoleAdmin)
	risk, admin := e.login("rita", rs), e.login("ann", as)

	st, cur := risk.do("GET", "/api/risk", nil)
	if st != 200 {
		t.Fatalf("risk get: %d %v", st, cur)
	}
	var view RiskView
	b, _ := json.Marshal(cur["limits"])
	_ = json.Unmarshal(b, &view)
	view.Defaults.MaxOrderNotional = decimal.RequireFromString("12345")
	il := view.Instruments["BTCUSD"]
	il.MaxOrderQty = decimal.RequireFromString("2.5")
	view.Instruments["BTCUSD"] = il
	view.Clients["NEWCLIENT"] = config.ClientLimits{OrdersPerSecond: 7}

	// Only an admin changes limits now that there is no approval step.
	if st, _ := risk.do("POST", "/api/risk/changes", map[string]any{"limits": view, "reason": "x", "base_version": 0}); st != 403 {
		t.Fatalf("risk role changed limits: %d", st)
	}
	if st, _ := admin.do("POST", "/api/risk/changes", map[string]any{"limits": view, "reason": ""}); st != 400 {
		t.Fatalf("no reason accepted: %d", st)
	}
	st, out := admin.do("POST", "/api/risk/changes", map[string]any{"limits": view, "reason": "client onboarding", "base_version": 0})
	if st != 200 || out["status"] != "applied" {
		t.Fatalf("change: %d %v", st, out)
	}
	if len(e.be.reloads) != 1 || e.be.applied.Risk.Defaults.MaxOrderNotional.String() != "12345" ||
		e.be.applied.Risk.Clients["NEWCLIENT"].OrdersPerSecond != 7 {
		t.Fatalf("not applied: %v %+v", e.be.reloads, e.be.applied.Risk)
	}
	for _, in := range e.be.applied.Instruments {
		if in.HubSymbol == "BTCUSD" && !in.MaxOrderQty.Equal(decimal.RequireFromString("2.5")) {
			t.Fatalf("instrument limit: %s", in.MaxOrderQty)
		}
	}
	// Approving an applied change is refused; a change on an old version fails.
	if st, _ := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", int64(out["id"].(float64))), map[string]string{}); st != 409 {
		t.Fatalf("approve applied change: %d", st)
	}
	if st, out := admin.do("POST", "/api/risk/changes", map[string]any{"limits": view, "reason": "stale", "base_version": 0}); st != 422 ||
		!strings.Contains(out["error"].(string), "changed by another user") {
		t.Fatalf("stale change: %d %v", st, out)
	}
	if _, pend := admin.do("GET", "/api/changes?status=pending", nil); strings.TrimSpace(fmt.Sprint(pend["_raw"])) != "[]" {
		t.Fatalf("pending left: %v", pend)
	}
	ap := e.audits("change.apply")
	if len(ap) != 2 || !strings.Contains(string(ap[0].Details), "stale") {
		t.Fatalf("apply audit: %+v", ap)
	}
}

// A change requested before changes were applied at once can still be
// approved.
func TestOldPendingChangeApproval(t *testing.T) {
	e := newEnv(t)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	_, cur := admin.do("GET", "/api/risk", nil)
	b, _ := json.Marshal(cur["limits"])
	ch, err := e.st.CreateChange(context.Background(), Change{Kind: "risk", Target: "limits", Payload: b,
		Status: ChangePending, RequestedBy: "ann", RequestedAt: time.Now().UTC(), Reason: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if st, out := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", ch.ID), map[string]string{}); st != 200 || out["status"] != "applied" {
		t.Fatalf("approve: %d %v", st, out)
	}
}

func TestAccountChangeAndTest(t *testing.T) {
	e := newEnv(t)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	st, rep := admin.do("POST", "/api/exchanges/test", map[string]string{"vault_ref": "okx/good"})
	if st != 200 || rep["ok"] != true {
		t.Fatalf("test: %d %v", st, rep)
	}
	acct := config.Account{Name: "OKX-SUB2", VaultRef: "okx/sub-02", OrderLinks: 2, MaxOrdersPer2s: 100, CancelAllAfterS: 15, Enabled: true}
	st, out := admin.do("POST", "/api/exchanges/changes", map[string]any{"action": "add", "account": acct, "reason": "second sub-account"})
	if st != 200 || out["status"] != "applied" || !strings.Contains(out["result"].(string), "restart") {
		t.Fatalf("add: %d %v", st, out)
	}
	st, ex := admin.do("GET", "/api/exchanges", nil)
	w := ex["waiting_restart"].([]any)
	if st != 200 || len(w) != 1 || w[0].(map[string]any)["enabled"] != false {
		t.Fatalf("waiting: %v", ex)
	}
	// A node starting with the overlay runs the account (disabled).
	start, _ := LoadStart(context.Background(), e.st)
	cfg, _ := config.Load(examplePath)
	if err := ApplyConsoleSettings(e.st, start, cfg, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(cfg.Accounts); n != 2 || cfg.Accounts[1].Name != "OKX-SUB2" || cfg.Accounts[1].Enabled {
		t.Fatalf("accounts: %+v", cfg.Accounts)
	}
	// Enabling needs a passing connection test.
	acct.Enabled = true
	if st, out := admin.do("POST", "/api/exchanges/changes", map[string]any{"action": "edit", "account": acct, "reason": "go live", "base_version": 1}); st != 422 ||
		!strings.Contains(out["error"].(string), "vault entry found") {
		t.Fatalf("enable without a working key: %d %v", st, out)
	}
	acct.VaultRef = "okx/good"
	if st, out := admin.do("POST", "/api/exchanges/changes", map[string]any{"action": "edit", "account": acct, "reason": "go live", "base_version": 1}); st != 200 {
		t.Fatalf("enable: %d %v", st, out)
	}
	if st, _ := admin.do("POST", "/api/exchanges/changes", map[string]any{"action": "add", "account": config.Account{Name: "OKX-UAT", VaultRef: "x", OrderLinks: 1}, "reason": "dup"}); st != 409 {
		t.Fatalf("duplicate add: %d", st)
	}
}

func TestUsersAdmin(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.onboard("ann", RoleAdmin)
	st, out := admin.do("POST", "/api/users", map[string]string{"username": "Carl", "role": "dealer"})
	if st != 200 || out["temporary_password"] == "" {
		t.Fatalf("create: %d %v", st, out)
	}
	u, _ := e.st.UserByName(context.Background(), "carl")
	// Last admin cannot be demoted or disabled.
	me, _ := e.st.UserByName(context.Background(), "ann")
	if st, _ := admin.do("POST", fmt.Sprintf("/api/users/%d", me.ID), map[string]any{"role": "viewer"}); st != 409 {
		t.Fatalf("last admin demoted: %d", st)
	}
	if st, _ := admin.do("POST", fmt.Sprintf("/api/users/%d", u.ID), map[string]any{"disabled": true}); st != 200 {
		t.Fatalf("disable: %d", st)
	}
	if st, _ := e.client().do("POST", "/api/login", map[string]string{"username": "carl", "password": out["temporary_password"].(string)}); st != 401 {
		t.Fatalf("disabled user logged in: %d", st)
	}
	st, out = admin.do("POST", fmt.Sprintf("/api/users/%d/reset-password", u.ID), map[string]string{})
	if st != 200 || out["temporary_password"] == "" {
		t.Fatalf("reset: %d", st)
	}
	st, list := admin.do("GET", "/api/users", nil)
	if st != 200 || !strings.Contains(fmt.Sprint(list), "") {
		t.Fatalf("list: %d", st)
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), "$2a$") || strings.Contains(string(raw), "v1:") {
		t.Fatal("password hash or sealed secret in the users list")
	}
}

func TestSessionIdleTimeoutAndAllowList(t *testing.T) {
	e := newEnv(t)
	c, _ := e.onboard("ann", RoleAdmin)
	e.advance(31 * time.Minute)
	if st, _ := c.do("GET", "/api/monitor", nil); st != 401 {
		t.Fatalf("idle session alive: %d", st)
	}
	blocked := newEnv(t, "10.0.0.0/8")
	if st, _ := blocked.client().do("GET", "/api/me", nil); st != 403 {
		t.Fatalf("allow-list: %d", st)
	}
}

func TestStaticAndHeaders(t *testing.T) {
	e := newEnv(t)
	resp, err := http.Get(e.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") ||
		resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
}
