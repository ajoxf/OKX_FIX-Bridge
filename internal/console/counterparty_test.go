package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

const fxcubicExample = "../../configs/bridge.fxcubic.example.json"

type memWriter struct {
	mu   sync.Mutex
	vals map[string]string
	err  error
}

func (m *memWriter) PutSecret(_ context.Context, ref, v string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	if m.vals == nil {
		m.vals = map[string]string{}
	}
	m.vals[ref] = v
	return nil
}

func cpEnv(t *testing.T, w secrets.Writer) *env {
	return newEnvOpts(t, func(o *Options) {
		o.ConfigPath = fxcubicExample
		if w != nil {
			o.SecretWriter, o.VaultName = w, "test vault"
		}
	})
}

func TestCounterpartyChangeApproval(t *testing.T) {
	w := &memWriter{}
	e := cpEnv(t, w)
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	st, v := dealer.do("GET", "/api/counterparties", nil)
	if st != 200 || v["configured"] != true || v["username"] != "" || v["can_save_passwords"] != true {
		t.Fatalf("view: %d %v", st, v)
	}
	if n := len(v["sessions"].([]any)); n != 2 {
		t.Fatalf("sessions: %v", v["sessions"])
	}
	if s := v["status"].(map[string]any)["FXCUBIC_Q"].(map[string]any); s["logged_on"] != true {
		t.Fatalf("status: %v", v["status"])
	}

	req := map[string]any{"username": "mento-lp", "symbols": map[string]string{"BTCUSD": "BTC/USD", "ETHUSD": ""},
		"passwords": map[string]string{"FXCUBIC_Q": "Quote-Pass-1", "FXCUBIC_T": ""}, "reason": "go-live details from FXCubic", "base_version": 0}
	// Dealers cannot change counterparty details.
	if st, _ := dealer.do("POST", "/api/counterparties/changes", req); st != 403 {
		t.Fatalf("dealer request: %d", st)
	}
	bad := []map[string]any{
		{"username": "[FXCUBIC USERNAME]", "reason": "x"},
		{"username": "u", "symbols": map[string]string{"BTCUSD": "ETHUSD"}, "reason": "x"},
		{"username": "u", "symbols": map[string]string{"BTCUSD": "a b"}, "reason": "x"},
		{"username": "u", "symbols": map[string]string{"NOPE": "X"}, "reason": "x"},
		{"username": "u", "passwords": map[string]string{"FXCUBIC_Q": "bad\x01pass"}, "reason": "x"},
		{"username": "u", "passwords": map[string]string{"API-MentoMarkets_OKX_Q": "pw"}, "reason": "x"},
		{"username": "u"},
	}
	for i, b := range bad {
		if st, out := admin.do("POST", "/api/counterparties/changes", b); st != 400 {
			t.Errorf("bad request %d accepted: %d %v", i, st, out)
		}
	}
	st, ch := admin.do("POST", "/api/counterparties/changes", req)
	if st != 200 || ch["status"] != "pending" {
		t.Fatalf("request: %d %v", st, ch)
	}
	id := int64(ch["id"].(float64))

	// The password is never shown again, not even sealed, and never audited.
	_, list := admin.do("GET", "/api/changes?status=pending", nil)
	raw := list["_raw"].(string)
	if strings.Contains(raw, "Quote-Pass-1") || strings.Contains(raw, "passwords_sealed") || !strings.Contains(raw, `"new_passwords_for":["FXCUBIC_Q"]`) {
		t.Fatalf("change list: %s", raw)
	}
	all, _ := e.st.Audit(context.Background(), 0, 1000)
	for _, a := range all {
		if strings.Contains(string(a.Details), "Quote-Pass-1") {
			t.Fatalf("password in audit: %s", a.Details)
		}
	}
	if w.vals != nil {
		t.Fatal("password saved before approval")
	}

	// A second request from the same version goes stale after the first.
	_, ch2 := admin.do("POST", "/api/counterparties/changes", map[string]any{"username": "other", "reason": "x", "base_version": 0})

	// Self-approval is allowed and recorded.
	if st, out := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", id), map[string]string{}); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	if w.vals["fix/fxcubic_q"] != "Quote-Pass-1" || len(w.vals) != 1 {
		t.Fatalf("vault: %v", w.vals)
	}
	if len(e.be.cpApplied) != 1 || !strings.Contains(e.be.cpApplied[0], "approved by ann") {
		t.Fatalf("node not told: %v", e.be.cpApplied)
	}
	if st, out := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", int64(ch2["id"].(float64))), map[string]string{}); st != 422 {
		t.Fatalf("stale approve: %d %v", st, out)
	}

	_, v = dealer.do("GET", "/api/counterparties", nil)
	if v["username"] != "mento-lp" {
		t.Fatalf("username: %v", v["username"])
	}
	for _, s := range v["symbols"].([]any) {
		m := s.(map[string]any)
		want := m["hub"]
		if want == "BTCUSD" {
			want = "BTC/USD"
		}
		if m["name"] != want {
			t.Fatalf("symbol %v", m)
		}
	}

	// A node starting now gets the new username and symbol names.
	cfg, err := config.Load(fxcubicExample)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyConsoleSettings(e.st, AccountsOverlay{}, cfg, nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range cfg.FIX.Sessions {
		if s.Dialect == config.DialectFXCubic && s.Username != "mento-lp" {
			t.Fatalf("session %s username %q", s.TargetCompID, s.Username)
		}
	}
	if len(cfg.FIX.FXCubic.Symbols) != 1 || cfg.FIX.FXCubic.Symbols["BTCUSD"] != "BTC/USD" {
		t.Fatalf("symbols: %v", cfg.FIX.FXCubic.Symbols)
	}
}

