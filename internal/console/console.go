package console

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

//go:embed web
var webFS embed.FS

// Backend is what the console needs from the running bridge.
type Backend interface {
	// Monitor returns the live status shown on the Monitor tab.
	Monitor() any
	// Quotes is the price table alone, polled often by the Monitor.
	Quotes() any
	KillSwitches() []orders.KillSwitch
	SetKill(k orders.KillSwitch) (int, error)
	CancelAll(reason string) int
	// ReloadRisk re-reads the config file plus the console's overlay.
	ReloadRisk(by string) error
	Exchanges() []ExchangeStatus
	// TestAccount checks an OKX key held under vaultRef.
	TestAccount(ctx context.Context, vaultRef string) TestReport
	HA() HAStatus
	Demote(force bool) error
	Promote() error
	// ReloadPasswords re-reads the FIX session passwords from the secret
	// store and uses them at each session's next Logon.
	ReloadPasswords(by string) error
	// LogonStatus is each FIX session's state, by TargetCompID.
	LogonStatus() map[string]LinkLive
	// OpenOrders is the number of orders working at OKX.
	OpenOrders() int
	// Symbols is every market this node offers over FIX, with OKX's rules.
	Symbols() []SymbolStatus
	// FillHistory returns the OKX fills of Nexus orders, newest first.
	FillHistory(ctx context.Context, q FillQuery) (FillHistory, error)
	// OrderHistory returns the counterparties' orders, newest first.
	OrderHistory(ctx context.Context, q OrderQuery) (OrderHistory, error)
}

// Setup is set when Nexus could not start trading and runs only the
// console (setup mode): Problem says why, Hint what to do.
type Setup interface {
	Problem() (problem, hint string)
}

// HAStatus is the node's high-availability state.
type HAStatus struct {
	Node   string    `json:"node"`
	Mode   string    `json:"mode"`
	Role   string    `json:"role"`
	Since  time.Time `json:"since"`
	Ready  bool      `json:"accepting_logons"`
	Fenced bool      `json:"fenced"`
}

