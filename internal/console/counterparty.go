package console

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// OverlayFIXPasswords holds FIX session passwords made in the console,
// sealed with the console key, when the secret provider is env (no
// writable vault). With AWS Secrets Manager they go to the vault.
const OverlayFIXPasswords = "fix_passwords"

// SessionView is one FIX session as the Counterparties page shows it: the
// details the counterparty types into its LP settings.
type SessionView struct {
	Role         string `json:"role"`
	Dialect      string `json:"dialect"`
	FIXVersion   string `json:"fix_version"`
	Port         int    `json:"port"`
	SenderCompID string `json:"sender_comp_id"` // Nexus (their TargetCompID)
	TargetCompID string `json:"target_comp_id"` // the counterparty (their SenderCompID)
	Username     string `json:"username,omitempty"`
	LoggedOn     bool   `json:"logged_on"`
	LogonRejects int    `json:"logon_rejects"`
	Listening    bool   `json:"listening"`
}

// LinkLive is a session's live state.
type LinkLive struct {
	LoggedOn     bool `json:"logged_on"`
	LogonRejects int  `json:"logon_rejects"`
}

// PasswordRequest is the payload of a "password" change (from before
// passwords were made at once): which sessions get a new password.
type PasswordRequest struct {
	Sessions []string `json:"sessions"` // TargetCompIDs
}

// passwordLength: 24 characters from a 57-letter alphabet (about 140
// bits), safe in any FIX field and easy to read out on the phone: no 0/O,
// 1/l/I look-alikes.
const passwordLength = 24

const passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// NewFIXPassword returns a random session password.
func NewFIXPassword() string {
	out := make([]byte, 0, passwordLength)
	buf := make([]byte, 64)
	for len(out) < passwordLength {
		if _, err := rand.Read(buf); err != nil {
			panic(err)
		}
		for _, b := range buf {
			// Rejection sampling keeps every letter equally likely.
			if int(b) < 256-256%len(passwordAlphabet) && len(out) < passwordLength {
				out = append(out, passwordAlphabet[int(b)%len(passwordAlphabet)])
			}
		}
	}
	return string(out)
}

func (c *Console) counterparties(w http.ResponseWriter, r *http.Request, _ *caller) {
	cfg, err := c.baseConfig()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	live := c.o.Backend.LogonStatus()
	out := []SessionView{}
	for _, s := range cfg.FIX.Sessions {
		st, ok := live[s.TargetCompID]
		v := SessionView{Role: s.Role, Dialect: s.Dialect, FIXVersion: cfg.FIX.BeginStringOf(s), Port: s.Port,
			SenderCompID: s.SenderCompID, TargetCompID: s.TargetCompID, LoggedOn: st.LoggedOn, LogonRejects: st.LogonRejects, Listening: ok}
		if s.Dialect == config.DialectFXCubic {
			v.Username = s.Username
		}
		out = append(out, v)
	}
	all, _ := c.o.Store.Changes(r.Context(), ChangePending, 100)
	var pend []Change
	for _, ch := range all {
		if ch.Kind == "password" {
			pend = append(pend, ch)
		}
	}
	writeJSON(w, 200, map[string]any{"sessions": out, "ssl": cfg.FIX.TLS.Enabled, "can_set_passwords": c.o.SecretWriter != nil,
		"vault": c.o.VaultName, "pending": nonNil(pend)})
}

