// Package console is the operations console: logins with an authenticator
// code, roles, the audit log, change requests with approval, settings
// overlays, and the HTTP API and web pages dealers and admins use.
package console

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"
)

// Roles, lowest to highest.
const (
	RoleViewer = "viewer"
	RoleDealer = "dealer"
	RoleRisk   = "risk"
	RoleAdmin  = "admin"
)

// Roles lists the valid roles.
var Roles = []string{RoleViewer, RoleDealer, RoleRisk, RoleAdmin}

// ValidRole reports whether r is a role.
func ValidRole(r string) bool {
	for _, x := range Roles {
		if x == r {
			return true
		}
	}
	return false
}

// User is a console user. Secrets (hash, sealed TOTP key) never leave the
// server: the JSON form omits them.
type User struct {
	ID           int64      `json:"id"`
	Username     string     `json:"username"`
	Role         string     `json:"role"`
	PwHash       string     `json:"-"`
	TOTPSecret   string     `json:"-"` // sealed; "" = not enrolled
	TOTPLastStep int64      `json:"-"`
	MustChange   bool       `json:"must_change"`
	Failed       int        `json:"failed_logins"`
	LockedUntil  *time.Time `json:"locked_until,omitempty"`
	Disabled     bool       `json:"disabled"`
	CreatedAt    time.Time  `json:"created_at"`
	CreatedBy    string     `json:"created_by"`
	LastLogin    *time.Time `json:"last_login,omitempty"`
}

// Enrolled reports whether the user has an authenticator set up.
func (u User) Enrolled() bool { return u.TOTPSecret != "" }

// Session is a login session (the token itself is only in the cookie).
type Session struct {
	TokenHash []byte
	UserID    int64
	CSRF      string
	SetupOnly bool // password change + authenticator setup only
	CreatedAt time.Time
	LastSeen  time.Time
	ExpiresAt time.Time
	IP        string
}

// AuditEntry is one audit record.
type AuditEntry struct {
	ID       int64           `json:"id"`
	At       time.Time       `json:"at"`
	Username string          `json:"username"`
	Role     string          `json:"role"`
	Action   string          `json:"action"`
	Target   string          `json:"target"`
	Outcome  string          `json:"outcome"` // ok, denied, failed
	Details  json.RawMessage `json:"details,omitempty"`
	IP       string          `json:"ip"`
	Node     string          `json:"node"`
}

// Change statuses.
const (
	ChangePending  = "pending"
	ChangeApplied  = "applied"
	ChangeRejected = "rejected"
	ChangeFailed   = "failed"
)

// Change is a requested settings change awaiting approval.
type Change struct {
	ID          int64           `json:"id"`
	Kind        string          `json:"kind"` // "risk", "account"
	Target      string          `json:"target"`
	Payload     json.RawMessage `json:"payload"`
	BaseVersion int64           `json:"base_version"`
	Status      string          `json:"status"`
	RequestedBy string          `json:"requested_by"`
	RequestedAt time.Time       `json:"requested_at"`
	Reason      string          `json:"reason"`
	DecidedBy   string          `json:"decided_by,omitempty"`
	DecidedAt   *time.Time      `json:"decided_at,omitempty"`
	Note        string          `json:"note,omitempty"`
}

// Overlay is a stored settings document.
type Overlay struct {
	Name      string          `json:"name"`
	Doc       json.RawMessage `json:"doc"`
	Version   int64           `json:"version"`
	UpdatedAt time.Time       `json:"updated_at"`
	UpdatedBy string          `json:"updated_by"`
}

// Errors.
var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
	ErrConflict = errors.New("changed by someone else; reload and try again")
)

// Store keeps console state. Production uses Postgres (shared by the
// nodes); MemStore is for development and tests.
type Store interface {
	CreateUser(ctx context.Context, u User) (User, error)
	UserByName(ctx context.Context, name string) (User, error)
	UserByID(ctx context.Context, id int64) (User, error)
	Users(ctx context.Context) ([]User, error)
	// UpdateUser writes every mutable field of u (by ID).
	UpdateUser(ctx context.Context, u User) error
	CountAdmins(ctx context.Context) (int, error)

	CreateSession(ctx context.Context, s Session) error
	SessionByHash(ctx context.Context, h []byte) (Session, error)
	TouchSession(ctx context.Context, h []byte, at time.Time) error
	DeleteSession(ctx context.Context, h []byte) error
	DeleteUserSessions(ctx context.Context, userID int64) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) error

	AppendAudit(ctx context.Context, e AuditEntry) error
	// Audit returns entries newest first, before id beforeID (0 = newest).
	Audit(ctx context.Context, beforeID int64, limit int) ([]AuditEntry, error)

	CreateChange(ctx context.Context, c Change) (Change, error)
	Change(ctx context.Context, id int64) (Change, error)
	Changes(ctx context.Context, status string, limit int) ([]Change, error)
	// DecideChange moves a pending change to status; ErrConflict if it is
	// no longer pending.
	DecideChange(ctx context.Context, id int64, status, by, note string, at time.Time) error

	Overlay(ctx context.Context, name string) (Overlay, error) // zero Version if none
	// PutOverlay stores doc if the stored version is still base; ErrConflict
	// otherwise.
	PutOverlay(ctx context.Context, name string, doc json.RawMessage, base int64, by string, at time.Time) (Overlay, error)
}

