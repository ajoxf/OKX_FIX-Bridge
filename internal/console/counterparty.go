package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// Overlay names for counterparty settings.
const (
	OverlayCounterparties = "counterparties"
	// OverlayFIXPasswords holds FIX session passwords set in the console,
	// sealed with the console key, when the secret provider is env (no
	// writable vault). With AWS Secrets Manager they go to the vault.
	OverlayFIXPasswords = "fix_passwords"
)

// CounterpartyOverlay holds FXCubic logon details and symbol names edited
// in the console. Passwords are not here: they are in the secret store.
type CounterpartyOverlay struct {
	FXCubic *FXCubicSettings `json:"fxcubic,omitempty"`
}

// FXCubicSettings are the FXCubic details a dealer can change.
type FXCubicSettings struct {
	// Username replaces the Logon Username (553) of every FXCubic session.
	Username string `json:"username"`
	// Symbols replaces fix.fxcubic.symbols (Hub symbol -> FXCubic's name).
	Symbols map[string]string `json:"symbols"`
}

// ApplyCounterparties applies ov to c.
func ApplyCounterparties(c *config.Config, ov CounterpartyOverlay) {
	if ov.FXCubic == nil {
		return
	}
	for i := range c.FIX.Sessions {
		if c.FIX.Sessions[i].Dialect == config.DialectFXCubic && ov.FXCubic.Username != "" {
			c.FIX.Sessions[i].Username = ov.FXCubic.Username
		}
	}
	m := map[string]string{}
	for h, n := range ov.FXCubic.Symbols {
		if n != "" && n != h {
			m[h] = n
		}
	}
	c.FIX.FXCubic.Symbols = m
}

// CounterpartyRequest is the payload of a "counterparty" change. Passwords
// are sealed with the console key and never shown again.
type CounterpartyRequest struct {
	Username string            `json:"username"`
	Symbols  map[string]string `json:"symbols"`
	// Passwords holds new passwords by TargetCompID, sealed; a session not
	// listed keeps its password.
	Passwords map[string]string `json:"passwords_sealed,omitempty"`
}

// CounterpartyView is what the Counterparties page shows.
type CounterpartyView struct {
	Configured  bool                `json:"configured"` // the config has FXCubic sessions
	Sessions    []CounterpartyLink  `json:"sessions"`
	Username    string              `json:"username"` // "" when not set yet
	Symbols     []CounterpartySym   `json:"symbols"`
	Version     int64               `json:"version"`
	Pending     []Change            `json:"pending"`
	CanSavePass bool                `json:"can_save_passwords"`
	Vault       string              `json:"vault"` // where passwords are kept
	Status      map[string]LinkLive `json:"status"`
}

// CounterpartyLink is one FXCubic session.
type CounterpartyLink struct {
	Role         string `json:"role"`
	FIXVersion   string `json:"fix_version"`
	Port         int    `json:"port"`
	SenderCompID string `json:"sender_comp_id"` // Nexus
	TargetCompID string `json:"target_comp_id"` // FXCubic
}

// LinkLive is a session's live state.
type LinkLive struct {
	LoggedOn     bool `json:"logged_on"`
	LogonRejects int  `json:"logon_rejects"`
}

// CounterpartySym is one instrument's name at FXCubic.
type CounterpartySym struct {
	Hub  string `json:"hub"`
	Name string `json:"name"` // FXCubic's name (the Hub symbol when the same)
}

func placeholder(s string) bool { return s == "" || strings.HasPrefix(s, "[") }

