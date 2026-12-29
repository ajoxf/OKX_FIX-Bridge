// Command nexus-fix-bridge runs Nexus FIX Bridge: OKX as a FIX liquidity
// provider for the oneZero Hub and FXCubic, with its operations console.
//
// -create-user NAME -role ROLE adds a console user (prints a one-time
// password) and exits.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/bridge"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/console"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/pgstore"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

func main() {
	cfgPath := flag.String("config", "configs/bridge.example.json", "path to the bridge config")
	okxBase := flag.String("okx-base", "", "dev only: OKX base URL override, e.g. http://127.0.0.1:8443 for okx-fake")
	check := flag.String("check", "", "health check: GET this URL (e.g. http://127.0.0.1:8080/healthz), exit 0 on HTTP 200, else 1; for container health checks")
	newUser := flag.String("create-user", "", "add a console user with this name, print a one-time password, and exit")
	newRole := flag.String("role", "viewer", "role for -create-user: viewer, dealer, risk or admin")
	flag.Parse()
	if *check != "" {
		os.Exit(healthCheck(*check))
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if *newUser != "" {
		if err := createUser(*cfgPath, *newUser, *newRole, log); err != nil {
			fmt.Fprintln(os.Stderr, "create-user:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*cfgPath, *okxBase, log); err != nil {
		if errors.Is(err, errRestart) {
			// Docker's restart policy starts Nexus again.
			log.Warn("restarting")
			os.Exit(0)
		}
		log.Error("bridge stopped with error", "err", err)
		os.Exit(1)
	}
}

// errRestart: Nexus stopped cleanly to be started again (console Restart or
// Retry, or the periodic retry in setup mode).
var errRestart = errors.New("restart requested")

// setupRetry: in setup mode Nexus tries to start again this often by itself.
const setupRetry = 5 * time.Minute

func run(cfgPath, okxBase string, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	log = log.With("node", cfg.NodeID, "env", cfg.Environment)

	if !cfg.OKX.Demo && cfg.Environment != config.EnvProduction {
		// Live OKX account outside production: require an explicit, typed
		// confirmation so a test box never trades real funds by accident.
		if os.Getenv("BRIDGE_CONFIRM_LIVE_FUNDS") != "yes" {
			return errors.New("config targets a LIVE OKX account (real funds); set BRIDGE_CONFIRM_LIVE_FUNDS=yes to start (see docs/LIVE_TESTING.md)")
		}
		log.Warn("LIVE OKX ACCOUNT: real funds at risk; live_test caps apply")
	}

	store, err := secretStore(cfg)
	if err != nil {
		return err
	}
	ep, err := okx.ResolveEndpoints(cfg.OKX.Domain, cfg.OKX.Demo, cfg.OKX.WSHost)
	if err != nil {
		return err
	}
	if okxBase != "" {
		if cfg.Environment == config.EnvProduction {
			return errors.New("-okx-base is not allowed in production")
		}
		ws := "ws" + strings.TrimPrefix(okxBase, "http") // http->ws, https->wss
		ep.REST, ep.WSPublic, ep.WSPrivate = okxBase, ws+"/ws/v5/public", ws+"/ws/v5/private"
	}
	log.Info("okx endpoints", "rest", ep.REST, "ws_public", ep.WSPublic, "demo", ep.Simulated)

	for _, d := range []string{cfg.FIX.StoreDir, cfg.FIX.LogDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The console's settings (accounts added and limits changed in the
	// console) apply on top of the config file, from the start.
	cs, err := openConsoleStore(ctx, cfg, store, log)
	if err != nil {
		return err
	}
	defer cs.close()
	if cs != nil && cs.store != nil {
		// FXCubic passwords set in the console: AWS Secrets Manager when it
		// is the vault, else sealed in the console database.
		if w, ok := store.(secrets.Writer); ok {
			cs.writer, cs.vault = w, "AWS Secrets Manager"
		} else {
			so := console.SecretOverlay{Base: store, Store: cs.store, Sealer: cs.seal}
			store, cs.writer, cs.vault = so, so, "the Nexus database, encrypted with the console key"
		}
	}
	opts := bridge.Options{Config: cfg, Secrets: store, Logger: log, Endpoints: &ep, ConfigPath: cfgPath}
	if cs != nil && cs.store != nil {
		if cs.start, err = console.LoadStart(ctx, cs.store); err != nil {
			return fmt.Errorf("console start settings: %w", err)
		}
		if err := console.ApplyConsoleSettings(cs.store, cs.start, cfg, log); err != nil {
			return fmt.Errorf("console settings: %w", err)
		}
		start := cs.start
		opts.ConfigHook = func(c *config.Config) error { return console.ApplyConsoleSettings(cs.store, start, c, log) }
		size := cfg.Console.MessageLogSize
		if size == 0 {
			size = 20000
		}
		opts.MsgLog = msglog.New(size)
	}

	// Restart from the console: stop cleanly; Docker starts Nexus again.
	restartReq := make(chan string, 1)
	restart := func(by string) {
		select {
		case restartReq <- by:
		default:
		}
	}

	br, err := bridge.Start(ctx, opts)
	if err != nil {
		if cs == nil || cs.store == nil {
			return err
		}
		return setupMode(ctx, cfg, cfgPath, cs, store, ep, err, restart, restartReq, log)
	}
	log.Info("bridge started", "fix_sessions", len(cfg.FIX.Sessions), "instruments", len(cfg.Instruments))

	consoleErr := make(chan error, 1)
	var consoleSrv *http.Server
	if cfg.Console.Listen != "" {
		if consoleSrv, err = startConsole(ctx, cfg, cfgPath, cs, bridge.ConsoleBackend{B: br}, nil, restart, opts.MsgLog, log, consoleErr); err != nil {
			br.Stop()
			return err
		}
	}

	admin := &http.Server{Addr: cfg.Admin.Listen, Handler: adminMux(br, cfg.Environment != config.EnvProduction), ReadHeaderTimeout: 5 * time.Second}
	adminErr := make(chan error, 1)
	go func() {
		if err := admin.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			adminErr <- err
		}
	}()
	log.Info("admin api listening", "addr", cfg.Admin.Listen)

	// SIGHUP reloads the risk settings from the config file.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for range hup {
			if err := br.ReloadRisk("SIGHUP"); err != nil {
				log.Error("risk reload failed; previous settings kept", "err", err)
			}
		}
	}()

	var result error
	select {
	case <-ctx.Done():
		log.Info("shutdown requested")
	case by := <-restartReq:
		log.Warn("AUDIT restart requested from the console", "by", by)
		result = errRestart
	case err := <-adminErr:
		log.Error("admin api failed", "err", err)
	case err := <-consoleErr:
		log.Error("console failed", "err", err)
	}

	// Shutdown order: reject new orders -> cancel open orders -> Cancel All
	// After timeOut=0 -> FIX Logout (bridge.Stop).
	shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = admin.Shutdown(shCtx)
	if consoleSrv != nil {
		_ = consoleSrv.Shutdown(shCtx)
	}
	br.Stop()
	log.Info("bridge stopped")
	return result
}

// setupMode runs only the console when Nexus cannot start trading (an OKX
// key refused, a secret missing, ...): the console says why and what to do,
// the Exchanges test checks the key in the vault, and Retry (or every
// setupRetry) starts Nexus again. Nothing trades; no FIX port is open.
func setupMode(ctx context.Context, cfg *config.Config, cfgPath string, cs *consoleStore, store secrets.Store, ep okx.Endpoints,
	startErr error, restart func(string), restartReq <-chan string, log *slog.Logger) error {
	log.Error("Nexus cannot start trading; the console runs in setup mode and shows why", "err", startErr, "hint", bridge.Hint(startErr))
	sb := bridge.NewSetupBackend(cfg, store, ep, startErr)
	consoleErr := make(chan error, 1)
	srv, err := startConsole(ctx, cfg, cfgPath, cs, sb, sb, restart, nil, log, consoleErr)
	if err != nil {
		return fmt.Errorf("%w (and the console could not start: %v)", startErr, err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()
	select {
	case <-ctx.Done():
		return nil
	case by := <-restartReq:
		log.Warn("AUDIT retry requested from the console", "by", by)
		return errRestart
	case <-time.After(setupRetry):
		return errRestart
	case err := <-consoleErr:
		return fmt.Errorf("console failed: %w (start-up problem: %v)", err, startErr)
	}
}

// healthCheck is for images without a shell or curl (distroless).
func healthCheck(url string) int {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, resp.Status)
		return 1
	}
	return 0
}

func secretStore(cfg *config.Config) (secrets.Store, error) {
	switch cfg.Secrets.Provider {
	case "env":
		if cfg.Environment == config.EnvProduction {
			return nil, errors.New("env secrets are not allowed in production")
		}
		return secrets.EnvStore{}, nil
	case "aws":
		aws, err := secrets.NewAWSStore(secrets.AWSConfig{
			Region:   cfg.Secrets.Region,
			Prefix:   cfg.Secrets.Prefix,
			Endpoint: cfg.Secrets.Endpoint,
		})
		if err != nil || !cfg.Secrets.EnvFallback {
			return aws, err
		}
		local := map[string]bool{cfg.Console.EncryptionKeyRef: true}
		if cfg.Storage.PostgresDSNRef != "" {
			local[cfg.Storage.PostgresDSNRef] = true
		}
		return secrets.Chain{Primary: aws, Fallback: secrets.EnvStore{}, Local: local}, nil
	default:
		return nil, fmt.Errorf("unknown secrets provider %q", cfg.Secrets.Provider)
	}
}

// adminMux serves the internal admin listener: health, readiness, metrics
// and profiling; with legacyAPI (outside production) also the
// unauthenticated /api/* used by local tools. In production every action
// goes through the console (login, roles, audit).
func adminMux(br *bridge.Bridge, legacyAPI bool) *http.ServeMux {
	mux := http.NewServeMux()
	// Profiling (admin network only, like the rest of this API).
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		// Ready = active node with at least one OKX feed up. A standby is
		// healthy but not ready (it must not receive Hub traffic).
		if !br.Ready() {
			http.Error(w, "standby (or taking over)", http.StatusServiceUnavailable)
			return
		}
		for _, up := range br.FeedStatus() {
			if up {
				_, _ = w.Write([]byte("ready\n"))
				return
			}
		}
		http.Error(w, "no okx feed connected", http.StatusServiceUnavailable)
	})
	mux.Handle("GET /metrics", br.MetricsHandler())
	if !legacyAPI {
		return mux
	}
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, br.Sessions())
	})
	mux.HandleFunc("GET /api/marketdata", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"feeds": br.FeedStatus(), "stats": br.MarketData.Stats()})
	})
	mux.HandleFunc("GET /api/orders", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"links": br.OrderLinksReady(), "stats": br.Orders.Stats()})
	})
	mux.HandleFunc("GET /api/orders/open", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, br.Orders.OpenOrders())
	})
	// Legacy, unauthenticated (dev / UAT only): cancel every working order.
	mux.HandleFunc("POST /api/orders/cancel-all", func(w http.ResponseWriter, _ *http.Request) {
		n := br.Orders.CancelAll("cancel-all from the admin console")
		slog.Warn("admin cancel-all", "orders", n)
		writeJSON(w, map[string]int{"cancels_sent": n})
	})
	// Risk (legacy API, dev / UAT only): logged as AUDIT and journaled.
	mux.HandleFunc("GET /api/risk", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"kill_switches": br.Orders.KillSwitches(), "accounts": br.AccountSnapshots()})
	})
	mux.HandleFunc("GET /api/positions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, br.Positions())
	})
	mux.HandleFunc("POST /api/risk/reload", func(w http.ResponseWriter, r *http.Request) {
		if err := br.ReloadRisk("admin api " + r.RemoteAddr); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		writeJSON(w, map[string]string{"status": "reloaded"})
	})
	mux.HandleFunc("POST /api/kill", func(w http.ResponseWriter, r *http.Request) {
		var k orders.KillSwitch
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&k); err != nil {
			http.Error(w, "body: {\"Scope\":\"global|symbol|client\",\"Value\":\"...\",\"On\":true,\"Reason\":\"...\",\"By\":\"...\"}", http.StatusBadRequest)
			return
		}
		if k.By == "" {
			k.By = "admin api " + r.RemoteAddr
		}
		n, err := br.Orders.SetKillSwitch(k)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		writeJSON(w, map[string]any{"kill_switches": br.Orders.KillSwitches(), "cancels_sent": n})
	})
	mux.HandleFunc("GET /api/ha", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"mode": br.HA.Mode(), "role": br.HA.Role(), "since": br.HA.Since().UTC(), "fenced": br.Orders.Fenced(), "accepting_logons": br.Ready()})
	})
	// Manual switchover (static HA). Promote the standby only after the
	// active node has been demoted or is dead: static mode cannot stop two
	// active nodes. Demote refuses while orders are working unless forced
	// (cancel them first; otherwise OKX's Cancel All After cancels them once
	// renewals stop).
	mux.HandleFunc("POST /api/ha/promote", func(w http.ResponseWriter, _ *http.Request) {
		if br.HA.Mode() == "lease" {
			http.Error(w, "promotion is automatic in lease mode: demote the active node instead", http.StatusConflict)
			return
		}
		changed := br.HA.Set(ha.Active)
		slog.Warn("admin promote", "changed", changed)
		writeJSON(w, map[string]any{"role": br.HA.Role(), "changed": changed})
	})
	mux.HandleFunc("POST /api/ha/demote", func(w http.ResponseWriter, r *http.Request) {
		if n := br.Orders.Stats().Open; n > 0 && r.URL.Query().Get("force") != "1" {
			http.Error(w, fmt.Sprintf("%d orders working at OKX; cancel them first or add ?force=1", n), http.StatusConflict)
			return
		}
		changed := br.HA.Set(ha.Standby)
		slog.Warn("admin demote", "changed", changed)
		writeJSON(w, map[string]any{"role": br.HA.Role(), "changed": changed})
	})
	return mux
}

