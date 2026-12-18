// Package ha decides whether this bridge node is the active one.
//
// Exactly one node may be active: it listens for the Hub, sends orders to
// OKX and renews Cancel All After. A standby node keeps everything warm
// (instrument cache, OKX market data, logged-in order links) but does not
// listen on the FIX ports, so the Hub's host list fails over to the active
// node, and it never sends to OKX.
//
// Two electors: Static (role from config, moved by an operator; cannot
// prevent two active nodes) and Lease (a JetStream KV lease: one holder at a
// time, automatic promotion, and the holder fences itself before the lease
// can expire when it cannot renew).
package ha

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Role of a node.
type Role string

const (
	Active  Role = "active"
	Standby Role = "standby"
)

// Elector reports and changes this node's role.
type Elector interface {
	// Role is the current role.
	Role() Role
	// Changes delivers every role change (buffered; latest wins).
	Changes() <-chan Role
	// Run blocks until ctx ends (lease renewal for real electors).
	Run(ctx context.Context)
	// Since is when the current role started.
	Since() time.Time
	// Set is an operator request. Standby steps down; Active is honoured
	// only by electors that allow manual promotion. It reports a change.
	Set(Role) bool
	// Mode names the elector ("static" or "lease").
	Mode() string
}

// Static is an operator-driven elector.
type Static struct {
	mu      sync.Mutex
	role    Role
	since   time.Time
	changes chan Role
}

// NewStatic starts in role.
func NewStatic(role Role) (*Static, error) {
	if role != Active && role != Standby {
		return nil, fmt.Errorf("ha role must be active or standby, got %q", role)
	}
	return &Static{role: role, since: time.Now(), changes: make(chan Role, 1)}, nil
}

// Role implements Elector.
func (s *Static) Role() Role {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.role
}

// Since returns when the current role started.
func (s *Static) Since() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.since
}

// Changes implements Elector.
func (s *Static) Changes() <-chan Role { return s.changes }

// Mode implements Elector.
func (s *Static) Mode() string { return "static" }

// Run implements Elector (nothing to renew).
func (s *Static) Run(ctx context.Context) { <-ctx.Done() }

// Set changes the role (operator action). It reports whether it changed.
func (s *Static) Set(r Role) bool {
	s.mu.Lock()
	if s.role == r {
		s.mu.Unlock()
		return false
	}
	s.role, s.since = r, time.Now()
	s.mu.Unlock()
	for { // latest wins: replace any undelivered change
		select {
		case s.changes <- r:
			return true
		default:
			select {
			case <-s.changes:
			default:
			}
		}
	}
}