// ExchangeStatus is one OKX account as the Exchanges tab shows it.
type ExchangeStatus struct {
	Name            string           `json:"name"`
	Exchange        string           `json:"exchange"`
	Environment     string           `json:"environment"` // live / demo
	Domain          string           `json:"domain"`
	VaultRef        string           `json:"vault_ref"`
	VaultName       string           `json:"vault_name"` // the secret's full name in the vault
	OrderLinks      int              `json:"order_links"`
	LinksUp         int              `json:"links_up"`
	MaxOrdersPer2s  int              `json:"max_orders_per_2s"`
	CancelAllAfterS int              `json:"cancel_all_after_s"`
	Enabled         bool             `json:"enabled"`
	Disabled        bool             `json:"disabled_by_switch"` // account kill switch on
	FreeMargin      *decimal.Decimal `json:"free_margin,omitempty"`
	FreeMarginFloor decimal.Decimal  `json:"free_margin_floor"`
	AccountAsOf     *time.Time       `json:"account_as_of,omitempty"`
	Symbols         []string         `json:"symbols"`
	// Problem: why this account is not trading (setup mode), Hint: what to do.
	Problem string `json:"problem,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

// TestReport is the result of an account connection test.
type TestReport struct {
	VaultRef string      `json:"vault_ref"`
	OK       bool        `json:"ok"`
	Checks   []TestCheck `json:"checks"`
}

// TestCheck is one line of a TestReport.
type TestCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Options configure a Console.
type Options struct {
	Store   Store
	Sealer  *Sealer
	Backend Backend
	MsgLog  *msglog.Log
	Log     *slog.Logger
	Node    string
	// ConfigPath is the config file the overlays apply to.
	ConfigPath string
	// Start is the console settings this node started with (accounts,
	// symbols).
	Start StartSettings
	// SecureCookies: the console is served over HTTPS.
	SecureCookies bool
	IdleTimeout   time.Duration // default 30 min
	MaxAge        time.Duration // default 12 h
	// AllowedNets, when set, is the only client networks served.
	AllowedNets []*net.IPNet
	Issuer      string // authenticator label, default "Nexus FIX Bridge"
	Now         func() time.Time
	// Env is shown on every page, the login page included, so no one
	// mistakes live for demo.
	Env EnvInfo
	// SecretWriter saves FIX session passwords made in the console (nil:
	// passwords cannot be changed here). VaultName says where, for the page.
	SecretWriter secrets.Writer
	VaultName    string
	// Setup is non-nil in setup mode (Nexus not trading; see Setup).
	Setup Setup
	// Restart stops Nexus cleanly so the container restarts it (nil: the
	// console offers no restart).
	Restart func(by string)
	// UpdateDir is the folder shared with the host-side updater (Update
	// button); "" = no Update button.
	UpdateDir string
}

// EnvInfo names the environment for the page band.
type EnvInfo struct {
	Kind  string `json:"kind"`  // production, live-test, demo
	Label string `json:"label"` // e.g. "Live test: real funds, capped"
}

// Console serves the operations console.
type Console struct {
	o Options

	mu       sync.Mutex
	attempts map[string][]time.Time // login attempts per client IP
}

// New returns a Console.
func New(o Options) (*Console, error) {
	if o.Store == nil || o.Sealer == nil || o.Backend == nil {
		return nil, errors.New("console: store, sealer and backend are required")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 30 * time.Minute
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 12 * time.Hour
	}
	if o.Issuer == "" {
		o.Issuer = "Nexus FIX Bridge"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Console{o: o, attempts: map[string][]time.Time{}}, nil
}

// LoadStartAccounts reads the accounts overlay a node starts with.
func LoadStartAccounts(ctx context.Context, st Store) (AccountsOverlay, error) {
	o, err := st.Overlay(ctx, OverlayAccounts)
	if err != nil {
		return AccountsOverlay{}, err
	}
	return decodeOverlay[AccountsOverlay](o)
}

// ConfigHook applies the console's settings to a config read from the file:
// the accounts this node started with and the current risk limits.
func (c *Console) ConfigHook(cfg *config.Config) error {
	return ApplyConsoleSettings(c.o.Store, c.o.Start, cfg, c.o.Log)
}

// ApplyConsoleSettings applies accounts and symbols (as of start) and the
// stored risk overlay to cfg and validates the result.
func ApplyConsoleSettings(st Store, start StartSettings, cfg *config.Config, log *slog.Logger) error {
	ApplyAccounts(cfg, start.Accounts)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o, err := st.Overlay(ctx, OverlayRisk)
	if err != nil {
		return fmt.Errorf("read risk settings: %w", err)
	}
	ov, err := decodeOverlay[RiskOverlay](o)
	if err != nil {
		return fmt.Errorf("risk settings: %w", err)
	}
	if skipped := ApplyRisk(cfg, ov); len(skipped) > 0 && log != nil {
		log.Warn("console risk settings for unknown entries skipped", "entries", skipped)
	}
	_, mov, err := loadMarkets(ctx, st)
	if err != nil {
		return err
	}
	ApplyMarkets(cfg, mov)
	return cfg.Validate()
}

// Run deletes expired sessions until ctx ends.
func (c *Console) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = c.o.Store.DeleteExpiredSessions(ctx, c.o.Now())
			c.mu.Lock()
			cut := c.o.Now().Add(-loginWindow)
			for ip, ts := range c.attempts {
				if len(ts) == 0 || ts[len(ts)-1].Before(cut) {
					delete(c.attempts, ip)
				}
			}
			c.mu.Unlock()
		}
	}
}

// --- request context ---

type caller struct {
	user User
	sess Session
	ip   string
}

func (c *Console) cookieName() string {
	if c.o.SecureCookies {
		return "__Host-nexus_session"
	}
	return "nexus_session"
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (c *Console) allowed(ip string) bool {
	if len(c.o.AllowedNets) == 0 {
		return true
	}
	p := net.ParseIP(ip)
	for _, n := range c.o.AllowedNets {
		if p != nil && n.Contains(p) {
			return true
		}
	}
	return false
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) { writeJSON(w, code, apiError{msg}) }

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad request body: %v", err)
	}
	return nil
}

// audit records an action in the store and the log ("double-logged").
func (c *Console) audit(r *http.Request, who *caller, user, role, action, target, outcome string, details any) {
	e := AuditEntry{At: c.o.Now().UTC(), Username: user, Role: role, Action: action, Target: target, Outcome: outcome, Node: c.o.Node}
	if who != nil {
		e.Username, e.Role, e.IP = who.user.Username, who.user.Role, who.ip
	} else if r != nil {
		e.IP = clientIP(r)
	}
	if details != nil {
		if b, err := json.Marshal(details); err == nil {
			e.Details = b
		}
	}
	c.o.Log.Warn("AUDIT console", "user", e.Username, "role", e.Role, "action", action, "target", target,
		"outcome", outcome, "ip", e.IP, "details", string(e.Details))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.o.Store.AppendAudit(ctx, e); err != nil {
		c.o.Log.Error("audit store write failed (the log line above is the record)", "err", err)
	}
}

// Handler returns the console's HTTP handler.
func (c *Console) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServer(http.FS(sub))
	mux.Handle("GET /", static)

	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"product": "Nexus FIX Bridge", "env": c.o.Env})
	})
	mux.HandleFunc("POST /api/login", c.login)
	mux.HandleFunc("POST /api/logout", c.authed("", true, c.logout))
	mux.HandleFunc("GET /api/me", c.authed("", true, c.me))
	mux.HandleFunc("POST /api/setup/password", c.authed("", true, c.setPassword))
	mux.HandleFunc("POST /api/setup/totp/begin", c.authed("", true, c.totpBegin))
	mux.HandleFunc("POST /api/setup/totp/confirm", c.authed("", true, c.totpConfirm))

	mux.HandleFunc("GET /api/monitor", c.authed(PermView, false, func(w http.ResponseWriter, _ *http.Request, _ *caller) {
		writeJSON(w, 200, c.o.Backend.Monitor())
	}))
	mux.HandleFunc("GET /api/quotes", c.authed(PermView, false, func(w http.ResponseWriter, _ *http.Request, _ *caller) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, c.o.Backend.Quotes())
	}))
	mux.HandleFunc("GET /api/messages", c.authed(PermView, false, c.messages))
	mux.HandleFunc("GET /api/audit", c.authed(PermAudit, false, c.auditList))

	mux.HandleFunc("GET /api/risk", c.authed(PermView, false, c.riskGet))
	mux.HandleFunc("POST /api/kill", c.authed(PermKill, false, c.kill))
	mux.HandleFunc("POST /api/cancel-all", c.authed(PermKill, false, c.cancelAll))
	mux.HandleFunc("POST /api/risk/changes", c.authed(PermApprove, false, c.riskRequest)) // admin: applied at once

	mux.HandleFunc("GET /api/changes", c.authed(PermView, false, c.changesList))
	mux.HandleFunc("POST /api/changes/{id}/approve", c.authed(PermApprove, false, c.approve))
	mux.HandleFunc("POST /api/changes/{id}/reject", c.authed(PermApprove, false, c.reject))

	mux.HandleFunc("GET /api/exchanges", c.authed(PermView, false, c.exchanges))
	mux.HandleFunc("POST /api/exchanges/test", c.authed(PermExchanges, false, c.exchangeTest))
	mux.HandleFunc("POST /api/exchanges/changes", c.authed(PermExchanges, false, c.exchangeRequest))
	mux.HandleFunc("GET /api/symbols", c.authed(PermView, false, c.symbols))
	mux.HandleFunc("GET /api/symbols.csv", c.authed(PermView, false, c.symbolsCSV))
	mux.HandleFunc("POST /api/symbols/trading", c.authed(PermApprove, false, c.marketRequest))
	mux.HandleFunc("POST /api/symbols/live-test", c.authed(PermApprove, false, c.liveTestRequest))
	mux.HandleFunc("GET /api/fills", c.authed(PermView, false, c.fills))
	mux.HandleFunc("GET /api/fills.csv", c.authed(PermView, false, c.fillsCSV))
	mux.HandleFunc("GET /api/orders", c.authed(PermView, false, c.ordersList))
	mux.HandleFunc("GET /api/orders.csv", c.authed(PermView, false, c.ordersCSV))

	mux.HandleFunc("GET /api/counterparties", c.authed(PermView, false, c.counterparties))
	mux.HandleFunc("GET /api/counterparties/details.pdf", c.authed(PermView, false, c.connectionPDF))
	mux.HandleFunc("POST /api/counterparties/passwords", c.authed(PermCounterparties, false, c.passwordRequest))

	mux.HandleFunc("GET /api/ha", c.authed(PermView, false, func(w http.ResponseWriter, _ *http.Request, _ *caller) {
		writeJSON(w, 200, c.o.Backend.HA())
	}))
	mux.HandleFunc("GET /api/node", c.authed(PermView, false, c.node))
	mux.HandleFunc("POST /api/node/restart", c.authed(PermHA, false, c.restart))
	mux.HandleFunc("GET /api/update", c.authed(PermView, false, c.updateGet))
	mux.HandleFunc("POST /api/update", c.authed(PermHA, false, c.updateStart))
	mux.HandleFunc("POST /api/update/check", c.authed(PermHA, false, c.updateCheck))
	mux.HandleFunc("POST /api/ha/demote", c.authed(PermHA, false, c.demote))
	mux.HandleFunc("POST /api/ha/promote", c.authed(PermHA, false, c.promote))

	mux.HandleFunc("GET /api/users", c.authed(PermUsers, false, c.usersList))
	mux.HandleFunc("POST /api/users", c.authed(PermUsers, false, c.userCreate))
	mux.HandleFunc("POST /api/users/{id}", c.authed(PermUsers, false, c.userUpdate))
	mux.HandleFunc("POST /api/users/{id}/reset-password", c.authed(PermUsers, false, c.userResetPassword))
	mux.HandleFunc("POST /api/users/{id}/reset-2fa", c.authed(PermUsers, false, c.userResetTOTP))

	return c.secure(mux)
}

// secure adds security headers and the client-network allow-list.
func (c *Console) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.allowed(clientIP(r)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if c.o.SecureCookies {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

type authedFunc func(http.ResponseWriter, *http.Request, *caller)

// authed checks the session, CSRF token (POST) and permission. setupOK
// lets a setup-only session (password change / authenticator setup) in.
func (c *Console) authed(perm string, setupOK bool, f authedFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ck, err := r.Cookie(c.cookieName())
		if err != nil || ck.Value == "" {
			fail(w, http.StatusUnauthorized, "Not signed in")
			return
		}
		h := hashToken(ck.Value)
		s, err := c.o.Store.SessionByHash(r.Context(), h)
		now := c.o.Now()
		if err != nil || !now.Before(s.ExpiresAt) || now.Sub(s.LastSeen) > c.o.IdleTimeout {
			if err == nil {
				_ = c.o.Store.DeleteSession(r.Context(), h)
			}
			fail(w, http.StatusUnauthorized, "Your session has expired. Please sign in again")
			return
		}
		u, err := c.o.Store.UserByID(r.Context(), s.UserID)
		if err != nil || u.Disabled {
			fail(w, http.StatusUnauthorized, "Your session has expired. Please sign in again")
			return
		}
		who := &caller{user: u, sess: s, ip: clientIP(r)}
		if r.Method != http.MethodGet {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(s.CSRF)) != 1 ||
				!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				c.audit(r, who, "", "", "csrf.rejected", r.URL.Path, "denied", nil)
				fail(w, http.StatusForbidden, "Your session token is missing or invalid. Reload the page")
				return
			}
		}
		if s.SetupOnly && !setupOK {
			fail(w, http.StatusForbidden, "Complete your password and authenticator setup first")
			return
		}
		if perm != "" && !Can(u.Role, perm) {
			c.audit(r, who, "", "", "denied", r.Method+" "+r.URL.Path, "denied", map[string]string{"needs": perm})
			fail(w, http.StatusForbidden, "Your role ("+u.Role+") does not permit this action")
			return
		}
		if now.Sub(s.LastSeen) > time.Minute {
			_ = c.o.Store.TouchSession(r.Context(), h, now)
		}
		f(w, r, who)
	}
}

// --- login and setup ---

const (
	loginWindow     = 5 * time.Minute
	loginsPerWindow = 20
	maxFailures     = 5
	lockFor         = 15 * time.Minute
)

const badLogin = "invalid username, password or code (after 5 failures the account is locked for 15 minutes)"

func (c *Console) ipLimited(ip string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.o.Now()
	ts := c.attempts[ip]
	keep := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < loginWindow {
			keep = append(keep, t)
		}
	}
	if len(keep) >= loginsPerWindow {
		c.attempts[ip] = keep
		return true
	}
	c.attempts[ip] = append(keep, now)
	return false
}

func (c *Console) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if c.ipLimited(ip) {
		c.audit(r, nil, "", "", "login", "", "denied", map[string]string{"why": "too many attempts from this address"})
		fail(w, http.StatusTooManyRequests, "Too many sign-in attempts. Please wait a few minutes")
		return
	}
	var in struct {
		Username, Password, Code string
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	name := strings.TrimSpace(in.Username)
	if len(name) > 64 {
		name = name[:64]
	}
	ctx := r.Context()
	now := c.o.Now()
	u, err := c.o.Store.UserByName(ctx, name)
	if err != nil {
		PasswordOK(dummyHash(), in.Password) // same time as a real check
		c.audit(r, nil, name, "", "login", name, "failed", map[string]string{"why": "unknown user"})
		fail(w, http.StatusUnauthorized, badLogin)
		return
	}
	failed := func(why string) {
		u.Failed++
		if u.Failed >= maxFailures {
			t := now.Add(lockFor)
			u.LockedUntil = &t
			u.Failed = 0
			why += "; account locked for 15 minutes"
		}
		_ = c.o.Store.UpdateUser(ctx, u)
		c.audit(r, nil, u.Username, u.Role, "login", u.Username, "failed", map[string]string{"why": why})
		fail(w, http.StatusUnauthorized, badLogin)
	}
	if u.Disabled {
		PasswordOK(dummyHash(), in.Password)
		c.audit(r, nil, u.Username, u.Role, "login", u.Username, "failed", map[string]string{"why": "user disabled"})
		fail(w, http.StatusUnauthorized, badLogin)
		return
	}
	if u.LockedUntil != nil && now.Before(*u.LockedUntil) {
		PasswordOK(dummyHash(), in.Password)
		c.audit(r, nil, u.Username, u.Role, "login", u.Username, "failed", map[string]string{"why": "account locked"})
		fail(w, http.StatusUnauthorized, badLogin)
		return
	}
	if !PasswordOK(u.PwHash, in.Password) {
		failed("wrong password")
		return
	}
	if u.Enrolled() {
		secret, err := c.o.Sealer.Open(u.TOTPSecret)
		if err != nil {
			c.o.Log.Error("cannot open authenticator secret", "user", u.Username, "err", err)
			fail(w, 500, "Authenticator data cannot be read. Ask an administrator to reset your authenticator")
			return
		}
		step, ok := VerifyTOTP(secret, in.Code, now, u.TOTPLastStep)
		if !ok {
			failed("wrong or reused authenticator code")
			return
		}
		u.TOTPLastStep = step
	}
	setup := !u.Enrolled() || u.MustChange
	u.Failed, u.LockedUntil = 0, nil
	if !setup {
		t := now.UTC()
		u.LastLogin = &t
	}
	if err := c.o.Store.UpdateUser(ctx, u); err != nil {
		fail(w, 500, "Sign-in failed: "+err.Error())
		return
	}
	csrf, err := c.startSession(w, r, u, setup)
	if err != nil {
		fail(w, 500, "Sign-in failed: "+err.Error())
		return
	}
	outcome := "ok"
	if setup {
		outcome = "ok (setup required)"
	}
	c.audit(r, &caller{user: u, ip: ip}, "", "", "login", u.Username, outcome, nil)
	writeJSON(w, 200, c.meOf(u, setup, csrf))
}

func (c *Console) startSession(w http.ResponseWriter, r *http.Request, u User, setup bool) (string, error) {
	tok := RandomToken(32)
	now := c.o.Now()
	exp := now.Add(c.o.MaxAge)
	if setup {
		exp = now.Add(15 * time.Minute)
	}
	s := Session{TokenHash: hashToken(tok), UserID: u.ID, CSRF: RandomToken(24), SetupOnly: setup,
		CreatedAt: now, LastSeen: now, ExpiresAt: exp, IP: clientIP(r)}
	if err := c.o.Store.CreateSession(r.Context(), s); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{Name: c.cookieName(), Value: tok, Path: "/", HttpOnly: true, Secure: c.o.SecureCookies,
		SameSite: http.SameSiteStrictMode, MaxAge: int(exp.Sub(now) / time.Second)})
	return s.CSRF, nil
}

type meView struct {
	User      User     `json:"user"`
	Perms     []string `json:"perms"`
	SetupOnly bool     `json:"setup_only"`
	Enrolled  bool     `json:"authenticator_set"`
	CSRF      string   `json:"csrf,omitempty"`
	Node      string   `json:"node"`
	Env       EnvInfo  `json:"env"`
}

func (c *Console) meOf(u User, setup bool, csrf string) meView {
	return meView{User: u, Perms: PermsOf(u.Role), SetupOnly: setup, Enrolled: u.Enrolled(), CSRF: csrf, Node: c.o.Node, Env: c.o.Env}
}

func (c *Console) me(w http.ResponseWriter, _ *http.Request, who *caller) {
	writeJSON(w, 200, c.meOf(who.user, who.sess.SetupOnly, who.sess.CSRF))
}

func (c *Console) logout(w http.ResponseWriter, r *http.Request, who *caller) {
	_ = c.o.Store.DeleteSession(r.Context(), who.sess.TokenHash)
	http.SetCookie(w, &http.Cookie{Name: c.cookieName(), Value: "", Path: "/", HttpOnly: true, Secure: c.o.SecureCookies,
		SameSite: http.SameSiteStrictMode, MaxAge: -1})
	c.audit(r, who, "", "", "logout", who.user.Username, "ok", nil)
	writeJSON(w, 200, map[string]string{"status": "logged out"})
}

func (c *Console) setPassword(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct{ Current, New string }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	u := who.user
	if !PasswordOK(u.PwHash, in.Current) {
		c.audit(r, who, "", "", "password.change", u.Username, "failed", map[string]string{"why": "wrong current password"})
		fail(w, 400, "The current password is incorrect")
		return
	}
	if in.New == in.Current {
		fail(w, 400, "Choose a new password")
		return
	}
	h, err := HashPassword(in.New)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	u.PwHash, u.MustChange = h, false
	if err := c.o.Store.UpdateUser(r.Context(), u); err != nil {
		fail(w, 500, err.Error())
		return
	}
	// Every other session of this user ends.
	_ = c.o.Store.DeleteUserSessions(r.Context(), u.ID)
	c.audit(r, who, "", "", "password.change", u.Username, "ok", nil)
	c.finishSetup(w, r, u)
}

// finishSetup gives a new session: full once the password is set and an
// authenticator enrolled, setup-only otherwise.
func (c *Console) finishSetup(w http.ResponseWriter, r *http.Request, u User) {
	setup := u.MustChange || !u.Enrolled()
	if !setup {
		t := c.o.Now().UTC()
		u.LastLogin = &t
		_ = c.o.Store.UpdateUser(r.Context(), u)
	}
	csrf, err := c.startSession(w, r, u, setup)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, c.meOf(u, setup, csrf))
}

func (c *Console) totpBegin(w http.ResponseWriter, _ *http.Request, who *caller) {
	if who.user.Enrolled() {
		fail(w, 409, "An authenticator is already set up. An administrator can reset it")
		return
	}
	s := NewTOTPSecret()
	writeJSON(w, 200, map[string]string{"secret": s, "uri": TOTPURI(c.o.Issuer, who.user.Username, s)})
}

func (c *Console) totpConfirm(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct{ Secret, Code string }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	u := who.user
	if u.Enrolled() {
		fail(w, 409, "An authenticator is already set up")
		return
	}
	if _, err := decodeTOTPSecret(in.Secret); err != nil || len(in.Secret) < 16 {
		fail(w, 400, "Invalid authenticator key")
		return
	}
	step, ok := VerifyTOTP(in.Secret, in.Code, c.o.Now(), 0)
	if !ok {
		fail(w, 400, "The code is incorrect. Check that your phone's clock is correct and try the next code")
		return
	}
	u.TOTPSecret, u.TOTPLastStep = c.o.Sealer.Seal(strings.ToUpper(in.Secret)), step
	if err := c.o.Store.UpdateUser(r.Context(), u); err != nil {
		fail(w, 500, err.Error())
		return
	}
	_ = c.o.Store.DeleteSession(r.Context(), who.sess.TokenHash)
	c.audit(r, who, "", "", "authenticator.enrol", u.Username, "ok", nil)
	c.finishSetup(w, r, u)
}

// --- monitor, messages, audit ---

func (c *Console) messages(w http.ResponseWriter, r *http.Request, _ *caller) {
	q := r.URL.Query()
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	before, _ := strconv.ParseUint(q.Get("before"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	var terms []string
	for _, t := range strings.Split(q.Get("q"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			terms = append(terms, t)
		}
	}
	if c.o.MsgLog == nil {
		writeJSON(w, 200, map[string]any{"entries": []any{}, "disabled": true})
		return
	}
	writeJSON(w, 200, c.o.MsgLog.Find(msglog.Query{After: after, Before: before, Limit: limit, Terms: terms, Source: q.Get("source")}))
}

func (c *Console) auditList(w http.ResponseWriter, r *http.Request, _ *caller) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	es, err := c.o.Store.Audit(r.Context(), before, 200)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	if es == nil {
		es = []AuditEntry{}
	}
	writeJSON(w, 200, es)
}

// --- risk and kill switches ---

func (c *Console) baseConfig() (*config.Config, error) {
	if c.o.ConfigPath == "" {
		return nil, errors.New("no config file")
	}
	cfg, err := config.Load(c.o.ConfigPath)
	if err != nil {
		return nil, err
	}
	ApplyAccounts(cfg, c.o.Start.Accounts)
	return cfg, nil
}

func (c *Console) riskGet(w http.ResponseWriter, r *http.Request, _ *caller) {
	base, err := c.baseConfig()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	o, err := c.o.Store.Overlay(r.Context(), OverlayRisk)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	ov, err := decodeOverlay[RiskOverlay](o)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	eff := *base
	effp := &eff
	cloneRisk(effp, base)
	ApplyRisk(effp, ov)
	pending, _ := c.o.Store.Changes(r.Context(), ChangePending, 100)
	writeJSON(w, 200, map[string]any{
		"limits": ViewRisk(effp), "file": ViewRisk(base), "version": o.Version,
		"updated_at": o.UpdatedAt, "updated_by": o.UpdatedBy,
		"kill_switches": c.o.Backend.KillSwitches(), "pending": nonNil(pending),
	})
}

// cloneRisk makes dst's slices and maps independent of src.
func cloneRisk(dst, src *config.Config) {
	dst.Instruments = append([]config.Instrument(nil), src.Instruments...)
	dst.Accounts = append([]config.Account(nil), src.Accounts...)
	dst.Risk.Clients = map[string]config.ClientLimits{}
	for k, v := range src.Risk.Clients {
		dst.Risk.Clients[k] = v
	}
	dst.Risk.Groups = map[string]config.ClientLimits{}
	for k, v := range src.Risk.Groups {
		dst.Risk.Groups[k] = v
	}
}

func nonNil(c []Change) []Change {
	if c == nil {
		return []Change{}
	}
	return c
}

func (c *Console) kill(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Scope, Value, Reason string
		On                   bool
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	target := in.Scope + ":" + in.Value
	if in.Scope == "global" && !Can(who.user.Role, PermKillGlobal) {
		c.audit(r, who, "", "", "kill", "global", "denied", nil)
		fail(w, 403, "Your role ("+who.user.Role+") does not permit the global kill switch")
		return
	}
	// Turning an account back on is an Exchanges decision (admin).
	if in.Scope == "account" && !in.On && !Can(who.user.Role, PermExchanges) {
		c.audit(r, who, "", "", "kill.off", target, "denied", nil)
		fail(w, 403, "Only an administrator can re-enable an OKX account")
		return
	}
	if in.On && strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	k := orders.KillSwitch{Scope: in.Scope, Value: in.Value, On: in.On, Reason: in.Reason, By: who.user.Username + " (console)"}
	n, err := c.o.Backend.SetKill(k)
	action := "kill.on"
	if !in.On {
		action = "kill.off"
	}
	details := map[string]any{"reason": in.Reason, "cancels_sent": n}
	if err != nil {
		details["error"] = err.Error()
		// A kill switch applied with the journal down still applies here.
		if n > 0 || strings.Contains(err.Error(), "applied on this node") {
			c.audit(r, who, "", "", action, target, "ok (not yet journaled)", details)
			writeJSON(w, 200, map[string]any{"cancels_sent": n, "warning": err.Error(), "kill_switches": c.o.Backend.KillSwitches()})
			return
		}
		c.audit(r, who, "", "", action, target, "failed", details)
		fail(w, 422, err.Error())
		return
	}
	c.audit(r, who, "", "", action, target, "ok", details)
	writeJSON(w, 200, map[string]any{"cancels_sent": n, "kill_switches": c.o.Backend.KillSwitches()})
}

func (c *Console) cancelAll(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct{ Reason string }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	n := c.o.Backend.CancelAll("cancel all by " + who.user.Username + ": " + in.Reason)
	c.audit(r, who, "", "", "cancel-all", "all orders", "ok", map[string]any{"reason": in.Reason, "cancels_sent": n})
	writeJSON(w, 200, map[string]int{"cancels_sent": n})
}

func (c *Console) riskRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Limits      RiskView
		Reason      string
		BaseVersion int64 `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	if err := CheckRiskView(in.Limits); err != nil {
		fail(w, 400, err.Error())
		return
	}
	payload, _ := json.Marshal(in.Limits)
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "risk", Target: "limits", Payload: payload, BaseVersion: in.BaseVersion,
		Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.applyNow(w, r, who, ch)
}

