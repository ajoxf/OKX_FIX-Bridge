// Package fixstore is a quickfixgo MessageStore on NATS JetStream, shared by
// every bridge node, so the node that takes over after a failover continues
// the FIX sessions with the right sequence numbers and can answer the Hub's
// ResendRequests.
//
// Two modes:
//   - Full (Trade, DropCopy): sequence numbers and every sent message are
//     written to JetStream synchronously, before the message goes out.
//   - Checkpoint (Quote): sequence numbers are saved every 200 ms and no
//     message bodies are kept (market data is never resent; quickfix answers
//     a ResendRequest with a gap fill). On load the sender number jumps
//     forward by CheckpointJump so it is never reused; the Hub detects the
//     gap and asks for a resend, which is gap-filled.
package fixstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/quickfixgo/quickfix"
)

// Mode of a session's store.
type Mode int

const (
	Full Mode = iota
	Checkpoint
)

// CheckpointJump is how far a checkpointed sender sequence number moves
// forward on load (more than can be sent between two checkpoints).
const CheckpointJump = 10000

// Factory creates stores. ModeOf picks the mode per session.
type Factory struct {
	js      jetstream.JetStream
	kv      jetstream.KeyValue
	stream  string
	prefix  string
	timeout time.Duration
	ModeOf  func(quickfix.SessionID) Mode
}

// NewFactory creates the KV bucket and message stream if needed.
func NewFactory(ctx context.Context, js jetstream.JetStream, prefix string, replicas int, modeOf func(quickfix.SessionID) Mode) (*Factory, error) {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: prefix + "-fixseq", History: 1, Replicas: replicas, Storage: jetstream.FileStorage,
	})
	if err != nil {
		return nil, fmt.Errorf("fix seq bucket: %w", err)
	}
	stream := strings.ToUpper(token(prefix)) + "_FIXMSG"
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: stream, Subjects: []string{prefix + ".fixmsg.>"}, Storage: jetstream.FileStorage,
		Replicas: replicas, MaxMsgsPerSubject: 1, MaxAge: 7 * 24 * time.Hour,
	})
	if err != nil {
		return nil, fmt.Errorf("fix message stream: %w", err)
	}
	if modeOf == nil {
		modeOf = func(quickfix.SessionID) Mode { return Full }
	}
	return &Factory{js: js, kv: kv, stream: stream, prefix: prefix, timeout: 2 * time.Second, ModeOf: modeOf}, nil
}

// token makes s safe as one NATS subject token / KV key part.
func token(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Create implements quickfix.MessageStoreFactory.
func (f *Factory) Create(id quickfix.SessionID) (quickfix.MessageStore, error) {
	s := &store{f: f, key: token(id.String()), mode: f.ModeOf(id)}
	if err := s.Refresh(); err != nil {
		return nil, err
	}
	if s.mode == Checkpoint {
		s.sender += CheckpointJump
		if err := s.saveSeqs(); err != nil {
			return nil, err
		}
		s.stop = make(chan struct{})
		s.done = make(chan struct{})
		go s.checkpointLoop()
	}
	return s, nil
}

type store struct {
	f    *Factory
	key  string
	mode Mode

	mu             sync.Mutex
	sender, target int
	created        time.Time
	dirty          bool
	stop, done     chan struct{}
	closeOnce      sync.Once
}

func (s *store) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.f.timeout)
}

func (s *store) getInt(k string, def int) (int, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	e, err := s.f.kv.Get(ctx, s.key+"."+k)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return def, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(e.Value()))
}

func (s *store) put(k, v string) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.f.kv.Put(ctx, s.key+"."+k, []byte(v))
	return err
}

func (s *store) saveSeqs() error {
	if err := s.put("s", strconv.Itoa(s.sender)); err != nil {
		return err
	}
	return s.put("t", strconv.Itoa(s.target))
}

func (s *store) checkpointLoop() {
	defer close(s.done)
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			s.flush()
			return
		case <-t.C:
			s.flush()
		}
	}
}

func (s *store) flush() {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	snd, tgt := s.sender, s.target
	s.dirty = false
	s.mu.Unlock()
	if err := s.put("s", strconv.Itoa(snd)); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return
	}
	_ = s.put("t", strconv.Itoa(tgt))
}

// persist saves a changed sequence number: synchronously in Full mode,
// at the next checkpoint otherwise.
func (s *store) persist(k string, v int) error {
	if s.mode == Checkpoint {
		s.dirty = true
		return nil
	}
	return s.put(k, strconv.Itoa(v))
}

func (s *store) NextSenderMsgSeqNum() int { s.mu.Lock(); defer s.mu.Unlock(); return s.sender }
func (s *store) NextTargetMsgSeqNum() int { s.mu.Lock(); defer s.mu.Unlock(); return s.target }

func (s *store) IncrNextSenderMsgSeqNum() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sender++
	return s.persist("s", s.sender)
}

func (s *store) IncrNextTargetMsgSeqNum() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target++
	return s.persist("t", s.target)
}

func (s *store) SetNextSenderMsgSeqNum(n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sender = n
	return s.persist("s", n)
}

func (s *store) SetNextTargetMsgSeqNum(n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target = n
	return s.persist("t", n)
}

