package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

const fxcubicExample = "../../configs/bridge.fxcubic.example.json"

type memWriter struct {
	mu     sync.Mutex
	vals   map[string]string
	failOn string
}

func (m *memWriter) PutSecret(_ context.Context, ref, v string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ref == m.failOn {
		return errors.New("aws secrets: access denied")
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

func TestNewPasswordsAtOnce(t *testing.T) {
	w := &memWriter{}
	e := cpEnv(t, w)
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	st, v := dealer.do("GET", "/api/counterparties", nil)
	if st != 200 || v["can_set_passwords"] != true || v["ssl"] != false {
		t.Fatalf("view: %d %v", st, v)
	}
	sess := v["sessions"].([]any)
	if len(sess) != 5 {
		t.Fatalf("sessions: %v", sess)
	}
	for _, s := range sess {
		m := s.(map[string]any)
		if m["target_comp_id"] == "FXCUBIC_Q" && (m["logged_on"] != true || m["port"].(float64) != 10538) {
			t.Fatalf("FXCUBIC_Q: %v", m)
		}
	}

	req := map[string]any{"sessions": []string{"FXCUBIC_T", "FXCUBIC_Q"}, "reason": "connect FXCubic"}
	if st, _ := dealer.do("POST", "/api/counterparties/passwords", req); st != 403 {
		t.Fatalf("dealer: %d", st)
	}
	for i, b := range []map[string]any{{"sessions": []string{"FXCUBIC_Q"}}, {"sessions": []string{}, "reason": "x"}, {"sessions": []string{"NOPE"}, "reason": "x"}} {
		if st, out := admin.do("POST", "/api/counterparties/passwords", b); st != 400 {
			t.Errorf("bad request %d accepted: %d %v", i, st, out)
		}
	}
	if w.vals != nil {
		t.Fatal("a refused request saved a password")
	}

	// No approval step: made, saved, loaded and shown at once.
	st, out := admin.do("POST", "/api/counterparties/passwords", req)
	if st != 200 {
		t.Fatalf("make: %d %v", st, out)
	}
	pws := out["passwords"].(map[string]any)
	q, tr := pws["FXCUBIC_Q"].(string), pws["FXCUBIC_T"].(string)
	if len(q) != 24 || len(tr) != 24 || q == tr || strings.ContainsAny(q+tr, "0O1lI-_") {
		t.Fatalf("passwords %q %q", q, tr)
	}
	if w.vals["fix/fxcubic_q"] != q || w.vals["fix/fxcubic_t"] != tr || len(w.vals) != 2 {
		t.Fatalf("vault: %v", w.vals)
	}
	if len(e.be.cpApplied) != 1 || !strings.Contains(e.be.cpApplied[0], "ann") {
		t.Fatalf("node not told: %v", e.be.cpApplied)
	}
	if _, pend := admin.do("GET", "/api/changes?status=pending", nil); strings.TrimSpace(fmt.Sprint(pend["_raw"])) != "[]" {
		t.Fatalf("an approval was created: %v", pend["_raw"])
	}
	// Recorded, but never with the passwords.
	if a := e.audits("fix.password.new"); len(a) != 1 || a[0].Outcome != "ok" {
		t.Fatalf("audit: %+v", a)
	}
	all, _ := e.st.Audit(context.Background(), 0, 1000)
	for _, a := range all {
		if strings.Contains(string(a.Details), q) || strings.Contains(string(a.Details), tr) {
			t.Fatal("password in the audit log")
		}
	}
}

// A request made before passwords were made at once can still be approved.
func TestOldPasswordRequestApproval(t *testing.T) {
	w := &memWriter{}
	e := cpEnv(t, w)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	payload, _ := json.Marshal(PasswordRequest{Sessions: []string{"FXCUBIC_Q"}})
	ch, err := e.st.CreateChange(context.Background(), Change{Kind: "password", Target: "new password: FXCUBIC_Q", Payload: payload,
		Status: ChangePending, RequestedBy: "ann", RequestedAt: time.Now().UTC(), Reason: "x"})
	if err != nil {
		t.Fatal(err)
	}
	st, out := admin.do("POST", fmt.Sprintf("/api/changes/%d/approve", ch.ID), map[string]string{})
	if st != 200 || out["passwords"].(map[string]any)["FXCUBIC_Q"] != w.vals["fix/fxcubic_q"] {
		t.Fatalf("approve: %d %v", st, out)
	}
}

func TestNewPasswordVaultFailure(t *testing.T) {
	w := &memWriter{failOn: "fix/fxcubic_t"}
	e := cpEnv(t, w)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	st, out := admin.do("POST", "/api/counterparties/passwords", map[string]any{"sessions": []string{"FXCUBIC_T"}, "reason": "x"})
	if st != 422 || !strings.Contains(fmt.Sprint(out), "access denied") || out["passwords"] != nil {
		t.Fatalf("make: %d %v", st, out)
	}
	if a := e.audits("fix.password.new"); len(a) != 1 || a[0].Outcome != "failed" {
		t.Fatalf("audit: %+v", a)
	}
	if len(w.vals) != 0 || len(e.be.cpApplied) != 0 {
		t.Fatalf("changed after a vault failure: %v %v", w.vals, e.be.cpApplied)
	}
}

func TestNewPasswordNeedsAWriter(t *testing.T) {
	e := cpEnv(t, nil)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	if _, v := admin.do("GET", "/api/counterparties", nil); v["can_set_passwords"] != false {
		t.Fatalf("view: %v", v)
	}
	if st, _ := admin.do("POST", "/api/counterparties/passwords", map[string]any{"sessions": []string{"FXCUBIC_Q"}, "reason": "x"}); st != 400 {
		t.Fatalf("request without a writer: %d", st)
	}
}

func TestNewFIXPassword(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		p := NewFIXPassword()
		if len(p) != passwordLength || seen[p] {
			t.Fatalf("password %q", p)
		}
		for _, r := range p {
			if !strings.ContainsRune(passwordAlphabet, r) {
				t.Fatalf("letter %q", r)
			}
		}
		seen[p] = true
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
	other, _ := NewSealer("ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
	if _, err := (SecretOverlay{Base: base, Store: st, Sealer: other}).Secret("fix/fxcubic_q"); err == nil {
		t.Fatal("read with the wrong key")
	}
}