func (c *Console) changesList(w http.ResponseWriter, r *http.Request, _ *caller) {
	cs, err := c.o.Store.Changes(r.Context(), r.URL.Query().Get("status"), 200)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, nonNil(cs))
}

func (c *Console) changeOf(w http.ResponseWriter, r *http.Request) (Change, string, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var in struct{ Note string }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return Change{}, "", false
	}
	ch, err := c.o.Store.Change(r.Context(), id)
	if err != nil {
		fail(w, 404, "Change not found")
		return Change{}, "", false
	}
	if ch.Status != ChangePending {
		fail(w, 409, "Change #"+strconv.FormatInt(id, 10)+" is already "+ch.Status)
		return Change{}, "", false
	}
	return ch, in.Note, true
}

func (c *Console) reject(w http.ResponseWriter, r *http.Request, who *caller) {
	ch, note, ok := c.changeOf(w, r)
	if !ok {
		return
	}
	if err := c.o.Store.DecideChange(r.Context(), ch.ID, ChangeRejected, who.user.Username, note, c.o.Now().UTC()); err != nil {
		fail(w, 409, err.Error())
		return
	}
	c.audit(r, who, "", "", "change.reject", fmt.Sprintf("#%d %s %s", ch.ID, ch.Kind, ch.Target), "ok", map[string]string{"note": note})
	writeJSON(w, 200, map[string]string{"status": ChangeRejected})
}