// validLogonText: what may go in Username (553) or Password (554).
func validLogonText(s string, max int) bool {
	if len(s) < 1 || len(s) > max {
		return false
	}
	for _, r := range s {
		if r > unicode.MaxASCII || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func fxcubicSessions(c *config.Config) []config.FIXSession {
	var out []config.FIXSession
	for _, s := range c.FIX.Sessions {
		if s.Dialect == config.DialectFXCubic {
			out = append(out, s)
		}
	}
	return out
}

// effectiveConfig is the config file with the console's accounts (as of
// start) and counterparty settings.
func (c *Console) effectiveConfig(ctx context.Context) (*config.Config, Overlay, error) {
	base, err := c.baseConfig()
	if err != nil {
		return nil, Overlay{}, err
	}
	o, err := c.o.Store.Overlay(ctx, OverlayCounterparties)
	if err != nil {
		return nil, Overlay{}, err
	}
	ov, err := decodeOverlay[CounterpartyOverlay](o)
	if err != nil {
		return nil, Overlay{}, err
	}
	ApplyCounterparties(base, ov)
	return base, o, nil
}

func (c *Console) counterparties(w http.ResponseWriter, r *http.Request, _ *caller) {
	cfg, o, err := c.effectiveConfig(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	v := CounterpartyView{Sessions: []CounterpartyLink{}, Symbols: []CounterpartySym{}, Version: o.Version,
		CanSavePass: c.o.SecretWriter != nil, Vault: c.o.VaultName, Status: map[string]LinkLive{}}
	for _, s := range fxcubicSessions(cfg) {
		v.Configured = true
		v.Sessions = append(v.Sessions, CounterpartyLink{Role: s.Role, FIXVersion: cfg.FIX.BeginStringOf(s), Port: s.Port,
			SenderCompID: s.SenderCompID, TargetCompID: s.TargetCompID})
		if !placeholder(s.Username) {
			v.Username = s.Username
		}
	}
	for _, in := range cfg.Instruments {
		n := cfg.FIX.FXCubic.Symbols[in.HubSymbol]
		if n == "" {
			n = in.HubSymbol
		}
		v.Symbols = append(v.Symbols, CounterpartySym{Hub: in.HubSymbol, Name: n})
	}
	if st := c.o.Backend.LogonStatus(); st != nil {
		v.Status = st
	}
	all, _ := c.o.Store.Changes(r.Context(), ChangePending, 100)
	for _, ch := range all {
		if ch.Kind == "counterparty" {
			v.Pending = append(v.Pending, publicChange(ch))
		}
	}
	v.Pending = nonNil(v.Pending)
	writeJSON(w, 200, v)
}

// checkCounterparty checks a request against the config.
func checkCounterparty(cfg *config.Config, username string, symbols map[string]string, passwords map[string]string) error {
	sess := fxcubicSessions(cfg)
	if len(sess) == 0 {
		return errors.New("this Nexus has no FXCubic sessions in its settings file")
	}
	if !validLogonText(username, 64) || placeholder(username) {
		return errors.New("username: 1 to 64 characters (letters, digits, punctuation), as FXCubic gave it")
	}
	hub := map[string]bool{}
	for _, in := range cfg.Instruments {
		hub[in.HubSymbol] = true
	}
	names := map[string]string{}
	for h, n := range symbols {
		n = strings.TrimSpace(n)
		if n != "" && n != h {
			names[h] = n
		}
	}
	if err := config.CheckSymbolNames(names, hub); err != nil {
		return fmt.Errorf("symbol names: %w", err)
	}
	known := map[string]bool{}
	for _, s := range sess {
		known[s.TargetCompID] = true
	}
	for t, pw := range passwords {
		if !known[t] {
			return fmt.Errorf("%s is not an FXCubic session", t)
		}
		if !validLogonText(pw, 128) {
			return fmt.Errorf("password for %s: 1 to 128 characters (letters, digits, punctuation)", t)
		}
	}
	return nil
}

func (c *Console) counterpartyRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Username    string            `json:"username"`
		Symbols     map[string]string `json:"symbols"`
		Passwords   map[string]string `json:"passwords"` // plain, by TargetCompID; "" = keep
		Reason      string            `json:"reason"`
		BaseVersion int64             `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "give a reason")
		return
	}
	pws := map[string]string{}
	for t, p := range in.Passwords {
		if p != "" {
			pws[t] = p
		}
	}
	if len(pws) > 0 && c.o.SecretWriter == nil {
		fail(w, 400, "this Nexus cannot save passwords from the console; ask your technical person")
		return
	}
	cfg, _, err := c.effectiveConfig(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	if err := checkCounterparty(cfg, in.Username, in.Symbols, pws); err != nil {
		fail(w, 400, err.Error())
		return
	}
	req := CounterpartyRequest{Username: in.Username, Symbols: map[string]string{}}
	for h, n := range in.Symbols {
		req.Symbols[h] = strings.TrimSpace(n)
	}
	if len(pws) > 0 {
		req.Passwords = map[string]string{}
		for t, p := range pws {
			req.Passwords[t] = c.o.Sealer.Seal(p)
		}
	}
	payload, _ := json.Marshal(req)
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "counterparty", Target: "FXCubic", Payload: payload,
		BaseVersion: in.BaseVersion, Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	changed := make([]string, 0, len(pws))
	for t := range pws {
		changed = append(changed, t)
	}
	sort.Strings(changed)
	c.audit(r, who, "", "", "change.request", fmt.Sprintf("#%d counterparty FXCubic", ch.ID), "ok",
		map[string]any{"reason": in.Reason, "username": in.Username, "symbols": req.Symbols, "new_passwords_for": changed})
	writeJSON(w, 200, publicChange(ch))
}

func (c *Console) applyCounterparty(ctx context.Context, ch Change, by string) (string, error) {
	var req CounterpartyRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", err
	}
	o, err := c.o.Store.Overlay(ctx, OverlayCounterparties)
	if err != nil {
		return "", err
	}
	if o.Version != ch.BaseVersion {
		return "", errors.New("FXCubic details were changed after this request was made; request again")
	}
	pws := map[string]string{}
	for t, sealed := range req.Passwords {
		p, err := c.o.Sealer.Open(sealed)
		if err != nil {
			return "", fmt.Errorf("password for %s cannot be read (console key changed?); request again", t)
		}
		pws[t] = p
	}
	base, err := c.baseConfig()
	if err != nil {
		return "", err
	}
	if err := checkCounterparty(base, req.Username, req.Symbols, pws); err != nil {
		return "", err
	}
	ov := CounterpartyOverlay{FXCubic: &FXCubicSettings{Username: req.Username, Symbols: req.Symbols}}
	ApplyCounterparties(base, ov)
	if err := base.Validate(); err != nil {
		return "", err
	}
	// Passwords first: if the vault refuses, nothing has changed.
	if len(pws) > 0 {
		if c.o.SecretWriter == nil {
			return "", errors.New("this Nexus cannot save passwords from the console")
		}
		refs := map[string]string{}
		for _, s := range fxcubicSessions(base) {
			refs[s.TargetCompID] = s.PasswordRef
		}
		targets := make([]string, 0, len(pws))
		for t := range pws {
			targets = append(targets, t)
		}
		sort.Strings(targets)
		for _, t := range targets {
			wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			err := c.o.SecretWriter.PutSecret(wctx, refs[t], pws[t])
			cancel()
			if err != nil {
				return "", fmt.Errorf("saving the password for %s: %w", t, err)
			}
		}
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlayCounterparties, doc, o.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	if err := c.o.Backend.ApplyCounterparties(fmt.Sprintf("console change #%d (requested by %s, approved by %s)", ch.ID, ch.RequestedBy, by)); err != nil {
		return "", fmt.Errorf("saved, but this node could not use the new details (%v); restart Nexus", err)
	}
	return "saved; FXCubic must use the new details at its next logon (sessions logged on now stay connected)", nil
}

// publicChange hides sealed passwords from the change list.
func publicChange(ch Change) Change {
	if ch.Kind != "counterparty" {
		return ch
	}
	var req CounterpartyRequest
	if json.Unmarshal(ch.Payload, &req) != nil {
		ch.Payload = json.RawMessage(`{}`)
		return ch
	}
	out := map[string]any{"username": req.Username, "symbols": req.Symbols}
	var set []string
	for t := range req.Passwords {
		set = append(set, t)
	}
	sort.Strings(set)
	out["new_passwords_for"] = nonNilS(set)
	ch.Payload, _ = json.Marshal(out)
	return ch
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// SecretOverlay is the secret store when the provider is env: FIX session
// passwords saved in the console (sealed in the database, shared by the
// nodes) come first, everything else from Base. OKX keys always come from
// Base: the console never stores them.
type SecretOverlay struct {
	Base   secrets.Store
	Store  Store
	Sealer *Sealer
	By     string // recorded as the overlay's writer
}

func (s SecretOverlay) sealed(ctx context.Context) (map[string]string, Overlay, error) {
	o, err := s.Store.Overlay(ctx, OverlayFIXPasswords)
	if err != nil {
		return nil, o, err
	}
	m, err := decodeOverlay[map[string]string](o)
	if m == nil {
		m = map[string]string{}
	}
	return m, o, err
}

// Secret implements secrets.Store.
func (s SecretOverlay) Secret(ref string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m, _, err := s.sealed(ctx)
	if err != nil {
		return "", fmt.Errorf("read passwords saved in the console: %w", err)
	}
	if v, ok := m[ref]; ok {
		p, err := s.Sealer.Open(v)
		if err != nil {
			return "", fmt.Errorf("password %s saved in the console cannot be read (console key changed?)", ref)
		}
		return p, nil
	}
	return s.Base.Secret(ref)
}

// OKX implements secrets.Store.
func (s SecretOverlay) OKX(ref string) (secrets.OKXCredentials, error) { return s.Base.OKX(ref) }

// PutSecret implements secrets.Writer.
func (s SecretOverlay) PutSecret(ctx context.Context, ref, value string) error {
	if value == "" {
		return errors.New("empty value")
	}
	for attempt := 0; attempt < 3; attempt++ {
		m, o, err := s.sealed(ctx)
		if err != nil {
			return err
		}
		m[ref] = s.Sealer.Seal(value)
		doc, _ := json.Marshal(m)
		by := s.By
		if by == "" {
			by = "console"
		}
		_, err = s.Store.PutOverlay(ctx, OverlayFIXPasswords, doc, o.Version, by, time.Now().UTC())
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}
