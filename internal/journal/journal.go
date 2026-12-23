// Package journal is the bridge's write-ahead journal on NATS JetStream.
//
// Every Hub request (with the bridge's decision), every OKX order event and
// every report to the Hub is appended here, and the append is acknowledged
// by a majority of the JetStream cluster (R3 stream) before the bridge acts
// on it or reports it. A node that becomes active replays the journal to
// rebuild order state, then reconciles with OKX, then accepts orders.
package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Config for the journal.
type Config struct {
	URLs     []string      // NATS servers of the JetStream cluster
	Prefix   string        // subject / bucket prefix, e.g. "okxbridge-uat"
	Replicas int           // stream replicas (3 in production)
	MaxAge   time.Duration // retention (default 72 h)
	Timeout  time.Duration // per append (default 2 s)
	Node     string        // this node's ID, recorded on every entry
}

// Record is one journal entry.
type Record struct {
	Kind string          `json:"k"`
	Node string          `json:"n"`
	Time time.Time       `json:"t"`
	Data json.RawMessage `json:"d"`
}

// Journal appends to and replays the journal stream.
type Journal struct {
	cfg    Config
	nc     *nats.Conn
	js     jetstream.JetStream
	stream string
	log    *slog.Logger
}

// ErrUnavailable wraps failures to reach a JetStream majority.
var ErrUnavailable = errors.New("journal unavailable")

// Connect connects and creates (or updates) the journal stream.
func Connect(ctx context.Context, cfg Config, log *slog.Logger) (*Journal, error) {
	if len(cfg.URLs) == 0 {
		return nil, errors.New("journal: no NATS URLs")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "okxbridge"
	}
	if cfg.Replicas == 0 {
		cfg.Replicas = 3
	}
	if cfg.MaxAge == 0 {
		cfg.MaxAge = 72 * time.Hour
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	nc, err := nats.Connect(strings.Join(cfg.URLs, ","), nats.Name("nexus-fix-bridge "+cfg.Node),
		nats.MaxReconnects(-1), nats.ReconnectWait(250*time.Millisecond), nats.Timeout(2*time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) { log.Warn("journal: nats disconnected", "err", err) }),
		nats.ReconnectHandler(func(c *nats.Conn) { log.Info("journal: nats reconnected", "url", c.ConnectedUrl()) }))
	if err != nil {
		return nil, fmt.Errorf("%w: connect: %v", ErrUnavailable, err)
	}
	js, err := jetstream.New(nc, jetstream.WithPublishAsyncMaxPending(8192))
	if err != nil {
		nc.Close()
		return nil, err
	}
	j := &Journal{cfg: cfg, nc: nc, js: js, stream: streamName(cfg.Prefix), log: log}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = js.CreateOrUpdateStream(sctx, jetstream.StreamConfig{
		Name: j.stream, Subjects: []string{cfg.Prefix + ".j.>"},
		Storage: jetstream.FileStorage, Replicas: cfg.Replicas, MaxAge: cfg.MaxAge,
		Discard: jetstream.DiscardOld, Duplicates: 2 * time.Minute,
	})
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("%w: create stream %s: %v", ErrUnavailable, j.stream, err)
	}
	return j, nil
}

func streamName(prefix string) string {
	r := strings.NewReplacer(".", "_", "-", "_", " ", "_")
	return strings.ToUpper(r.Replace(prefix)) + "_JOURNAL"
}

// JetStream exposes the context for other users of the cluster (leases,
// FIX store, projector).
func (j *Journal) JetStream() jetstream.JetStream { return j.js }

// Prefix returns the subject / bucket prefix.
func (j *Journal) Prefix() string { return j.cfg.Prefix }

// Stream returns the journal stream name.
func (j *Journal) Stream() string { return j.stream }

// Replicas returns the configured replica count.
func (j *Journal) Replicas() int { return j.cfg.Replicas }

// Close closes the connection.
func (j *Journal) Close() { j.nc.Close() }

// Append writes one entry and waits for the cluster's acknowledgement
// (stored on a majority for an R3 stream). It returns the stream sequence.
func (j *Journal) Append(kind string, v any) (uint64, error) {
	d, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	b, err := json.Marshal(Record{Kind: kind, Node: j.cfg.Node, Time: time.Now().UTC(), Data: d})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), j.cfg.Timeout)
	defer cancel()
	ack, err := j.js.Publish(ctx, j.cfg.Prefix+".j."+kind, b)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return ack.Sequence, nil
}