// applyNow applies a change as soon as it is made (agreed with the
// business: no approval step). The change is still stored, with its
// result, and audited as change.apply.
func (c *Console) applyNow(w http.ResponseWriter, r *http.Request, who *caller, ch Change) {
	c.decide(w, r, who, ch, "", "change.apply")
}

func (c *Console) approve(w http.ResponseWriter, r *http.Request, who *caller) {
	ch, note, ok := c.changeOf(w, r)
	if !ok {
		return
	}
	c.decide(w, r, who, ch, note, "change.approve")
}

func (c *Console) decide(w http.ResponseWriter, r *http.Request, who *caller, ch Change, note, action string) {
	self := ch.RequestedBy == who.user.Username
	target := fmt.Sprintf("#%d %s %s", ch.ID, ch.Kind, ch.Target)
	var result string
	var passwords map[string]string
	var err error
	switch ch.Kind {
	case "risk":
		result, err = c.applyRisk(r.Context(), ch, who.user.Username)
	case "account":
		result, err = c.applyAccount(r.Context(), ch, who.user.Username)
	case "market":
		result, err = c.applyMarket(r.Context(), ch, who.user.Username)
	case "live_test":
		result, err = c.applyLiveTest(r.Context(), ch, who.user.Username)
	case "password":
		result, passwords, err = c.applyPasswords(r.Context(), ch, who.user.Username)
	default:
		err = fmt.Errorf("unknown change kind %q", ch.Kind)
	}
	now := c.o.Now().UTC()
	details := map[string]any{"note": note, "reason": ch.Reason, "requested_by": ch.RequestedBy, "self_approved": self}
	if err != nil {
		_ = c.o.Store.DecideChange(r.Context(), ch.ID, ChangeFailed, who.user.Username, err.Error(), now)
		details["error"] = err.Error()
		c.audit(r, who, "", "", action, target, "failed", details)
		fail(w, 422, err.Error())
		return
	}
	if note != "" {
		result = note + " — " + result
	}
	if err := c.o.Store.DecideChange(r.Context(), ch.ID, ChangeApplied, who.user.Username, result, now); err != nil {
		c.o.Log.Error("change applied but its status could not be saved", "change", ch.ID, "err", err)
	}
	details["result"] = result
	c.audit(r, who, "", "", action, target, "ok", details)
	out := map[string]any{"id": ch.ID, "status": ChangeApplied, "result": result}
	if passwords != nil {
		// Shown once, to the approver, who gives them to the counterparty.
		out["passwords"] = passwords
	}
	writeJSON(w, 200, out)
}

