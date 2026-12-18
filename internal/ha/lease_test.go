package ha

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
)

func js(t *testing.T, urls []string) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(urls[0], nats.MaxReconnects(-1), nats.ReconnectWait(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	j, _ := jetstream.New(nc)
	return j
}

func waitRole(t *testing.T, l *Lease, r Role, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		if l.Role() == r {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not become %s within %s", l.cfg.Node, r, within)
	return 0
}

func TestLeaseOneLeaderAndFailover(t *testing.T) {
	c := jstest.Start(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := LeaseConfig{Bucket: "lt", TTL: 1500 * time.Millisecond, Replicas: 1}
	cfg.Node = "a"
	a, err := NewLease(ctx, js(t, c.URLs()), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Node = "b"
	bnc, err := nats.Connect(c.URLs()[0])
	if err != nil {
		t.Fatal(err)
	}
	bjs, _ := jetstream.New(bnc)
	b, err := NewLease(ctx, bjs, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	actx, stopA := context.WithCancel(ctx)
	go a.Run(actx)
	waitRole(t, a, Active, 2*time.Second)
	go b.Run(ctx)
	time.Sleep(2 * cfg.TTL)
	if b.Role() != Standby || a.Role() != Active {
		t.Fatalf("two leaders or none: a=%s b=%s", a.Role(), b.Role())
	}
	if h := b.Holder(ctx); h != "a" {
		t.Fatalf("holder = %q", h)
	}

	// Manual step-down: b takes over and a stays out.
	a.Set(Standby)
	waitRole(t, b, Active, 3*cfg.TTL)
	if a.Role() != Standby {
		t.Fatal("a re-took the lease")
	}

	// b loses JetStream (crash or partition) without releasing: b fences
	// itself; a takes over only after the lease expires.
	stopA()
	go a.Run(ctx)
	time.Sleep(3 * cfg.TTL) // a's hold time after stepping down
	bnc.Close()
	start := time.Now()
	waitRole(t, b, Standby, cfg.TTL)
	fenced := time.Since(start)
	took := fenced + waitRole(t, a, Active, 3*cfg.TTL)
	if took < fenced {
		t.Fatalf("a became active (%s) before b fenced (%s)", took, fenced)
	}
	if took > 5*time.Second {
		t.Fatalf("failover took %s (target < 5 s)", took)
	}
}

// The leader fences itself when it cannot reach JetStream, before the lease
// can expire and another node takes it.
func TestLeaseFencesWithoutQuorum(t *testing.T) {
	c := jstest.Start(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ttl := 1200 * time.Millisecond
	a, err := NewLease(ctx, js(t, c.URLs()), LeaseConfig{Bucket: "lf", Node: "a", TTL: ttl, Replicas: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	go a.Run(ctx)
	waitRole(t, a, Active, 2*time.Second)
	c.Stop(0)
	if d := waitRole(t, a, Standby, ttl); d >= ttl {
		t.Fatalf("fenced after %s, not before the %s lease expiry", d, ttl)
	}
}
