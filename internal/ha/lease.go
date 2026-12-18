package ha

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// LeaseConfig configures the JetStream lease elector.
type LeaseConfig struct {
	Bucket   string        // KV bucket, e.g. "okxbridge-uat-leader"
	Node     string        // this node's ID
	TTL      time.Duration // lease lifetime (default 3 s)
	Replicas int           // KV replicas (3 in production)
}

// Lease is a leader lease held in a JetStream KV bucket whose entries
// expire after TTL. The holder renews every TTL/6. If it cannot renew for
// TTL/2 it steps down at once (fencing): it stops trading before the lease
// can expire and another node can take it, as long as one round trip to
// JetStream takes less than TTL/2. A standby takes the lease only when the
// key is absent (expired or released).
type Lease struct {
	kv   jetstream.KeyValue
	cfg  LeaseConfig
	log  *slog.Logger
	now  func() time.Time
	mu   sync.Mutex
	role Role
	since,
	lastOK,
	holdUntil time.Time
	rev     uint64
	changes chan Role
}

const leaderKey = "leader"

// NewLease creates the bucket if needed. The node starts as standby.
func NewLease(ctx context.Context, js jetstream.JetStream, cfg LeaseConfig, log *slog.Logger) (*Lease, error) {
	if cfg.TTL == 0 {
		cfg.TTL = 3 * time.Second
	}
	if cfg.Replicas == 0 {
		cfg.Replicas = 3
	}
	if log == nil {
		log = slog.Default()
	}
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: cfg.Bucket, TTL: cfg.TTL, History: 1, Replicas: cfg.Replicas, Storage: jetstream.FileStorage,
	})
	if err != nil {
		return nil, err
	}
	return &Lease{kv: kv, cfg: cfg, log: log, now: time.Now, role: Standby, since: time.Now(), changes: make(chan Role, 1)}, nil
}

// Role implements Elector.
func (l *Lease) Role() Role { l.mu.Lock(); defer l.mu.Unlock(); return l.role }

// Since implements Elector.
func (l *Lease) Since() time.Time { l.mu.Lock(); defer l.mu.Unlock(); return l.since }

// Changes implements Elector.
func (l *Lease) Changes() <-chan Role { return l.changes }

// Mode implements Elector.
func (l *Lease) Mode() string { return "lease" }

// Holder returns the node holding the lease ("" if none).
func (l *Lease) Holder(ctx context.Context) string {
	e, err := l.kv.Get(ctx, leaderKey)
	if err != nil {
		return ""
	}
	return string(e.Value())
}

func (l *Lease) setRole(r Role) {
	l.mu.Lock()
	if l.role == r {
		l.mu.Unlock()
		return
	}
	l.role, l.since = r, l.now()
	l.mu.Unlock()
	for {
		select {
		case l.changes <- r:
			return
		default:
			select {
			case <-l.changes:
			default:
			}
		}
	}
}

// Set implements Elector: Standby releases the lease and stays out for
// 3 TTLs so another node takes over; Active is not accepted (promotion is
// automatic).
func (l *Lease) Set(r Role) bool {
	if r != Standby {
		return false
	}
	l.mu.Lock()
	wasActive, rev := l.role == Active, l.rev
	l.holdUntil = l.now().Add(3 * l.cfg.TTL)
	l.mu.Unlock()
	if !wasActive {
		return false
	}
	l.setRole(Standby) // fence first
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := l.kv.Delete(ctx, leaderKey, jetstream.LastRevision(rev)); err != nil {
		l.log.Warn("lease release failed; it expires on its own", "err", err)
	}
	return true
}

// Run implements Elector.
func (l *Lease) Run(ctx context.Context) {
	t := time.NewTicker(l.cfg.TTL / 6)
	defer t.Stop()
	l.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			// Release on clean shutdown so a standby takes over at once.
			if l.Role() == Active {
				l.setRole(Standby)
				dctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = l.kv.Delete(dctx, leaderKey, jetstream.LastRevision(l.rev))
				cancel()
			}
			return
		case <-t.C:
			l.tick(ctx)
		}
	}
}

func (l *Lease) tick(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, l.cfg.TTL/4)
	defer cancel()
	now := l.now()
	l.mu.Lock()
	role, rev, lastOK, hold := l.role, l.rev, l.lastOK, l.holdUntil
	l.mu.Unlock()

	if role == Active {
		nrev, err := l.kv.Update(rctx, leaderKey, []byte(l.cfg.Node), rev)
		if err == nil {
			l.mu.Lock()
			l.rev, l.lastOK = nrev, l.now()
			l.mu.Unlock()
			return
		}
		var apiErr *jetstream.APIError
		lost := errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
		if lost || now.Sub(lastOK) >= l.cfg.TTL/2 {
			l.log.Error("LEADER LEASE LOST: fencing this node", "node", l.cfg.Node, "err", err, "since_renewal", now.Sub(lastOK))
			l.setRole(Standby)
		}
		return
	}
	if now.Before(hold) {
		return
	}
	nrev, err := l.kv.Create(rctx, leaderKey, []byte(l.cfg.Node))
	if err != nil {
		return // held by another node, or no quorum
	}
	l.mu.Lock()
	l.rev, l.lastOK = nrev, l.now()
	l.mu.Unlock()
	l.log.Warn("leader lease acquired", "node", l.cfg.Node)
	l.setRole(Active)
}
