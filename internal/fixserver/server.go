package fixserver

import (
	"fmt"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"log/slog"
	"sort"

	"github.com/quickfixgo/quickfix"
	filelog "github.com/quickfixgo/quickfix/log/file"
	"github.com/quickfixgo/quickfix/store/file"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

// Server owns the FIX acceptor.
type Server struct {
	acceptor *quickfix.Acceptor
	app      *app
}

// Options configure a Server.
type Options struct {
	Config   *config.Config
	Secrets  secrets.Store
	Logger   *slog.Logger
	Handlers map[string]Handler // by role; optional
	// MemoryStore uses an in-memory message store (tests only).
	MemoryStore bool
	// NullLog disables quickfix file logs (tests only).
	NullLog bool
	// Store overrides the message store (JetStream in lease mode).
	Store quickfix.MessageStoreFactory
	// AcceptLogon, when set, must return true for a Logon to be accepted
	// (a node still taking over refuses Logons).
	AcceptLogon func() bool
	// MsgLog records order messages for the console's Message Log (nil: off).
	MsgLog *msglog.Log
	// Symbols holds FXCubic's symbol names (nil: from the config).
	Symbols *SymbolMap
}

// New builds the acceptor. Session passwords are resolved from the secret
// store here, so a missing secret fails fast at startup.
func New(o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	settings, err := BuildSettings(o.Config)
	if err != nil {
		return nil, err
	}

	router := quickfix.NewMessageRouter()
	registered := map[string]bool{}
	for _, s := range o.Config.FIX.Sessions {
		bs := o.Config.FIX.BeginStringOf(s)
		if registered[bs] {
			continue
		}
		registered[bs] = true
		for _, h := range o.Handlers {
			if h != nil {
				h.Register(router, bs)
			}
		}
	}

	if o.Symbols == nil {
		o.Symbols = NewSymbolMap(o.Config.FIX.FXCubic.Symbols)
	}
	sessions := map[quickfix.SessionID]*sessionInfo{}
	for _, s := range o.Config.FIX.Sessions {
		pw, err := o.Secrets.Secret(s.PasswordRef)
		if err != nil {
			return nil, fmt.Errorf("%s session password: %w", s.Role, err)
		}
		id := quickfix.SessionID{BeginString: o.Config.FIX.BeginStringOf(s), SenderCompID: s.SenderCompID, TargetCompID: s.TargetCompID}
		sessions[id] = &sessionInfo{role: s.Role, password: pw, username: s.Username,
			dialect: Dialect{Name: s.Dialect, FXCubic: o.Config.FIX.FXCubic, HeartBtInt: o.Config.FIX.HeartBtInt, Symbols: o.Symbols}}
	}
	a := newApp(o.Logger, sessions, router)
	a.msgs = o.MsgLog
	a.acceptLogon = o.AcceptLogon
	for _, h := range o.Handlers {
		if ra, ok := h.(RoleAware); ok {
			ra.SetRoleLookup(a.role)
		}
		if sa, ok := h.(SessionsAware); ok {
			sa.SetSessions(a.sessionsOf)
		}
		if lo, ok := h.(LogoutObserver); ok {
			a.observers = append(a.observers, lo)
		}
		if da, ok := h.(DialectAware); ok {
			da.SetDialectLookup(a.dialect)
		}
		if lo, ok := h.(LogonObserver); ok {
			a.logons = append(a.logons, lo)
		}
	}

	var store quickfix.MessageStoreFactory
	if o.Store != nil {
		store = o.Store
	} else if o.MemoryStore {
		store = quickfix.NewMemoryStoreFactory()
	} else {
		store = file.NewStoreFactory(settings)
	}
	var logs quickfix.LogFactory
	if o.NullLog {
		logs = quickfix.NewNullLogFactory()
	} else {
		fl, err := filelog.NewLogFactory(settings)
		if err != nil {
			return nil, fmt.Errorf("fix log factory: %w", err)
		}
		// Message logs are kept for audit, with passwords masked.
		logs = redactingLogFactory{inner: fl}
	}
	acc, err := quickfix.NewAcceptor(a, store, settings, logs)
	if err != nil {
		return nil, fmt.Errorf("fix acceptor: %w", err)
	}
	return &Server{acceptor: acc, app: a}, nil
}

// Start opens the listening ports.
func (s *Server) Start() error { return s.acceptor.Start() }

// Stop logs out all sessions and closes the ports.
func (s *Server) Stop() { s.acceptor.Stop() }

// Status returns a snapshot of every session, sorted by role.
func (s *Server) Status() []SessionStatus {
	st := s.app.snapshot()
	sort.Slice(st, func(i, j int) bool { return st[i].Role < st[j].Role })
	return st
}

// SetLogon changes the username and password a session accepts at its next
// Logon (a session logged on now stays logged on). It returns false when no
// session has that TargetCompID.
func (s *Server) SetLogon(targetCompID, username, password string) bool {
	s.app.mu.Lock()
	defer s.app.mu.Unlock()
	found := false
	for id, si := range s.app.sessions {
		if id.TargetCompID == targetCompID {
			si.username, si.password, found = username, password, true
		}
	}
	return found
}