// consoleStore is the console's state store and the database pool it uses.
type consoleStore struct {
	store console.Store
	pool  *pgxpool.Pool
	start console.StartSettings
	seal  *console.Sealer
	// writer saves FIX passwords set in the console; vault names it.
	writer secrets.Writer
	vault  string
}

func (c *consoleStore) close() {
	if c != nil && c.pool != nil {
		c.pool.Close()
	}
}

// openConsoleStore opens Postgres for the console (with migrations) and the
// encryption key. Without a console it returns nil. Outside production a
// missing database gives an in-memory store (users vanish on restart).
func openConsoleStore(ctx context.Context, cfg *config.Config, sec secrets.Store, log *slog.Logger) (*consoleStore, error) {
	if cfg.Console.Listen == "" {
		return nil, nil
	}
	cs := &consoleStore{}
	var dsn string
	if cfg.Storage.PostgresDSNRef != "" {
		d, err := sec.Secret(cfg.Storage.PostgresDSNRef)
		if err != nil && cfg.Environment == config.EnvProduction {
			return nil, fmt.Errorf("console database: %w", err)
		}
		dsn = d
	}
	if dsn != "" {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			return nil, fmt.Errorf("console database: %w", err)
		}
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = pgstore.Migrate(mctx, pool)
		cancel()
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("console database migrations: %w", err)
		}
		cs.pool, cs.store = pool, &console.PGStore{Pool: pool}
	} else {
		log.Warn("CONSOLE USES AN IN-MEMORY STORE: users, audit and settings are lost on restart (dev only)")
		cs.store = console.NewMemStore()
	}
	key := ""
	if cfg.Console.EncryptionKeyRef != "" {
		k, err := sec.Secret(cfg.Console.EncryptionKeyRef)
		if err != nil {
			cs.close()
			return nil, fmt.Errorf("console encryption key: %w", err)
		}
		key = k
	} else {
		if cs.pool != nil {
			cs.close()
			return nil, errors.New("console.encryption_key_ref is required when the console uses a database")
		}
		key = base64.StdEncoding.EncodeToString([]byte(console.RandomToken(24))[:32])
	}
	seal, err := console.NewSealer(key)
	if err != nil {
		cs.close()
		return nil, err
	}
	cs.seal = seal
	return cs, nil
}

