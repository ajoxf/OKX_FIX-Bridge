// Package config loads and validates the bridge configuration.
//
// The config file never contains secrets. FIX passwords and OKX API keys are
// referenced by name (vault entries) and resolved at runtime by the secrets
// package.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Environment names.
const (
	EnvProduction = "production"
	EnvUAT        = "uat"
	EnvDev        = "dev"
)

// Config is the root configuration document.
type Config struct {
	Environment string        `json:"environment"`
	NodeID      string        `json:"node_id"`
	FIX         FIXConfig     `json:"fix"`
	OKX         OKXConfig     `json:"okx"`
	Accounts    []Account     `json:"accounts"`
	Instruments []Instrument  `json:"instruments"`
	OKXMarkets  OKXMarkets    `json:"okx_markets"`
	MarketData  MarketData    `json:"market_data"`
	Orders      OrderSettings `json:"orders"`
	Secrets     SecretsConfig `json:"secrets"`
	Admin       AdminConfig   `json:"admin"`
	Console     ConsoleConfig `json:"console"`
	Storage     StorageConfig `json:"storage"`
	LiveTest    LiveTest      `json:"live_test"`
	HA          HAConfig      `json:"ha"`
	Routes      []Route       `json:"routes"`
	Risk        Risk          `json:"risk"`
}

// Route sends a client's and/or a symbol's orders to an OKX sub-account
// instead of the instrument's default account. Rules are tried in order;
// the first whose non-empty fields all match wins.
type Route struct {
	OnBehalfOf string `json:"on_behalf_of"` // tag 115; "" = any client
	Symbol     string `json:"symbol"`       // Hub symbol; "" = any symbol
	Account    string `json:"account"`
}

// Risk holds pre-trade limits that are not per instrument. Zero values mean
// "no limit". Hot-reloadable (SIGHUP or POST /api/risk/reload).
type Risk struct {
	// Defaults apply to every client without its own or its group's entry.
	Defaults ClientLimits `json:"defaults"`
	// Clients overrides the defaults per client: OnBehalfOfCompID (115) on
	// oneZero sessions, the account part of ClOrdLinkID (583) on FXCubic.
	Clients map[string]ClientLimits `json:"clients"`
	// Groups overrides the defaults per client group (the group part of 583
	// on FXCubic sessions) for clients without their own entry.
	Groups map[string]ClientLimits `json:"groups"`
	// Markets are the limits of OKX markets offered under their OKX name
	// (okx_markets), by instId. A market without an entry, or with
	// trading false, gets prices only.
	Markets map[string]MarketLimits `json:"markets"`
}

// OKXMarkets offers every OKX market of the listed types over FIX under
// its OKX name (BTC-USDT, XAU-USDT-SWAP, BTC-USDT-250627): prices for all,
// trading only for markets switched on in risk.markets. Instruments in the
// instruments list keep their own settings.
type OKXMarkets struct {
	Enabled bool     `json:"enabled"`
	Types   []string `json:"types"`   // SPOT, SWAP, FUTURES
	Account string   `json:"account"` // OKX account the orders go to
	TdMode  string   `json:"td_mode"` // derivatives: cross (default) or isolated; spot is cash
}

// MarketLimits are one OKX market's trading switch and limits (base units;
// notional in the quote currency).
type MarketLimits struct {
	Trading          bool            `json:"trading"`
	PriceCollarPct   decimal.Decimal `json:"price_collar_pct"`
	MaxOrderQty      decimal.Decimal `json:"max_order_qty"`
	MaxNetPosition   decimal.Decimal `json:"max_net_position"`
	MaxOrderNotional decimal.Decimal `json:"max_order_notional"`
}

// ClientLimits are per-client pre-trade limits.
type ClientLimits struct {
	MaxOrderNotional  decimal.Decimal `json:"max_order_notional"`  // quote currency, per order
	NotionalPerMinute decimal.Decimal `json:"notional_per_minute"` // quote currency, rolling 60 s
	OrdersPerSecond   int             `json:"orders_per_second"`   // new orders + amends
}