// Ack is the outcome of an asynchronous append. Wait may be called more
// than once; the first outcome is kept. Not safe for concurrent use.
type Ack struct {
	f       jetstream.PubAckFuture
	timeout time.Duration
	done    bool
	seq     uint64
	err     error
}

// Wait blocks until the cluster acknowledges (or refuses) the entry.
func (a *Ack) Wait() (uint64, error) {
	if a.done {
		return a.seq, a.err
	}
	t := time.NewTimer(a.timeout)
	defer t.Stop()
	select {
	case pa := <-a.f.Ok():
		a.seq = pa.Sequence
	case err := <-a.f.Err():
		a.err = fmt.Errorf("%w: %v", ErrUnavailable, err)
	case <-t.C:
		a.err = fmt.Errorf("%w: no acknowledgement within %s", ErrUnavailable, a.timeout)
	}
	a.done = true
	return a.seq, a.err
}

// KindBatch is a journal message that carries several records (group
// commit). Replay and Decode expand it; readers never see it.
const KindBatch = "batch"

// Item is one record of a batch.
type Item struct {
	Kind string
	Data json.RawMessage
}

// Decode returns the records in one journal message, expanding a batch.
func Decode(data []byte) ([]Record, error) {
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if r.Kind != KindBatch {
		return []Record{r}, nil
	}
	var rs []Record
	if err := json.Unmarshal(r.Data, &rs); err != nil {
		return nil, err
	}
	return rs, nil
}

// AppendBatchAsync publishes several records as one message, so they are
// stored atomically with one acknowledgement. The caller must Wait.
func (j *Journal) AppendBatchAsync(items []Item) (*Ack, error) {
	now := time.Now().UTC()
	rs := make([]Record, len(items))
	for i, it := range items {
		rs[i] = Record{Kind: it.Kind, Node: j.cfg.Node, Time: now, Data: it.Data}
	}
	d, err := json.Marshal(rs)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(Record{Kind: KindBatch, Node: j.cfg.Node, Time: now, Data: d})
	if err != nil {
		return nil, err
	}
	f, err := j.js.PublishAsync(j.cfg.Prefix+".j."+KindBatch, b)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return &Ack{f: f, timeout: j.cfg.Timeout}, nil
}

// AppendAsync publishes an entry without waiting. Entries from one Journal
// are stored in publish order. The caller must Wait for the Ack before
// acting on the entry (group commit: many entries, one round trip).
func (j *Journal) AppendAsync(kind string, v any) (*Ack, error) {
	d, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(Record{Kind: kind, Node: j.cfg.Node, Time: time.Now().UTC(), Data: d})
	if err != nil {
		return nil, err
	}
	f, err := j.js.PublishAsync(j.cfg.Prefix+".j."+kind, b)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return &Ack{f: f, timeout: j.cfg.Timeout}, nil
}

// Replay calls fn for every entry from the start of the journal up to the
// last entry at the time of the call, in order.
func (j *Journal) Replay(ctx context.Context, fn func(seq uint64, r Record) error) (int, error) {
	s, err := j.js.Stream(ctx, j.stream)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	last := info.State.LastSeq
	if info.State.Msgs == 0 || last == 0 {
		return 0, nil
	}
	c, err := s.CreateConsumer(ctx, jetstream.ConsumerConfig{
		DeliverPolicy: jetstream.DeliverAllPolicy, AckPolicy: jetstream.AckNonePolicy,
		InactiveThreshold: time.Minute, MemoryStorage: true, Replicas: 1,
	})
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.DeleteConsumer(dctx, c.CachedInfo().Name)
	}()
	n := 0
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		batch, err := c.Fetch(1000, jetstream.FetchMaxWait(2*time.Second))
		if err != nil {
			return n, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		got := 0
		for m := range batch.Messages() {
			got++
			md, err := m.Metadata()
			if err != nil {
				return n, err
			}
			rs, err := Decode(m.Data())
			if err != nil {
				return n, fmt.Errorf("journal entry %d: %w", md.Sequence.Stream, err)
			}
			for _, r := range rs {
				if err := fn(md.Sequence.Stream, r); err != nil {
					return n, err
				}
				n++
			}
			if md.Sequence.Stream >= last {
				return n, nil
			}
		}
		if err := batch.Error(); err != nil {
			return n, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if got == 0 {
			// Messages up to last were deleted by retention meanwhile.
			return n, nil
		}
	}
}
