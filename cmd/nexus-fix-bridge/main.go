// Command nexus-fix-bridge runs Nexus FIX Bridge: OKX as a FIX liquidity
// provider for the oneZero Hub and FXCubic.
//
// Implemented so far: FIX acceptor (Quote, Trade, DropCopy sessions with
// password logon), OKX instrument cache, dual OKX public feeds, market data
// (MarketDataRequest -> MarketDataSnapshotFullRefresh with stale-price pull)
// and the admin status API. Order routing, the journal and failover land in
// later milestones (see CLAUDE.md, "Plan of work").
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/bridge"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/ha"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

func main() {
	cfgPath := flag.String("config", "configs/bridge.example.json", "path to the bridge config")
	okxBase := flag.String("okx-base", "", "dev only: OKX base URL override, e.g. http://127.0.0.1:8443 for okx-fake")
	check := flag.String("check", "", "health check: GET this URL (e.g. http://127.0.0.1:8080/healthz), exit 0 on HTTP 200, else 1; for container health checks")
	flag.Parse()
	if *check != "" {
		os.Exit(healthCheck(*check))
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(*cfgPath, *okxBase, log); err != nil {
		log.Error("bridge stopped with error", "err", err)
		os.Exit(1)
	}
}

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

	br, err := bridge.Start(ctx, bridge.Options{Config: cfg, Secrets: store, Logger: log, Endpoints: &ep, ConfigPath: cfgPath})
	if err != nil {
		return err
	}
	log.Info("bridge started", "fix_sessions", len(cfg.FIX.Sessions), "instruments", len(cfg.Instruments))

	admin := &http.Server{Addr: cfg.Admin.Listen, Handler: adminMux(br), ReadHeaderTimeout: 5 * time.Second}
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

	select {
	case <-ctx.Done():
		log.Info("shutdown requested")
	case err := <-adminErr:
		log.Error("admin api failed", "err", err)
	}

	// Shutdown order: reject new orders -> cancel open orders -> Cancel All
	// After timeOut=0 -> FIX Logout (bridge.Stop).
	shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = admin.Shutdown(shCtx)
	br.Stop()
	log.Info("bridge stopped")
	return nil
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
		return secrets.NewAWSStore(secrets.AWSConfig{
			Region:   cfg.Secrets.Region,
			Prefix:   cfg.Secrets.Prefix,
			Endpoint: cfg.Secrets.Endpoint,
		})
	default:
		return nil, fmt.Errorf("unknown secrets provider %q", cfg.Secrets.Provider)
	}
}

func adminMux(br *bridge.Bridge) *http.ServeMux {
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
	// Kill switch: cancel every working order at OKX. POST only; the admin
	// API listens on localhost / the admin network (login and roles come
	// with the operations console).
	mux.HandleFunc("POST /api/orders/cancel-all", func(w http.ResponseWriter, _ *http.Request) {
		n := br.Orders.CancelAll("cancel-all from the admin console")
		slog.Warn("admin cancel-all", "orders", n)
		writeJSON(w, map[string]int{"cancels_sent": n})
	})
	mux.Handle("GET /metrics", br.MetricsHandler())
	// Risk. These change trading: POST only, admin network only; every
	// change is logged as AUDIT and journaled. (Login and roles arrive with
	// the operations console.)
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