// MemStore is an in-memory Store (development and tests only: everything
// is lost on restart).
type MemStore struct {
	mu       sync.Mutex
	users    map[int64]User
	nextUser int64
	sessions map[string]Session
	audit    []AuditEntry
	changes  map[int64]Change
	nextChg  int64
	overlays map[string]Overlay
}

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore {
	return &MemStore{users: map[int64]User{}, sessions: map[string]Session{}, changes: map[int64]Change{}, overlays: map[string]Overlay{}}
}

func (m *MemStore) CreateUser(_ context.Context, u User) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.users {
		if x.Username == u.Username {
			return User{}, ErrExists
		}
	}
	m.nextUser++
	u.ID = m.nextUser
	m.users[u.ID] = u
	return u, nil
}

func (m *MemStore) UserByName(_ context.Context, name string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u.Username == name {
			return u, nil
		}
	}
	return User{}, ErrNotFound
}

func (m *MemStore) UserByID(_ context.Context, id int64) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}

func (m *MemStore) Users(context.Context) ([]User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]User, 0, len(m.users))
	for _, u := range m.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out, nil
}

func (m *MemStore) UpdateUser(_ context.Context, u User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[u.ID]; !ok {
		return ErrNotFound
	}
	m.users[u.ID] = u
	return nil
}

func (m *MemStore) CountAdmins(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, u := range m.users {
		if u.Role == RoleAdmin && !u.Disabled {
			n++
		}
	}
	return n, nil
}

func (m *MemStore) CreateSession(_ context.Context, s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[string(s.TokenHash)] = s
	return nil
}

func (m *MemStore) SessionByHash(_ context.Context, h []byte) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[string(h)]
	if !ok {
		return Session{}, ErrNotFound
	}
	return s, nil
}

func (m *MemStore) TouchSession(_ context.Context, h []byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[string(h)]; ok {
		s.LastSeen = at
		m.sessions[string(h)] = s
	}
	return nil
}

func (m *MemStore) DeleteSession(_ context.Context, h []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, string(h))
	return nil
}

func (m *MemStore) DeleteUserSessions(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, s := range m.sessions {
		if s.UserID == id {
			delete(m.sessions, k)
		}
	}
	return nil
}

func (m *MemStore) DeleteExpiredSessions(_ context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, s := range m.sessions {
		if !now.Before(s.ExpiresAt) {
			delete(m.sessions, k)
		}
	}
	return nil
}

func (m *MemStore) AppendAudit(_ context.Context, e AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.ID = int64(len(m.audit) + 1)
	m.audit = append(m.audit, e)
	return nil
}

func (m *MemStore) Audit(_ context.Context, before int64, limit int) ([]AuditEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AuditEntry
	for i := len(m.audit) - 1; i >= 0 && len(out) < limit; i-- {
		if before == 0 || m.audit[i].ID < before {
			out = append(out, m.audit[i])
		}
	}
	return out, nil
}

func (m *MemStore) CreateChange(_ context.Context, c Change) (Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextChg++
	c.ID = m.nextChg
	m.changes[c.ID] = c
	return c, nil
}

func (m *MemStore) Change(_ context.Context, id int64) (Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.changes[id]
	if !ok {
		return Change{}, ErrNotFound
	}
	return c, nil
}

func (m *MemStore) Changes(_ context.Context, status string, limit int) ([]Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Change
	for _, c := range m.changes {
		if status == "" || c.Status == status {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemStore) DecideChange(_ context.Context, id int64, status, by, note string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.changes[id]
	if !ok {
		return ErrNotFound
	}
	if c.Status != ChangePending {
		return ErrConflict
	}
	c.Status, c.DecidedBy, c.Note = status, by, note
	c.DecidedAt = &at
	m.changes[id] = c
	return nil
}

func (m *MemStore) Overlay(_ context.Context, name string) (Overlay, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.overlays[name]
	if !ok {
		return Overlay{Name: name}, nil
	}
	return o, nil
}

func (m *MemStore) PutOverlay(_ context.Context, name string, doc json.RawMessage, base int64, by string, at time.Time) (Overlay, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.overlays[name].Version != base {
		return Overlay{}, ErrConflict
	}
	o := Overlay{Name: name, Doc: doc, Version: base + 1, UpdatedAt: at, UpdatedBy: by}
	m.overlays[name] = o
	return o, nil
}