func TestCounterpartyVaultFailureChangesNothing(t *testing.T) {
	w := &memWriter{err: errors.New("aws secrets: access denied")}
	e := cpEnv(t, w)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	_, ch := admin.do("POST", "/api/counterparties/changes", map[string]any{"username": "mento-lp",
		"passwords": map[string]string{"FXCUBIC_T": "Trade-Pass-1"}, "reason": "x"})
	st, out := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", int64(ch["id"].(float64))), map[string]string{})
	if st != 422 || !strings.Contains(fmt.Sprint(out), "access denied") || strings.Contains(fmt.Sprint(out), "Trade-Pass-1") {
		t.Fatalf("approve: %d %v", st, out)
	}
	if o, _ := e.st.Overlay(context.Background(), OverlayCounterparties); o.Version != 0 || len(e.be.cpApplied) != 0 {
		t.Fatalf("changed after a vault failure: v%d %v", o.Version, e.be.cpApplied)
	}
}

func TestCounterpartyPasswordsNeedAWriter(t *testing.T) {
	e := cpEnv(t, nil)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	if _, v := admin.do("GET", "/api/counterparties", nil); v["can_save_passwords"] != false {
		t.Fatalf("view: %v", v)
	}
	if st, _ := admin.do("POST", "/api/counterparties/changes", map[string]any{"username": "u",
		"passwords": map[string]string{"FXCUBIC_Q": "pw"}, "reason": "x"}); st != 400 {
		t.Fatalf("password without a writer: %d", st)
	}
	// Username and symbols still work.
	if st, _ := admin.do("POST", "/api/counterparties/changes", map[string]any{"username": "u", "reason": "x"}); st != 200 {
		t.Fatalf("username only: %d", st)
	}
}

func TestSecretOverlay(t *testing.T) {
	st := NewMemStore()
	seal, _ := NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	base := secrets.EnvStore{Lookup: func(k string) (string, bool) {
		v, ok := map[string]string{"BRIDGE_SECRET_FIX_FXCUBIC_Q": "from-env", "BRIDGE_SECRET_OKX_A_API_KEY": "k",
			"BRIDGE_SECRET_OKX_A_SECRET_KEY": "s", "BRIDGE_SECRET_OKX_A_PASSPHRASE": "p"}[k]
		return v, ok
	}}
	so := SecretOverlay{Base: base, Store: st, Sealer: seal}
	if v, err := so.Secret("fix/fxcubic_q"); err != nil || v != "from-env" {
		t.Fatalf("before: %q %v", v, err)
	}
	if err := so.PutSecret(context.Background(), "fix/fxcubic_q", "from-console"); err != nil {
		t.Fatal(err)
	}
	if v, err := so.Secret("fix/fxcubic_q"); err != nil || v != "from-console" {
		t.Fatalf("after: %q %v", v, err)
	}
	if _, err := so.Secret("fix/missing"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if c, err := so.OKX("okx/a"); err != nil || c.APIKey != "k" {
		t.Fatalf("okx: %v", err)
	}
	o, _ := st.Overlay(context.Background(), OverlayFIXPasswords)
	var doc map[string]string
	_ = json.Unmarshal(o.Doc, &doc)
	if strings.Contains(string(o.Doc), "from-console") || doc["fix/fxcubic_q"] == "" {
		t.Fatalf("stored in clear: %s", o.Doc)
	}
	// A different console key cannot read it.
	other, _ := NewSealer("ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
	if _, err := (SecretOverlay{Base: base, Store: st, Sealer: other}).Secret("fix/fxcubic_q"); err == nil {
		t.Fatal("read with the wrong key")
	}
}