// HAConfig selects how this node learns whether it is the active node.
type HAConfig struct {
	// Mode "lease": nodes elect one active node through a JetStream KV
	// lease, journal every order event and fail over automatically (needs
	// storage.jetstream_urls). Mode "static": the role below, changed by an
	// operator through the admin API; no journal (dev / single node).
	Mode string `json:"mode"`
	// Role at start in static mode: "active" or "standby". Ignored in lease
	// mode (every node starts standby and the lease decides).
	Role string `json:"role"`
	// LeaseTTL in lease mode (default 3s): failover takes about one TTL; an
	// active node that cannot renew fences itself after TTL/2.
	LeaseTTL Duration `json:"lease_ttl"`
}

// LiveTest caps trading when a non-production bridge talks to a LIVE OKX
// account (real funds). Required whenever okx.demo is false outside
// production, so a test setup can never trade large size by mistake.
type LiveTest struct {
	Enabled bool `json:"enabled"`
	// MaxOrderNotional caps each order's value in the quote currency
	// (e.g. 50 = 50 USDT), using the limit price or the OKX mid.
	MaxOrderNotional decimal.Decimal `json:"max_order_notional"`
	// Symbols are the only Hub symbols that may trade.
	Symbols []string `json:"symbols"`
}

// FIXConfig describes the acceptor side facing the counterparties (oneZero
// Hub, FXCubic bridge). Each session speaks one dialect.
type FIXConfig struct {
	BeginString    string       `json:"begin_string"`    // FIX.4.4 (oneZero sessions)
	DataDictionary string       `json:"data_dictionary"` // path to the oneZero dictionary
	FXCubic        FXCubicFIX   `json:"fxcubic"`         // FXCubic dialect options
	StoreDir       string       `json:"store_dir"`       // message store (file) until the journal lands
	LogDir         string       `json:"log_dir"`
	HeartBtInt     int          `json:"heartbeat_int"` // seconds
	TLS            TLSConfig    `json:"tls"`
	Sessions       []FIXSession `json:"sessions"`
}

