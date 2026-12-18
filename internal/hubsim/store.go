package hubsim

import (
	"sync"
	"time"

	"github.com/quickfixgo/quickfix"
)

// lockedStoreFactory wraps quickfix's memory store with a mutex: quickfix
// reads sequence numbers from its reader goroutine while application sends
// update them, and the memory store itself is not synchronised.
type lockedStoreFactory struct{ inner quickfix.MessageStoreFactory }

func (f lockedStoreFactory) Create(id quickfix.SessionID) (quickfix.MessageStore, error) {
	s, err := f.inner.Create(id)
	if err != nil {
		return nil, err
	}
	return &lockedStore{s: s}, nil
}

type lockedStore struct {
	mu sync.Mutex
	s  quickfix.MessageStore
}

func (l *lockedStore) NextSenderMsgSeqNum() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.NextSenderMsgSeqNum()
}
func (l *lockedStore) NextTargetMsgSeqNum() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.NextTargetMsgSeqNum()
}
func (l *lockedStore) IncrNextSenderMsgSeqNum() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.IncrNextSenderMsgSeqNum()
}
func (l *lockedStore) IncrNextTargetMsgSeqNum() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.IncrNextTargetMsgSeqNum()
}
func (l *lockedStore) SetNextSenderMsgSeqNum(n int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.SetNextSenderMsgSeqNum(n)
}
func (l *lockedStore) SetNextTargetMsgSeqNum(n int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.SetNextTargetMsgSeqNum(n)
}
func (l *lockedStore) CreationTime() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.CreationTime()
}
func (l *lockedStore) SetCreationTime(t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.s.SetCreationTime(t)
}
func (l *lockedStore) SaveMessage(n int, m []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.SaveMessage(n, m)
}
func (l *lockedStore) SaveMessageAndIncrNextSenderMsgSeqNum(n int, m []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.SaveMessageAndIncrNextSenderMsgSeqNum(n, m)
}
func (l *lockedStore) GetMessages(b, e int) ([][]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s.GetMessages(b, e)
}
func (l *lockedStore) IterateMessages(b, e int, cb func([]byte) error) error {
	msgs, err := l.GetMessages(b, e)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if err := cb(m); err != nil {
			return err
		}
	}
	return nil
}
func (l *lockedStore) Refresh() error { l.mu.Lock(); defer l.mu.Unlock(); return l.s.Refresh() }
func (l *lockedStore) Reset() error   { l.mu.Lock(); defer l.mu.Unlock(); return l.s.Reset() }
func (l *lockedStore) Close() error   { l.mu.Lock(); defer l.mu.Unlock(); return l.s.Close() }