func (c *Console) passwordRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Sessions []string `json:"sessions"`
		Reason   string   `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	if c.o.SecretWriter == nil {
		fail(w, 400, "Passwords cannot be saved from the console on this server. Please contact technical support")
		return
	}
	cfg, err := c.baseConfig()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	refs, err := sessionRefs(cfg, in.Sessions)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	names := make([]string, 0, len(refs))
	for t := range refs {
		names = append(names, t)
	}
	sort.Strings(names)
	// Applied at once (agreed with the business): Nexus makes the
	// passwords, saves them and shows them to this admin only, once.
	pws, err := c.makePasswords(r.Context(), refs, names, fmt.Sprintf("console (%s: %s)", who.user.Username, in.Reason))
	details := map[string]any{"reason": in.Reason, "sessions": names} // never the passwords
	if err != nil {
		details["error"] = err.Error()
		c.audit(r, who, "", "", "fix.password.new", strings.Join(names, ", "), "failed", details)
		fail(w, 422, err.Error())
		return
	}
	c.audit(r, who, "", "", "fix.password.new", strings.Join(names, ", "), "ok", details)
	writeJSON(w, 200, map[string]any{"result": "new passwords made and saved; the counterparty must use them at its next logon (sessions logged on now stay connected)",
		"passwords": pws})
}

// sessionRefs maps the requested TargetCompIDs to their password references.
func sessionRefs(cfg *config.Config, sessions []string) (map[string]string, error) {
	refs := map[string]string{}
	for _, s := range cfg.FIX.Sessions {
		refs[s.TargetCompID] = s.PasswordRef
	}
	out := map[string]string{}
	for _, t := range sessions {
		ref, ok := refs[t]
		if !ok {
			return nil, fmt.Errorf("no FIX session with counterparty CompID %q", t)
		}
		out[t] = ref
	}
	if len(out) == 0 {
		return nil, errors.New("Select at least one session")
	}
	return out, nil
}

// makePasswords makes a password for each session, saves it in the vault
// and has the node use it. The passwords are returned to be shown once;
// they are kept nowhere else in the console.
func (c *Console) makePasswords(ctx context.Context, refs map[string]string, sessions []string, by string) (map[string]string, error) {
	if c.o.SecretWriter == nil {
		return nil, errors.New("Passwords cannot be saved from the console on this server")
	}
	pws := map[string]string{}
	var saved []string
	for _, t := range sessions {
		pw := NewFIXPassword()
		wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := c.o.SecretWriter.PutSecret(wctx, refs[t], pw)
		cancel()
		if err != nil {
			if len(saved) > 0 {
				// Those are in the vault: load them, so node and vault agree,
				// and say so; the caller asks again for the rest.
				_ = c.o.Backend.ReloadPasswords(by + " (partly saved)")
				return nil, fmt.Errorf("saving the password for %s: %w. New passwords for %s were saved and are in use; generate them again to view them",
					t, err, strings.Join(saved, ", "))
			}
			return nil, fmt.Errorf("saving the password for %s: %w", t, err)
		}
		pws[t] = pw
		saved = append(saved, t)
	}
	if err := c.o.Backend.ReloadPasswords(by); err != nil {
		return nil, fmt.Errorf("Saved, but this node could not load the new passwords (%v). Restart Nexus", err)
	}
	return pws, nil
}

// applyPasswords approves a "password" change requested before passwords
// were made at once (kept for changes still waiting from that time).
func (c *Console) applyPasswords(ctx context.Context, ch Change, by string) (string, map[string]string, error) {
	var req PasswordRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", nil, err
	}
	cfg, err := c.baseConfig()
	if err != nil {
		return "", nil, err
	}
	refs, err := sessionRefs(cfg, req.Sessions)
	if err != nil {
		return "", nil, err
	}
	pws, err := c.makePasswords(ctx, refs, req.Sessions, fmt.Sprintf("console change #%d (requested by %s, approved by %s)", ch.ID, ch.RequestedBy, by))
	if err != nil {
		return "", nil, err
	}
	return "new passwords made and saved; the counterparty must use them at its next logon (sessions logged on now stay connected)", pws, nil
}

// SecretOverlay is the secret store when the provider is env: FIX session
// passwords made in the console (sealed in the database, shared by the
// nodes) come first, everything else from Base. OKX keys always come from
// Base: the console never stores them.
type SecretOverlay struct {
	Base   secrets.Store
	Store  Store
	Sealer *Sealer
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
		_, err = s.Store.PutOverlay(ctx, OverlayFIXPasswords, doc, o.Version, "console", time.Now().UTC())
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}