func (c *Console) applyRisk(ctx context.Context, ch Change, by string) (string, error) {
	var view RiskView
	if err := json.Unmarshal(ch.Payload, &view); err != nil {
		return "", err
	}
	if err := CheckRiskView(view); err != nil {
		return "", err
	}
	base, err := c.baseConfig()
	if err != nil {
		return "", err
	}
	ov := OverlayFromView(base, view)
	// Check the combined result before storing it.
	eff := *base
	cloneRisk(&eff, base)
	ApplyRisk(&eff, ov)
	if err := eff.Validate(); err != nil {
		return "", err
	}
	old, err := c.o.Store.Overlay(ctx, OverlayRisk)
	if err != nil {
		return "", err
	}
	if old.Version != ch.BaseVersion {
		return "", errors.New("The limits were changed by another user. Reload and try again")
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlayRisk, doc, old.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	if err := c.o.Backend.ReloadRisk(fmt.Sprintf("console change #%d (requested by %s, approved by %s)", ch.ID, ch.RequestedBy, by)); err != nil {
		// Put the previous limits back so store and node agree.
		if _, rerr := c.o.Store.PutOverlay(ctx, OverlayRisk, old.Doc, old.Version+1, by+" (rollback)", c.o.Now().UTC()); rerr != nil {
			c.o.Log.Error("rollback of risk settings failed", "err", rerr)
		}
		return "", fmt.Errorf("the node refused the new limits: %w", err)
	}
	return "limits applied on the active node", nil
}

// blocking names the connection-test checks an enabled account must pass.
var blocking = map[string]bool{"vault entry found": true, "private WebSocket login": true, "read account settings": true,
	"trade permission on": true, "withdraw permission off": true, "position mode net": true}

// AccountRequest is the payload of an "account" change.
type AccountRequest struct {
	Action  string         `json:"action"` // add, edit
	Account config.Account `json:"account"`
}

func (c *Console) applyAccount(ctx context.Context, ch Change, by string) (string, error) {
	var req AccountRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", err
	}
	o, err := c.o.Store.Overlay(ctx, OverlayAccounts)
	if err != nil {
		return "", err
	}
	if o.Version != ch.BaseVersion {
		return "", errors.New("Exchange accounts were changed by another user. Reload and try again")
	}
	ov, err := decodeOverlay[AccountsOverlay](o)
	if err != nil {
		return "", err
	}
	if ov.Accounts == nil {
		ov.Accounts = map[string]config.Account{}
	}
	// An enabled account must pass the checks a node makes at start, or the
	// next restart would fail.
	if req.Account.Enabled {
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		rep := c.o.Backend.TestAccount(tctx, req.Account.VaultRef)
		cancel()
		var bad []string
		for _, ck := range rep.Checks {
			if !ck.OK && blocking[ck.Name] {
				bad = append(bad, ck.Name+" ("+ck.Detail+")")
			}
		}
		if len(bad) > 0 {
			return "", fmt.Errorf("connection test failed: %s", strings.Join(bad, "; "))
		}
	}
	ov.Accounts[req.Account.Name] = req.Account
	// The whole config must still be valid with it.
	base, err := config.Load(c.o.ConfigPath)
	if err != nil {
		return "", err
	}
	ApplyAccounts(base, ov)
	if err := base.Validate(); err != nil {
		return "", err
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlayAccounts, doc, o.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	return "saved; takes effect when each node restarts (restart the standby, switch over, restart the other)", nil
}

// --- exchanges ---

func (c *Console) exchanges(w http.ResponseWriter, r *http.Request, _ *caller) {
	o, err := c.o.Store.Overlay(r.Context(), OverlayAccounts)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	ov, _ := decodeOverlay[AccountsOverlay](o)
	// Accounts saved in the console that this node is not running yet.
	var waiting []config.Account
	for n, a := range ov.Accounts {
		if s, ok := c.o.Start.Accounts.Accounts[n]; !ok || !sameAccount(s, a) {
			a.Name = n
			waiting = append(waiting, a)
		}
	}
	all, _ := c.o.Store.Changes(r.Context(), ChangePending, 100)
	var pend []Change
	for _, ch := range all {
		if ch.Kind == "account" {
			pend = append(pend, ch)
		}
	}
	writeJSON(w, 200, map[string]any{"accounts": c.o.Backend.Exchanges(), "waiting_restart": nonNilA(waiting),
		"version": o.Version, "pending": nonNil(pend)})
}

func sameAccount(a, b config.Account) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func nonNilA(a []config.Account) []config.Account {
	if a == nil {
		return []config.Account{}
	}
	return a
}

func (c *Console) exchangeTest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		VaultRef string `json:"vault_ref"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.VaultRef) == "" {
		fail(w, 400, "AWS secret name is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	rep := c.o.Backend.TestAccount(ctx, in.VaultRef)
	outcome := "ok"
	if !rep.OK {
		outcome = "failed checks"
	}
	c.audit(r, who, "", "", "exchange.test", in.VaultRef, outcome, rep)
	writeJSON(w, 200, rep)
}

func (c *Console) exchangeRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Action      string         `json:"action"`
		Account     config.Account `json:"account"`
		Reason      string         `json:"reason"`
		BaseVersion int64          `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a := &in.Account
	a.Name, a.VaultRef = strings.TrimSpace(a.Name), strings.TrimSpace(a.VaultRef)
	if a.Name == "" || a.VaultRef == "" {
		fail(w, 400, "Account name and AWS secret name are required")
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	known := false
	for _, x := range c.o.Backend.Exchanges() {
		if x.Name == a.Name {
			known = true
		}
	}
	switch in.Action {
	case "add":
		if known {
			fail(w, 409, "An account named "+a.Name+" already exists. Use Edit")
			return
		}
		a.Enabled = false // a new account starts disabled; enabling is a second change
	case "edit":
		if !known {
			o, _ := c.o.Store.Overlay(r.Context(), OverlayAccounts)
			ov, _ := decodeOverlay[AccountsOverlay](o)
			if _, ok := ov.Accounts[a.Name]; !ok {
				fail(w, 404, "Account not found: "+a.Name)
				return
			}
		}
	default:
		fail(w, 400, "action must be add or edit")
		return
	}
	if a.OrderLinks < 1 || a.OrderLinks > 8 {
		fail(w, 400, "Order links must be between 1 and 8")
		return
	}
	payload, _ := json.Marshal(AccountRequest{Action: in.Action, Account: *a})
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "account", Target: in.Action + " " + a.Name, Payload: payload,
		BaseVersion: in.BaseVersion, Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.applyNow(w, r, who, ch)
}

// --- HA ---

func (c *Console) demote(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct{ Force bool }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := c.o.Backend.Demote(in.Force); err != nil {
		c.audit(r, who, "", "", "ha.demote", c.o.Node, "failed", map[string]string{"error": err.Error()})
		fail(w, 409, err.Error())
		return
	}
	c.audit(r, who, "", "", "ha.demote", c.o.Node, "ok", map[string]bool{"force": in.Force})
	writeJSON(w, 200, c.o.Backend.HA())
}

func (c *Console) promote(w http.ResponseWriter, r *http.Request, who *caller) {
	if err := c.o.Backend.Promote(); err != nil {
		c.audit(r, who, "", "", "ha.promote", c.o.Node, "failed", map[string]string{"error": err.Error()})
		fail(w, 409, err.Error())
		return
	}
	c.audit(r, who, "", "", "ha.promote", c.o.Node, "ok", nil)
	writeJSON(w, 200, c.o.Backend.HA())
}

// --- users ---

func (c *Console) usersList(w http.ResponseWriter, r *http.Request, _ *caller) {
	us, err := c.o.Store.Users(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	type row struct {
		User
		Enrolled bool `json:"authenticator_set"`
	}
	out := []row{}
	for _, u := range us {
		out = append(out, row{u, u.Enrolled()})
	}
	writeJSON(w, 200, out)
}

func validUsername(n string) bool {
	if len(n) < 2 || len(n) > 64 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' || r == '@') {
			return false
		}
	}
	return true
}