// TLSConfig for the FIX acceptor.
type TLSConfig struct {
	Enabled  bool   `json:"enabled"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	CAFile   string `json:"ca_file"` // optional client CA
}

// FXCubicFIX configures sessions in the FXCubic dialect (FXCubic FIX API
// v1.2.2, FIX 4.3). Values marked "to confirm" are open with FXCubic.
type FXCubicFIX struct {
	// DataDictionary is the FIX 4.3 dictionary (default spec/FXCUBIC43.xml).
	DataDictionary string `json:"data_dictionary"`
	// FillExecType is ExecType (150) on a fill: "2" (FXCubic's table,
	// default) or "F" (to confirm with FXCubic).
	FillExecType string `json:"fill_exec_type"`
	// EchoLinkID sends ClOrdLinkID (583) back as SecondaryClOrdID (526)
	// (default true; to confirm with FXCubic).
	EchoLinkID *bool `json:"echo_link_id"`
	// RequireLinkID rejects orders without a valid 583 (default false: the
	// client is then tag 1 Account, or the defaults bucket).
	RequireLinkID bool `json:"require_link_id"`
	// HoldReports is how many reports per Trade session Nexus holds while
	// the session is down and sends (PossResend=Y) after the next Logon
	// (default 100000). Sequence numbers reset at every Logon, so FXCubic
	// cannot ask for them.
	HoldReports int `json:"hold_reports"`
	// ResendWindow: when an FXCubic trade session drops, reports sent to it
	// in this window before the drop may never have left the machine
	// (FIX 4.3 without resends cannot tell). They are sent again after the
	// next Logon, flagged PossResend (97=Y), for FXCubic to dedupe by
	// ExecID. Default 2 x heartbeat + 5 s; "-1s" turns it off.
	ResendWindow Duration `json:"resend_window"`
}

// Session dialects.
const (
	DialectOneZero = "onezero"
	DialectFXCubic = "fxcubic"
)

// Session roles.
const (
	RoleQuote    = "quote"
	RoleTrade    = "trade"
	RoleDropCopy = "dropcopy"
)

// FIXSession is one acceptor session (Quote, Trade or DropCopy).
type FIXSession struct {
	Role         string `json:"role"`
	SenderCompID string `json:"sender_comp_id"` // the bridge's CompID (oneZero "Target Comp ID")
	TargetCompID string `json:"target_comp_id"` // the Hub's CompID (oneZero "Sender Comp ID")
	Port         int    `json:"port"`
	PasswordRef  string `json:"password_ref"` // vault entry holding the Logon (554) password
	// Dialect is the counterparty's FIX flavour: "onezero" (default, FIX
	// 4.4) or "fxcubic" (FIX 4.3).
	Dialect string `json:"dialect"`
	// Username is the expected Logon Username (553); required for fxcubic.
	Username string `json:"username"`
}

// BeginStringOf is the session's FIX version.
func (c *FIXConfig) BeginStringOf(s FIXSession) string {
	if s.Dialect == DialectFXCubic {
		return "FIX.4.3"
	}
	return c.BeginString
}

// DictionaryOf is the session's data dictionary.
func (c *FIXConfig) DictionaryOf(s FIXSession) string {
	if s.Dialect == DialectFXCubic {
		return c.FXCubic.DataDictionary
	}
	return c.DataDictionary
}

// EchoLinkID reports whether 583 is echoed as 526 (default true).
func (f FXCubicFIX) EchoLinkIDOn() bool { return f.EchoLinkID == nil || *f.EchoLinkID }

// OKXConfig holds OKX endpoints.
type OKXConfig struct {
	// Domain: www.okx.com (global; REST goes to openapi.okx.com, as OKX
	// recommends), eea.okx.com (EEA), us.okx.com (US/AU).
	Domain string `json:"domain"`
	// Demo routes to OKX demo trading (wspap.okx.com + x-simulated-trading: 1).
	Demo bool `json:"demo"`
	// WSHost overrides the WebSocket host. Required for eea/us domains until
	// their WS hosts are confirmed with OKX; defaults to ws.okx.com (global).
	WSHost string `json:"ws_host"`
}

// Account is one OKX sub-account the bridge trades through.
type Account struct {
	Name            string `json:"name"`
	VaultRef        string `json:"vault_ref"` // e.g. okx/sub-01
	OrderLinks      int    `json:"order_links"`
	MaxOrdersPer2s  int    `json:"max_orders_per_2s"`
	CancelAllAfterS int    `json:"cancel_all_after_s"`
	Enabled         bool   `json:"enabled"`
	// FreeMarginFloor: new orders are rejected while the account's free
	// margin (OKX adjEq - imr, or totalEq in simple mode; USD) is below it.
	// Zero = no floor.
	FreeMarginFloor decimal.Decimal `json:"free_margin_floor"`
}

// Instrument maps a Hub symbol to an OKX instrument plus pre-trade limits.
type Instrument struct {
	HubSymbol      string          `json:"hub_symbol"`
	InstID         string          `json:"inst_id"`
	InstType       string          `json:"inst_type"` // SPOT, SWAP, FUTURES
	TdMode         string          `json:"td_mode"`   // cash, cross, isolated
	Account        string          `json:"account"`
	LotMultiplier  decimal.Decimal `json:"lot_multiplier"` // Hub qty * multiplier = base units
	PriceCollarPct decimal.Decimal `json:"price_collar_pct"`
	MaxOrderQty    decimal.Decimal `json:"max_order_qty"`    // base units
	MaxNetPosition decimal.Decimal `json:"max_net_position"` // base units, per sub-account
	// MaxOrderNotional per order in the quote currency (0 = no limit).
	MaxOrderNotional decimal.Decimal `json:"max_order_notional"`
	MarketData       bool            `json:"market_data"`
	Trading          bool            `json:"trading"`
}

// MarketData settings.
type MarketData struct {
	Channel       string   `json:"channel"` // books5 or bbo-tbt
	Depth         int      `json:"depth"`
	Throttle      Duration `json:"throttle"`
	StaleAfter    Duration `json:"stale_after"`
	FeedsPerShard int      `json:"feeds_per_shard"`
}

// OrderSettings for the order router.
type OrderSettings struct {
	ExpTime      Duration `json:"exp_time"`      // OKX expTime offset
	AckTimeout   Duration `json:"ack_timeout"`   // wait for WS ack before lookup
	LookupWindow Duration `json:"lookup_window"` // max time to resolve an unknown order
	// ClOrdIDPrefix is the 2-character OKX clOrdId prefix of this node
	// (letter first). Every bridge node must use a different prefix.
	ClOrdIDPrefix string `json:"clordid_prefix"`
	QueueSize     int    `json:"queue_size"` // bounded order queue
	// ReconcileEvery: full reconciliation with OKX (open orders, fills of
	// the last 3 days). Also runs on every order-link reconnect.
	ReconcileEvery Duration `json:"reconcile_every"`
	// SnapshotEvery: the active node journals its live orders and kill
	// switches this often, so they outlive the journal's retention
	// (default 1h; must be well under storage.journal_max_age).
	SnapshotEvery Duration `json:"snapshot_every"`
	// Retain keeps finished orders in memory for status requests and
	// duplicate ClOrdID checks (default 24h: ClOrdIDs are unique per day).
	Retain Duration `json:"retain"`
	// FillsLookback: how far back reconciliation reads OKX fills after a
	// start or takeover (default 72h, OKX's fills endpoint limit).
	FillsLookback Duration `json:"reconcile_fills_lookback"`
}

// SecretsConfig selects the secret provider.
type SecretsConfig struct {
	// Provider: "aws" (AWS Secrets Manager; required in production) or
	// "env" (environment variables; dev/uat only).
	Provider string `json:"provider"`
	// Region of the AWS secrets, e.g. "ap-south-1" (aws only).
	Region string `json:"region"`
	// Prefix put in front of every reference (aws only): "nexus/prod/" +
	// "okx/sub-01" reads the secret "nexus/prod/okx/sub-01".
	Prefix string `json:"prefix"`
	// Endpoint overrides the regional Secrets Manager URL, e.g. a VPC
	// endpoint (aws only; https).
	Endpoint string `json:"endpoint"`
	// EnvFallback (aws only, not in production; the live-test kit): the
	// database address and the console key come from the environment, FIX
	// passwords from AWS or else the environment, OKX keys only from AWS.
	EnvFallback bool `json:"env_fallback"`
}

// ConsoleConfig is the operations console (web pages + API behind login).
type ConsoleConfig struct {
	// Listen, e.g. "0.0.0.0:8443"; "" = no console.
	Listen string `json:"listen"`
	// TLS certificate and key files (PEM). Required in production.
	TLSCertFile string `json:"tls_cert_file"`
	TLSKeyFile  string `json:"tls_key_file"`
	// EncryptionKeyRef: secret holding the 32-byte key (base64) that
	// encrypts authenticator secrets in the database.
	EncryptionKeyRef string `json:"encryption_key_ref"`
	// AllowedNetworks, when set, are the only client networks served (CIDR).
	AllowedNetworks []string `json:"allowed_networks"`
	// IdleTimeout logs a user out after inactivity (default 30m); MaxSession
	// ends a session regardless (default 12h).
	IdleTimeout Duration `json:"idle_timeout"`
	MaxSession  Duration `json:"max_session"`
	// MessageLogSize: FIX/OKX order messages kept in memory for the Message
	// Log (default 20000; 0 = default, negative = off).
	MessageLogSize int `json:"message_log_size"`
	// UpdateDir: folder shared with the host-side updater (Update button);
	// "" = no Update button.
	UpdateDir string `json:"update_dir"`
}

// AdminConfig for the internal admin listener: health, readiness, metrics,
// profiling (and, outside production, the unauthenticated legacy API).
type AdminConfig struct {
	Listen string `json:"listen"`
}

// StorageConfig for the journal and database.
type StorageConfig struct {
	PostgresDSNRef string   `json:"postgres_dsn_ref"`
	JetStreamURLs  []string `json:"jetstream_urls"`
	// JournalPrefix names the journal stream, FIX store and lease bucket
	// (default "okxbridge-<environment>"). Nodes of one deployment share it.
	JournalPrefix string `json:"journal_prefix"`
	// JournalReplicas: JetStream replicas (default 3; 1 only for dev).
	JournalReplicas int `json:"journal_replicas"`
	// JournalMaxAge: retention (default 72h; replayed on every failover).
	JournalMaxAge Duration `json:"journal_max_age"`
}

// Duration is a time.Duration that unmarshals from strings like "250ms".
type Duration struct{ time.Duration }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"250ms\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(b)
}

// Parse decodes and validates config bytes. Unknown fields are rejected so a
// typo can never silently disable a safety setting.
func Parse(b []byte) (*Config, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.FIX.BeginString == "" {
		c.FIX.BeginString = "FIX.4.4"
	}
	for i := range c.FIX.Sessions {
		if c.FIX.Sessions[i].Dialect == "" {
			c.FIX.Sessions[i].Dialect = DialectOneZero
		}
	}
	if c.FIX.FXCubic.DataDictionary == "" {
		c.FIX.FXCubic.DataDictionary = "spec/FXCUBIC43.xml"
	}
	if c.FIX.FXCubic.FillExecType == "" {
		c.FIX.FXCubic.FillExecType = "2"
	}
	if c.FIX.FXCubic.HoldReports == 0 {
		c.FIX.FXCubic.HoldReports = 100000
	}
	if c.FIX.HeartBtInt == 0 {
		c.FIX.HeartBtInt = 30
	}
	if c.OKX.Domain == "" {
		c.OKX.Domain = "www.okx.com"
	}
	if c.MarketData.Channel == "" {
		c.MarketData.Channel = "books5"
	}
	if c.MarketData.Depth == 0 {
		c.MarketData.Depth = 5
	}
	if c.MarketData.Throttle.Duration == 0 {
		c.MarketData.Throttle.Duration = 100 * time.Millisecond
	}
	if c.MarketData.StaleAfter.Duration == 0 {
		c.MarketData.StaleAfter.Duration = 2 * time.Second
	}
	if c.MarketData.FeedsPerShard == 0 {
		c.MarketData.FeedsPerShard = 2
	}
	if c.Orders.ExpTime.Duration == 0 {
		c.Orders.ExpTime.Duration = time.Second
	}
	if c.Orders.AckTimeout.Duration == 0 {
		c.Orders.AckTimeout.Duration = 500 * time.Millisecond
	}
	if c.Orders.QueueSize == 0 {
		c.Orders.QueueSize = 10000
	}
	if c.HA.Mode == "" {
		c.HA.Mode = "static"
	}
	if c.HA.Role == "" {
		c.HA.Role = "active"
	}
	if c.HA.LeaseTTL.Duration == 0 {
		c.HA.LeaseTTL.Duration = 3 * time.Second
	}
	if c.Storage.JournalPrefix == "" {
		c.Storage.JournalPrefix = "okxbridge-" + c.Environment
	}
	if c.Storage.JournalReplicas == 0 {
		c.Storage.JournalReplicas = 3
	}
	if c.Storage.JournalMaxAge.Duration == 0 {
		c.Storage.JournalMaxAge.Duration = 72 * time.Hour
	}
	if c.Orders.Retain.Duration == 0 {
		c.Orders.Retain.Duration = 24 * time.Hour
	}
	if c.Orders.FillsLookback.Duration == 0 {
		c.Orders.FillsLookback.Duration = 72 * time.Hour
	}
	if c.Orders.SnapshotEvery.Duration == 0 {
		c.Orders.SnapshotEvery.Duration = time.Hour
	}
	if c.Orders.ReconcileEvery.Duration == 0 {
		c.Orders.ReconcileEvery.Duration = 5 * time.Minute
	}
	if c.Orders.LookupWindow.Duration == 0 {
		c.Orders.LookupWindow.Duration = 5 * time.Second
	}
	for i := range c.Accounts {
		a := &c.Accounts[i]
		if a.OrderLinks == 0 {
			a.OrderLinks = 4
		}
		if a.CancelAllAfterS == 0 {
			a.CancelAllAfterS = 15
		}
	}
	if c.OKXMarkets.Enabled && c.OKXMarkets.TdMode == "" {
		c.OKXMarkets.TdMode = "cross"
	}
	for i := range c.Instruments {
		in := &c.Instruments[i]
		if in.LotMultiplier.IsZero() {
			in.LotMultiplier = decimal.NewFromInt(1)
		}
	}
}

var compIDRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)

var validDomains = map[string]bool{"www.okx.com": true, "eea.okx.com": true, "us.okx.com": true}

// Validate checks the config. It returns every problem found, joined.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	switch c.Environment {
	case EnvProduction, EnvUAT, EnvDev:
	default:
		add("environment must be production, uat or dev, got %q", c.Environment)
	}
	if c.NodeID == "" {
		add("node_id is required")
	}
	switch c.HA.Mode {
	case "static":
	case "lease":
		if len(c.Storage.JetStreamURLs) == 0 {
			add("ha.mode lease needs storage.jetstream_urls")
		}
		if c.HA.LeaseTTL.Duration < time.Second || c.HA.LeaseTTL.Duration > 30*time.Second {
			add("ha.lease_ttl must be between 1s and 30s")
		}
	default:
		add("ha.mode must be lease or static, got %q", c.HA.Mode)
	}
	if c.HA.Role != "active" && c.HA.Role != "standby" {
		add("ha.role must be active or standby, got %q", c.HA.Role)
	}
	if c.FIX.BeginString != "FIX.4.4" {
		add("fix.begin_string must be FIX.4.4")
	}
	if c.FIX.StoreDir == "" || c.FIX.LogDir == "" {
		add("fix.store_dir and fix.log_dir are required")
	}
	if cn := c.Console; cn.Listen != "" {
		for _, n := range cn.AllowedNetworks {
			if _, _, err := net.ParseCIDR(n); err != nil {
				add("console.allowed_networks: %q is not a CIDR (e.g. 203.0.113.0/24)", n)
			}
		}
		if (cn.TLSCertFile == "") != (cn.TLSKeyFile == "") {
			add("console.tls_cert_file and console.tls_key_file go together")
		}
		if c.Environment == EnvProduction {
			if cn.TLSCertFile == "" {
				add("console.tls_cert_file and tls_key_file are required in production")
			}
			if cn.EncryptionKeyRef == "" {
				add("console.encryption_key_ref is required in production")
			}
			if c.Storage.PostgresDSNRef == "" {
				add("storage.postgres_dsn_ref is required for the console in production")
			}
		}
	}
	switch c.Secrets.Provider {
	case "env":
	case "aws":
		if c.Secrets.Region == "" {
			add("secrets.region is required with provider aws")
		}
		if e := c.Secrets.Endpoint; e != "" && !strings.HasPrefix(e, "https://") &&
			!strings.HasPrefix(e, "http://127.0.0.1:") && !strings.HasPrefix(e, "http://localhost:") {
			add("secrets.endpoint must be an https URL (plain http only on loopback, for tests)")
		}
		if c.Secrets.Prefix != "" && !strings.HasSuffix(c.Secrets.Prefix, "/") {
			add("secrets.prefix must end with \"/\" (e.g. \"nexus/prod/\")")
		}
	default:
		add("secrets.provider must be \"aws\" or \"env\"")
	}
	if c.Secrets.EnvFallback && c.Secrets.Provider != "aws" {
		add("secrets.env_fallback is for provider aws")
	}
	if c.Environment == EnvProduction {
		if !c.FIX.TLS.Enabled {
			add("fix.tls.enabled must be true in production")
		}
		if c.Secrets.Provider != "aws" {
			add("secrets.provider must be \"aws\" in production (env secrets are for dev/uat only)")
		}
		if c.Secrets.EnvFallback {
			add("secrets.env_fallback is not allowed in production")
		}
		if c.OKX.Demo {
			add("okx.demo must be false in production")
		}
		if c.HA.Mode != "lease" {
			add("ha.mode must be lease in production (journal + automatic failover)")
		}
		if c.Storage.JournalReplicas < 3 {
			add("storage.journal_replicas must be at least 3 in production")
		}
	}
	if c.Environment != EnvProduction && !c.OKX.Demo {
		if !c.LiveTest.Enabled {
			add("okx.demo is false (LIVE funds) outside production: live_test.enabled must be true")
		}
	}
	if c.LiveTest.Enabled {
		if c.Environment == EnvProduction {
			add("live_test must not be enabled in production")
		}
		if c.OKX.Demo {
			add("live_test.enabled needs okx.demo false (it is for LIVE accounts)")
		}
		if !c.LiveTest.MaxOrderNotional.IsPositive() {
			add("live_test.max_order_notional must be > 0")
		}
		if len(c.LiveTest.Symbols) == 0 && !c.OKXMarkets.Enabled {
			add("live_test.symbols must list the symbols allowed to trade")
		}
	}
	if c.FIX.TLS.Enabled && (c.FIX.TLS.CertFile == "" || c.FIX.TLS.KeyFile == "") {
		add("fix.tls.cert_file and key_file are required when TLS is enabled")
	}

	roles := map[string]int{}
	ports := map[int]bool{}
	dialectRoles := map[string]bool{}
	targets := map[string]bool{}
	for i, s := range c.FIX.Sessions {
		switch s.Role {
		case RoleQuote, RoleTrade, RoleDropCopy:
			roles[s.Role]++
		default:
			add("fix.sessions[%d].role must be quote, trade or dropcopy", i)
		}
		if !compIDRe.MatchString(s.SenderCompID) || !compIDRe.MatchString(s.TargetCompID) {
			add("fix.sessions[%d] has an invalid CompID", i)
		}
		if s.Port <= 0 || s.Port > 65535 {
			add("fix.sessions[%d].port is invalid", i)
		} else if ports[s.Port] {
			add("fix.sessions[%d].port %d is used twice", i, s.Port)
		}
		ports[s.Port] = true
		if s.PasswordRef == "" {
			add("fix.sessions[%d].password_ref is required", i)
		}
		switch s.Dialect {
		case DialectOneZero:
		case DialectFXCubic:
			if s.Username == "" {
				add("fix.sessions[%d].username is required for the fxcubic dialect (Logon tag 553)", i)
			}
			if s.Role == RoleDropCopy {
				add("fix.sessions[%d]: the fxcubic dialect has no drop copy session", i)
			}
		default:
			add("fix.sessions[%d].dialect must be onezero or fxcubic, got %q", i, s.Dialect)
		}
		// Each counterparty is told apart by its CompID.
		if targets[s.TargetCompID] {
			add("fix.sessions[%d].target_comp_id %q is used by another session", i, s.TargetCompID)
		}
		targets[s.TargetCompID] = true
		// Several counterparties may use the oneZero format (the Hub, and
		// FXCubic's ONEZERO provider), each on its own sessions; the FXCubic
		// FIX API format has one pair.
		pair := s.Dialect + "|" + s.Role
		if s.Dialect == DialectFXCubic && dialectRoles[pair] {
			add("fix.sessions[%d]: only one %s session in the fxcubic dialect", i, s.Role)
		}
		dialectRoles[pair] = true
	}
	if roles[RoleQuote] < 1 || roles[RoleTrade] < 1 {
		add("at least one quote and one trade session are required")
	}
	if m := c.Storage.JournalMaxAge.Duration; m > 0 && 4*c.Orders.SnapshotEvery.Duration > m {
		add("orders.snapshot_every must be at most a quarter of storage.journal_max_age")
	}
	if f := c.FIX.FXCubic.FillExecType; f != "2" && f != "F" {
		add("fix.fxcubic.fill_exec_type must be \"2\" or \"F\"")
	}
	if c.FIX.FXCubic.HoldReports < 0 {
		add("fix.fxcubic.hold_reports must not be negative")
	}
	if roles[RoleDropCopy] > 1 {
		add("at most one dropcopy session is allowed")
	}

	if !validDomains[c.OKX.Domain] {
		add("okx.domain must be www.okx.com, eea.okx.com or us.okx.com")
	}
	if c.OKX.Domain != "www.okx.com" && c.OKX.WSHost == "" && !c.OKX.Demo {
		add("okx.ws_host must be set explicitly for %s (confirm the regional WebSocket host with OKX)", c.OKX.Domain)
	}

	accounts := map[string]bool{}
	for i, a := range c.Accounts {
		if a.Name == "" || a.VaultRef == "" {
			add("accounts[%d] needs name and vault_ref", i)
		}
		if accounts[a.Name] {
			add("accounts[%d] name %q is duplicated", i, a.Name)
		}
		accounts[a.Name] = true
		if a.MaxOrdersPer2s <= 0 || a.MaxOrdersPer2s > 1000 {
			add("accounts[%d].max_orders_per_2s must be 1..1000 (OKX sub-account cap)", i)
		}
		if a.CancelAllAfterS != 0 && (a.CancelAllAfterS < 10 || a.CancelAllAfterS > 120) {
			add("accounts[%d].cancel_all_after_s must be 10..120 (OKX range)", i)
		}
	}
	if len(c.Accounts) == 0 {
		add("at least one OKX account is required")
	}

	symbols := map[string]bool{}
	for i, in := range c.Instruments {
		if in.HubSymbol == "" || in.InstID == "" {
			add("instruments[%d] needs hub_symbol and inst_id", i)
		}
		if symbols[in.HubSymbol] {
			add("instruments[%d] hub_symbol %q is duplicated", i, in.HubSymbol)
		}
		symbols[in.HubSymbol] = true
		switch in.InstType {
		case "SPOT", "SWAP", "FUTURES":
		default:
			add("instruments[%d].inst_type must be SPOT, SWAP or FUTURES", i)
		}
		switch in.TdMode {
		case "cash", "cross", "isolated":
		default:
			add("instruments[%d].td_mode must be cash, cross or isolated", i)
		}
		if in.InstType != "SPOT" && in.TdMode == "cash" {
			add("instruments[%d]: derivatives cannot use td_mode cash", i)
		}
		if !accounts[in.Account] {
			add("instruments[%d].account %q is not a configured account", i, in.Account)
		}
		if !in.LotMultiplier.IsPositive() || !in.MaxOrderQty.IsPositive() || !in.MaxNetPosition.IsPositive() {
			add("instruments[%d]: lot_multiplier, max_order_qty and max_net_position must be > 0", i)
		}
		if !in.PriceCollarPct.IsPositive() {
			add("instruments[%d].price_collar_pct must be > 0", i)
		}
	}
	for i, r := range c.Routes {
		if !accounts[r.Account] {
			add("routes[%d].account %q is not a configured account", i, r.Account)
		}
		if r.Symbol != "" && !symbols[r.Symbol] {
			add("routes[%d].symbol %q is not a configured instrument", i, r.Symbol)
		}
		if r.OnBehalfOf == "" && r.Symbol == "" {
			add("routes[%d] needs on_behalf_of and/or symbol", i)
		}
	}
	checkLimits := func(where string, l ClientLimits) {
		if l.MaxOrderNotional.IsNegative() || l.NotionalPerMinute.IsNegative() || l.OrdersPerSecond < 0 {
			add("%s: limits must not be negative", where)
		}
	}
	checkLimits("risk.defaults", c.Risk.Defaults)
	for k, l := range c.Risk.Clients {
		checkLimits("risk.clients."+k, l)
	}
	for k, l := range c.Risk.Groups {
		checkLimits("risk.groups."+k, l)
	}
	for i, a := range c.Accounts {
		if a.FreeMarginFloor.IsNegative() {
			add("accounts[%d].free_margin_floor must not be negative", i)
		}
	}
	for i, in := range c.Instruments {
		if in.MaxOrderNotional.IsNegative() {
			add("instruments[%d].max_order_notional must not be negative", i)
		}
	}
	if m := c.OKXMarkets; m.Enabled {
		if !accounts[m.Account] {
			add("okx_markets.account %q is not a configured account", m.Account)
		}
		if len(m.Types) == 0 {
			add("okx_markets.types must list SPOT, SWAP and/or FUTURES")
		}
		for _, t := range m.Types {
			if t != "SPOT" && t != "SWAP" && t != "FUTURES" {
				add("okx_markets.types: %q must be SPOT, SWAP or FUTURES", t)
			}
		}
		if m.TdMode != "" && m.TdMode != "cross" && m.TdMode != "isolated" {
			add("okx_markets.td_mode must be cross or isolated")
		}
	}
	for k, l := range c.Risk.Markets {
		if !c.OKXMarkets.Enabled {
			add("risk.markets needs okx_markets.enabled")
			break
		}
		if l.PriceCollarPct.IsNegative() || l.MaxOrderQty.IsNegative() || l.MaxNetPosition.IsNegative() || l.MaxOrderNotional.IsNegative() {
			add("risk.markets.%s: limits must not be negative", k)
		}
		if l.Trading && (!l.MaxOrderQty.IsPositive() || !l.MaxNetPosition.IsPositive() || !l.PriceCollarPct.IsPositive()) {
			add("risk.markets.%s: trading needs max_order_qty, max_net_position and price_collar_pct > 0", k)
		}
	}
	for _, sym := range c.LiveTest.Symbols {
		if !symbols[sym] && !c.OKXMarkets.Enabled {
			add("live_test.symbols: %q is not a configured instrument", sym)
		}
	}
	if p := c.Orders.ClOrdIDPrefix; len(p) != 2 || !isAlnum(p) || !(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		add("orders.clordid_prefix must be 2 alphanumeric characters starting with a letter")
	}
	if c.MarketData.Channel != "books5" && c.MarketData.Channel != "bbo-tbt" {
		add("market_data.channel must be books5 or bbo-tbt")
	}
	if c.MarketData.Depth < 1 || c.MarketData.Depth > 5 {
		add("market_data.depth must be 1..5")
	}
	if c.MarketData.FeedsPerShard < 1 {
		add("market_data.feeds_per_shard must be >= 1")
	}
	return errors.Join(errs...)
}

// Session returns the session with the given role, if configured.
func (c *Config) Session(role string) (FIXSession, bool) {
	for _, s := range c.FIX.Sessions {
		if s.Role == role {
			return s, true
		}
	}
	return FIXSession{}, false
}

func isAlnum(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