func (s *store) CreationTime() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.created }

func (s *store) SetCreationTime(t time.Time) {
	s.mu.Lock()
	s.created = t
	s.mu.Unlock()
	_ = s.put("c", t.UTC().Format(time.RFC3339Nano))
}

func (s *store) subject(seq int) string {
	return s.f.prefix + ".fixmsg." + s.key + "." + strconv.Itoa(seq)
}

func (s *store) SaveMessage(seq int, msg []byte) error {
	if s.mode == Checkpoint {
		return nil
	}
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.f.js.Publish(ctx, s.subject(seq), msg)
	return err
}

// SaveMessageAndIncrNextSenderMsgSeqNum stores the message; in Full mode
// the stored message is itself the durable record of the sender sequence
// number (Refresh reads the last one), so this is one write, not two.
func (s *store) SaveMessageAndIncrNextSenderMsgSeqNum(seq int, msg []byte) error {
	if err := s.SaveMessage(seq, msg); err != nil {
		return err
	}
	if s.mode == Full {
		s.mu.Lock()
		s.sender++
		s.mu.Unlock()
		return nil
	}
	return s.IncrNextSenderMsgSeqNum()
}

// lastStored returns the sequence number of the last stored message, or 0.
func (s *store) lastStored(ctx context.Context) (int, error) {
	if s.mode != Full {
		return 0, nil
	}
	st, err := s.f.js.Stream(ctx, s.f.stream)
	if err != nil {
		return 0, err
	}
	m, err := st.GetLastMsgForSubject(ctx, s.f.prefix+".fixmsg."+s.key+".>")
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(m.Subject[strings.LastIndexByte(m.Subject, '.')+1:])
}

func (s *store) GetMessages(begin, end int) ([][]byte, error) {
	var out [][]byte
	err := s.IterateMessages(begin, end, func(b []byte) error { out = append(out, b); return nil })
	return out, err
}

func (s *store) IterateMessages(begin, end int, cb func([]byte) error) error {
	if s.mode == Checkpoint {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := s.f.js.Stream(ctx, s.f.stream)
	if err != nil {
		return err
	}
	for seq := begin; seq <= end; seq++ {
		m, err := st.GetLastMsgForSubject(ctx, s.subject(seq))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue // quickfix gap-fills what is missing
		}
		if err != nil {
			return err
		}
		if err := cb(m.Data); err != nil {
			return err
		}
	}
	return nil
}

// Messages calls cb for every stored message of the session (used to find
// which reports were delivered before a failover).
func (s *store) Messages(cb func([]byte) error) error {
	return s.IterateMessages(1, s.NextSenderMsgSeqNum()-1, cb)
}

func (s *store) Refresh() error {
	snd, err := s.getInt("s", 1)
	if err != nil {
		return err
	}
	tgt, err := s.getInt("t", 1)
	if err != nil {
		return err
	}
	ctx, cancel := s.ctx()
	defer cancel()
	last, err := s.lastStored(ctx)
	if err != nil {
		return err
	}
	if last+1 > snd {
		snd = last + 1
	}
	created := time.Now().UTC()
	if e, err := s.f.kv.Get(ctx, s.key+".c"); err == nil {
		if t, perr := time.Parse(time.RFC3339Nano, string(e.Value())); perr == nil {
			created = t
		}
	} else if errors.Is(err, jetstream.ErrKeyNotFound) {
		if _, err := s.f.kv.Put(ctx, s.key+".c", []byte(created.Format(time.RFC3339Nano))); err != nil {
			return err
		}
	} else {
		return err
	}
	s.mu.Lock()
	s.sender, s.target, s.created = snd, tgt, created
	s.mu.Unlock()
	return nil
}

func (s *store) Reset() error {
	s.mu.Lock()
	s.sender, s.target, s.created = 1, 1, time.Now().UTC()
	s.dirty = false
	s.mu.Unlock()
	if err := s.saveSeqs(); err != nil {
		return err
	}
	s.SetCreationTime(s.CreationTime())
	if s.mode == Checkpoint {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := s.f.js.Stream(ctx, s.f.stream)
	if err != nil {
		return err
	}
	return st.Purge(ctx, jetstream.WithPurgeSubject(s.f.prefix+".fixmsg."+s.key+".>"))
}

func (s *store) Close() error {
	s.closeOnce.Do(func() {
		if s.stop != nil {
			close(s.stop)
			<-s.done
		}
	})
	return nil
}

// CreationTime is the session's store creation time: its last sequence
// reset (for sessions that reset at every Logon, the last Logon).
func (f *Factory) CreationTime(id quickfix.SessionID) (time.Time, error) {
	s := &store{f: f, key: token(id.String()), mode: Full}
	if err := s.Refresh(); err != nil {
		return time.Time{}, err
	}
	return s.CreationTime(), nil
}

// Delivered lists the stored messages of a session (Full mode), for
// checking which reports reached the FIX store before a failover.
func (f *Factory) Delivered(id quickfix.SessionID, cb func([]byte) error) error {
	s := &store{f: f, key: token(id.String()), mode: Full}
	if err := s.Refresh(); err != nil {
		return err
	}
	return s.Messages(cb)
}