func (c *Console) userCreate(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct{ Username, Role string }
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	in.Username = strings.ToLower(strings.TrimSpace(in.Username))
	if !validUsername(in.Username) {
		fail(w, 400, "Username must be 2–64 characters: lower-case letters, digits and . _ - @")
		return
	}
	if !ValidRole(in.Role) {
		fail(w, 400, "Role must be viewer, dealer, risk or admin")
		return
	}
	u, temp, err := CreateUser(r.Context(), c.o.Store, in.Username, in.Role, who.user.Username, c.o.Now())
	if err != nil {
		if errors.Is(err, ErrExists) {
			fail(w, 409, "This username already exists")
			return
		}
		fail(w, 500, err.Error())
		return
	}
	c.audit(r, who, "", "", "user.create", u.Username, "ok", map[string]string{"role": u.Role})
	writeJSON(w, 200, map[string]any{"user": u, "temporary_password": temp})
}

// CreateUser adds a user with a random temporary password, which must be
// changed (and an authenticator set up) at first login.
func CreateUser(ctx context.Context, st Store, name, role, by string, now time.Time) (User, string, error) {
	temp := TempPassword()
	h, err := HashPassword(temp)
	if err != nil {
		return User{}, "", err
	}
	u, err := st.CreateUser(ctx, User{Username: name, Role: role, PwHash: h, MustChange: true, CreatedAt: now.UTC(), CreatedBy: by})
	return u, temp, err
}

