package fixserver

import (
	"crypto/subtle"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"log/slog"
	"sync"
	"time"

	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

const (
	tagMsgType   quickfix.Tag = 35
	tagUsername  quickfix.Tag = 553
	tagPassword  quickfix.Tag = 554
	msgTypeLogon              = "A"
)

// sessionInfo is what the application knows about each configured session.
type sessionInfo struct {
	role     string
	password string
	username string // expected Logon Username (553); "" = not checked
	dialect  Dialect
}

// Dialect is the counterparty's FIX flavour for one session.
type Dialect struct {
	Name       string // config.DialectOneZero or config.DialectFXCubic
	FXCubic    config.FXCubicFIX
	HeartBtInt int // seconds
	// Symbols holds the counterparty's symbol names (FXCubic sessions).
	Symbols *SymbolMap
}

// ToHub converts a symbol received on the session to the Hub symbol.
func (d Dialect) ToHub(sym string) string {
	if !d.IsFXCubic() {
		return sym
	}
	return d.Symbols.ToHub(sym)
}

// FromHub converts a Hub symbol to the name sent on the session.
func (d Dialect) FromHub(sym string) string {
	if !d.IsFXCubic() {
		return sym
	}
	return d.Symbols.FromHub(sym)
}

// resendWindow is FXCubicFIX.ResendWindow with its default.
func (d Dialect) resendWindow() time.Duration {
	w := d.FXCubic.ResendWindow.Duration
	switch {
	case w < 0:
		return 0
	case w == 0:
		return time.Duration(2*d.HeartBtInt+5) * time.Second
	}
	return w
}

// IsFXCubic reports whether the session speaks the FXCubic FIX API.
func (d Dialect) IsFXCubic() bool { return d.Name == config.DialectFXCubic }

// DialectAware is implemented by handlers whose messages differ by dialect.
type DialectAware interface {
	SetDialectLookup(func(quickfix.SessionID) Dialect)
}

// SessionStatus is a snapshot for the operations console.
type SessionStatus struct {
	Role         string    `json:"role"`
	SessionID    string    `json:"session_id"`
	LoggedOn     bool      `json:"logged_on"`
	LastChange   time.Time `json:"last_change"`
	LogonRejects int       `json:"logon_rejects"`
}

// Handler receives application messages for a role. Implementations come in
// later milestones (market data, order router); until then the router rejects
// every application message with BusinessMessageReject "unsupported".
type Handler interface {
	Register(r *quickfix.MessageRouter, beginString string)
}

// LogoutObserver is implemented by handlers that keep per-session state.
type LogoutObserver interface {
	OnLogout(quickfix.SessionID)
}

// LogonObserver is implemented by handlers that track logged-on sessions.
type LogonObserver interface {
	OnLogon(quickfix.SessionID)
}

// SessionsAware is implemented by handlers that send to every configured
// session of a role (drop copy).
type SessionsAware interface {
	SetSessions(func(role string) []quickfix.SessionID)
}

// RoleAware is implemented by handlers that need to know session roles.
type RoleAware interface {
	SetRoleLookup(func(quickfix.SessionID) string)
}

// app implements quickfix.Application.
type app struct {
	log       *slog.Logger
	observers []LogoutObserver
	logons    []LogonObserver
	sessions  map[quickfix.SessionID]*sessionInfo
	router    *quickfix.MessageRouter

	acceptLogon func() bool

	msgs *msglog.Log

	mu     sync.Mutex
	status map[quickfix.SessionID]*SessionStatus
	now    func() time.Time
}

func newApp(log *slog.Logger, sessions map[quickfix.SessionID]*sessionInfo, router *quickfix.MessageRouter) *app {
	a := &app{log: log, sessions: sessions, router: router, status: map[quickfix.SessionID]*SessionStatus{}, now: time.Now}
	for id, s := range sessions {
		a.status[id] = &SessionStatus{Role: s.role, SessionID: id.String()}
	}
	return a
}

func (a *app) OnCreate(id quickfix.SessionID) {
	a.log.Info("fix session created", "session", id.String())
}

func (a *app) OnLogon(id quickfix.SessionID) {
	a.setLoggedOn(id, true)
	a.log.Info("fix session logged on", "session", id.String(), "role", a.role(id))
	for _, o := range a.logons {
		o.OnLogon(id)
	}
}

func (a *app) OnLogout(id quickfix.SessionID) {
	a.setLoggedOn(id, false)
	a.log.Warn("fix session logged out", "session", id.String(), "role", a.role(id))
	for _, o := range a.observers {
		o.OnLogout(id)
	}
}

func (a *app) ToAdmin(msg *quickfix.Message, id quickfix.SessionID) {
	if a.msgs != nil {
		a.msgs.RecordFIX("out", id.String(), msg.String())
	}
}

func (a *app) ToApp(msg *quickfix.Message, id quickfix.SessionID) error {
	if a.msgs != nil {
		a.msgs.RecordFIX("out", id.String(), msg.String())
	}
	return nil
}

// FromAdmin authenticates Logon messages against the session's password
// (tag 554). The comparison is constant-time and the password is never logged.
func (a *app) FromAdmin(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if a.msgs != nil {
		a.msgs.RecordFIX("in", id.String(), msg.String())
	}
	mt, err := msg.Header.GetString(tagMsgType)
	if err != nil || mt != msgTypeLogon {
		return nil
	}
	s, ok := a.sessions[id]
	if !ok {
		return quickfix.RejectLogon{Text: "unknown session"}
	}
	if a.acceptLogon != nil && !a.acceptLogon() {
		a.log.Warn("fix logon refused: node is still taking over", "session", id.String())
		return quickfix.RejectLogon{Text: "LP not ready, retry"}
	}
	got, _ := msg.Body.GetString(tagPassword)
	user, _ := msg.Body.GetString(tagUsername)
	a.mu.Lock()
	wantUser, wantPw := s.username, s.password
	a.mu.Unlock()
	userOK := wantUser == "" || subtle.ConstantTimeCompare([]byte(user), []byte(wantUser)) == 1
	if subtle.ConstantTimeCompare([]byte(got), []byte(wantPw)) != 1 || !userOK {
		a.mu.Lock()
		if st := a.status[id]; st != nil {
			st.LogonRejects++
		}
		a.mu.Unlock()
		a.log.Warn("fix logon rejected: bad username or password", "session", id.String(), "role", s.role)
		return quickfix.RejectLogon{Text: "invalid credentials"}
	}
	return nil
}

func (a *app) FromApp(msg *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if a.msgs != nil {
		a.msgs.RecordFIX("in", id.String(), msg.String())
	}
	return a.router.Route(msg, id)
}

func (a *app) sessionsOf(role string) []quickfix.SessionID {
	var out []quickfix.SessionID
	for id, s := range a.sessions {
		if s.role == role {
			out = append(out, id)
		}
	}
	return out
}

func (a *app) dialect(id quickfix.SessionID) Dialect {
	if s, ok := a.sessions[id]; ok {
		return s.dialect
	}
	return Dialect{Name: config.DialectOneZero}
}

func (a *app) role(id quickfix.SessionID) string {
	if s, ok := a.sessions[id]; ok {
		return s.role
	}
	return ""
}

func (a *app) setLoggedOn(id quickfix.SessionID, on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.status[id]; st != nil {
		st.LoggedOn = on
		st.LastChange = a.now()
	}
}

func (a *app) snapshot() []SessionStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]SessionStatus, 0, len(a.status))
	for _, st := range a.status {
		out = append(out, *st)
	}
	return out
}