// startConsole serves the console (HTTPS when a certificate is configured).
func startConsole(ctx context.Context, cfg *config.Config, cfgPath string, cs *consoleStore, be console.Backend,
	setup console.Setup, restart func(string), ml *msglog.Log, log *slog.Logger, errc chan<- error) (*http.Server, error) {
	var nets []*net.IPNet
	for _, n := range cfg.Console.AllowedNetworks {
		_, ipn, _ := net.ParseCIDR(n)
		nets = append(nets, ipn)
	}
	tls := cfg.Console.TLSCertFile != ""
	con, err := console.New(console.Options{Store: cs.store, Sealer: cs.seal, Backend: be, MsgLog: ml, Setup: setup, Restart: restart, UpdateDir: cfg.Console.UpdateDir,
		Log: log, Node: cfg.NodeID, ConfigPath: cfgPath, Start: cs.start, SecureCookies: tls,
		IdleTimeout: cfg.Console.IdleTimeout.Duration, MaxAge: cfg.Console.MaxSession.Duration, AllowedNets: nets,
		Env: consoleEnv(cfg), SecretWriter: cs.writer, VaultName: cs.vault})
	if err != nil {
		return nil, err
	}
	if _, ok := cs.store.(*console.MemStore); ok {
		u, temp, err := console.CreateUser(ctx, cs.store, "admin", console.RoleAdmin, "startup (in-memory store)", time.Now())
		if err == nil {
			log.Warn("DEV CONSOLE: one-time admin login (change it at first login)", "username", u.Username, "password", temp)
		}
	}
	go con.Run(ctx)
	srv := &http.Server{Addr: cfg.Console.Listen, Handler: con.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	ln, err := net.Listen("tcp", cfg.Console.Listen)
	if err != nil {
		return nil, fmt.Errorf("console listen: %w", err)
	}
	go func() {
		var err error
		if tls {
			err = srv.ServeTLS(ln, cfg.Console.TLSCertFile, cfg.Console.TLSKeyFile)
		} else {
			log.Warn("console served WITHOUT TLS (dev only)")
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	log.Info("console listening", "addr", cfg.Console.Listen, "tls", tls)
	return srv, nil
}

// createUser adds a console user from the command line.
func createUser(cfgPath, name, role string, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if !console.ValidRole(role) {
		return fmt.Errorf("role must be viewer, dealer, risk or admin")
	}
	if cfg.Console.Listen == "" {
		return errors.New("the config has no console (console.listen)")
	}
	sec, err := secretStore(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, err := openConsoleStore(ctx, cfg, sec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer cs.close()
	if cs.pool == nil {
		return errors.New("users can only be created in a database (storage.postgres_dsn_ref)")
	}
	u, temp, err := console.CreateUser(ctx, cs.store, strings.ToLower(name), role, "command line", time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("User %s (%s) created.\nOne-time password: %s\nAt first login they set a new password and an authenticator app.\n", u.Username, u.Role, temp)
	_ = log
	return nil
}

// consoleEnv names the environment for the console's band.
func consoleEnv(cfg *config.Config) console.EnvInfo {
	switch {
	case cfg.Environment == config.EnvProduction:
		return console.EnvInfo{Kind: "production", Label: "Production: live OKX, real funds"}
	case !cfg.OKX.Demo:
		return console.EnvInfo{Kind: "live-test", Label: "Live test: real funds, capped"}
	default:
		return console.EnvInfo{Kind: "demo", Label: "Demo: OKX simulated trading, no real funds"}
	}
}
