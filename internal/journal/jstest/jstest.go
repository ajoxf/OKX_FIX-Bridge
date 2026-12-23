// Package jstest runs embedded NATS JetStream servers for tests: a single
// node, or a 3-node cluster whose nodes can be stopped to test failover and
// partitions.
package jstest

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// T is what the helpers need from a test (satisfied by *testing.T); the
// load test provides its own.
type T interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	TempDir() string
	Cleanup(func())
}

// Cluster is a set of embedded JetStream servers.
type Cluster struct {
	t       T
	opts    []*server.Options
	Servers []*server.Server
}

func freePort(t T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Start runs n servers (1 = standalone, 3 = cluster) and waits until
// JetStream has a leader. Servers stop when the test ends.
func Start(t T, n int) *Cluster { t.Helper(); return StartWith(t, n, nil) }

// StartWith is Start with each server's options changed by mod (e.g. a
// small JetStreamMaxStore to simulate a full disk).
func StartWith(t T, n int, mod func(*server.Options)) *Cluster {
	t.Helper()
	c := &Cluster{t: t}
	clusterPorts := make([]int, n)
	for i := range clusterPorts {
		clusterPorts[i] = freePort(t)
	}
	for i := 0; i < n; i++ {
		o := &server.Options{
			ServerName: fmt.Sprintf("js%d", i), Host: "127.0.0.1", Port: freePort(t),
			JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
		}
		if n > 1 {
			o.Cluster = server.ClusterOpts{Name: "jstest", Host: "127.0.0.1", Port: clusterPorts[i]}
			for j := 0; j < n; j++ {
				if j != i {
					u, _ := url.Parse(fmt.Sprintf("nats://127.0.0.1:%d", clusterPorts[j]))
					o.Routes = append(o.Routes, u)
				}
			}
		}
		if mod != nil {
			mod(o)
		}
		c.opts = append(c.opts, o)
	}
	for i := range c.opts {
		c.startServer(i)
	}
	t.Cleanup(c.Shutdown)
	c.WaitReady(n)
	return c
}

func (c *Cluster) startServer(i int) {
	s, err := server.NewServer(c.opts[i])
	if err != nil {
		c.t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(30 * time.Second) {
		c.t.Fatalf("nats server %d not ready", i)
	}
	if i < len(c.Servers) {
		c.Servers[i] = s
	} else {
		c.Servers = append(c.Servers, s)
	}
}

// WaitReady waits until a stream with the given replica count can be
// created (the JetStream meta leader is elected and enough peers are up).
func (c *Cluster) WaitReady(replicas int) {
	c.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		last = tryStream(c.URLs(), replicas)
		if last == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.t.Fatalf("jetstream not ready: %v", last)
}

func tryStream(urls []string, replicas int) error {
	nc, err := nats.Connect(strings.Join(urls, ","), nats.Timeout(time.Second))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	name := fmt.Sprintf("READY_%d", time.Now().UnixNano())
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: []string{"ready." + name}, Replicas: replicas, Storage: jetstream.MemoryStorage}); err != nil {
		return err
	}
	return js.DeleteStream(ctx, name)
}

// URLs returns the client URLs of the running servers.
func (c *Cluster) URLs() []string {
	var out []string
	for i, s := range c.Servers {
		if s != nil && s.Running() {
			out = append(out, fmt.Sprintf("nats://127.0.0.1:%d", c.opts[i].Port))
		}
	}
	return out
}

// AllURLs returns every server's client URL, running or not.
func (c *Cluster) AllURLs() []string {
	var out []string
	for _, o := range c.opts {
		out = append(out, fmt.Sprintf("nats://127.0.0.1:%d", o.Port))
	}
	return out
}

// Stop stops server i (its data stays; Restart brings it back).
func (c *Cluster) Stop(i int) {
	c.Servers[i].Shutdown()
	c.Servers[i].WaitForShutdown()
}

// Restart starts a stopped server i again with the same data.
func (c *Cluster) Restart(i int) { c.startServer(i) }

// Shutdown stops every server.
func (c *Cluster) Shutdown() {
	for _, s := range c.Servers {
		if s != nil {
			s.Shutdown()
			s.WaitForShutdown()
		}
	}
}