func (c *Console) userOf(w http.ResponseWriter, r *http.Request) (User, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	u, err := c.o.Store.UserByID(r.Context(), id)
	if err != nil {
		fail(w, 404, "User not found")
		return User{}, false
	}
	return u, true
}

// lastAdmin reports whether changing u would leave no active admin.
func (c *Console) lastAdmin(ctx context.Context, u User) bool {
	if u.Role != RoleAdmin || u.Disabled {
		return false
	}
	n, err := c.o.Store.CountAdmins(ctx)
	return err != nil || n <= 1
}

func (c *Console) userUpdate(w http.ResponseWriter, r *http.Request, who *caller) {
	u, ok := c.userOf(w, r)
	if !ok {
		return
	}
	var in struct {
		Role     *string
		Disabled *bool
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	before := map[string]any{"role": u.Role, "disabled": u.Disabled}
	if in.Role != nil && *in.Role != u.Role {
		if !ValidRole(*in.Role) {
			fail(w, 400, "Role must be viewer, dealer, risk or admin")
			return
		}
		if c.lastAdmin(r.Context(), u) {
			fail(w, 409, "This is the last administrator and cannot be removed")
			return
		}
		u.Role = *in.Role
	}
	if in.Disabled != nil && *in.Disabled != u.Disabled {
		if *in.Disabled && u.ID == who.user.ID {
			fail(w, 409, "You cannot disable your own account")
			return
		}
		if *in.Disabled && c.lastAdmin(r.Context(), u) {
			fail(w, 409, "This is the last administrator and cannot be removed")
			return
		}
		u.Disabled = *in.Disabled
	}
	if err := c.o.Store.UpdateUser(r.Context(), u); err != nil {
		fail(w, 500, err.Error())
		return
	}
	// A role change or disable takes effect at once: end their sessions.
	_ = c.o.Store.DeleteUserSessions(r.Context(), u.ID)
	c.audit(r, who, "", "", "user.update", u.Username, "ok", map[string]any{"before": before, "after": map[string]any{"role": u.Role, "disabled": u.Disabled}})
	writeJSON(w, 200, u)
}

func (c *Console) userResetPassword(w http.ResponseWriter, r *http.Request, who *caller) {
	u, ok := c.userOf(w, r)
	if !ok {
		return
	}
	temp := TempPassword()
	h, err := HashPassword(temp)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	u.PwHash, u.MustChange, u.Failed, u.LockedUntil = h, true, 0, nil
	if err := c.o.Store.UpdateUser(r.Context(), u); err != nil {
		fail(w, 500, err.Error())
		return
	}
	_ = c.o.Store.DeleteUserSessions(r.Context(), u.ID)
	c.audit(r, who, "", "", "user.reset-password", u.Username, "ok", nil)
	writeJSON(w, 200, map[string]string{"temporary_password": temp})
}

func (c *Console) userResetTOTP(w http.ResponseWriter, r *http.Request, who *caller) {
	u, ok := c.userOf(w, r)
	if !ok {
		return
	}
	u.TOTPSecret, u.TOTPLastStep = "", 0
	if err := c.o.Store.UpdateUser(r.Context(), u); err != nil {
		fail(w, 500, err.Error())
		return
	}
	_ = c.o.Store.DeleteUserSessions(r.Context(), u.ID)
	c.audit(r, who, "", "", "user.reset-authenticator", u.Username, "ok", nil)
	writeJSON(w, 200, map[string]string{"status": "the user sets up a new authenticator at next login"})
}

// node is the node's state for every page: setup mode (and why), and
// whether a restart is offered.
func (c *Console) node(w http.ResponseWriter, _ *http.Request, _ *caller) {
	out := map[string]any{"setup": false, "can_restart": c.o.Restart != nil, "open_orders": c.o.Backend.OpenOrders()}
	if c.o.Setup != nil {
		p, h := c.o.Setup.Problem()
		out["setup"], out["problem"], out["hint"] = true, p, h
	}
	writeJSON(w, 200, out)
}

// restart stops Nexus cleanly; Docker starts it again (restart policy).
// Refused while orders are working at OKX.
func (c *Console) restart(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	if c.o.Restart == nil {
		fail(w, 400, "Restart from the console is not available on this server")
		return
	}
	if n := c.o.Backend.OpenOrders(); n > 0 {
		c.audit(r, who, "", "", "node.restart", c.o.Node, "refused", map[string]any{"reason": in.Reason, "open_orders": n})
		fail(w, 409, fmt.Sprintf("%d orders are working at OKX. Cancel them first (Monitor > Cancel all orders), then restart", n))
		return
	}
	c.audit(r, who, "", "", "node.restart", c.o.Node, "ok", map[string]any{"reason": in.Reason})
	writeJSON(w, 200, map[string]string{"status": "restarting"})
	by := who.user.Username
	go func() {
		time.Sleep(300 * time.Millisecond) // let the answer reach the browser
		c.o.Restart(by)
	}()
}
