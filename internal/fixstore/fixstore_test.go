package fixstore

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/quickfixgo/quickfix"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
)

func newFactory(t *testing.T, url string) *Factory {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, _ := jetstream.New(nc)
	f, err := NewFactory(context.Background(), js, "fs", 1, func(id quickfix.SessionID) Mode {
		if strings.HasSuffix(id.SenderCompID, "_Q") {
			return Checkpoint
		}
		return Full
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// A second node (new factory) continues where the first left off.
func TestFullStoreSurvivesNodeChange(t *testing.T) {
	c := jstest.Start(t, 1)
	id := quickfix.SessionID{BeginString: "FIX.4.4", SenderCompID: "OKXBridge_T", TargetCompID: "HUB_T"}
	a, _ := newFactory(t, c.URLs()[0]).Create(id)
	for i := 1; i <= 3; i++ {
		if err := a.SaveMessageAndIncrNextSenderMsgSeqNum(i, []byte("msg"+string(rune('0'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	_ = a.IncrNextTargetMsgSeqNum()
	_ = a.Close()

	b, _ := newFactory(t, c.URLs()[0]).Create(id)
	if b.NextSenderMsgSeqNum() != 4 || b.NextTargetMsgSeqNum() != 2 {
		t.Fatalf("seqnums = %d / %d", b.NextSenderMsgSeqNum(), b.NextTargetMsgSeqNum())
	}
	msgs, err := b.GetMessages(2, 5)
	if err != nil || len(msgs) != 2 || string(msgs[0]) != "msg2" || string(msgs[1]) != "msg3" {
		t.Fatalf("messages = %q, %v", msgs, err)
	}
	if !a.CreationTime().Equal(b.CreationTime()) {
		t.Fatal("creation time not shared")
	}
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := b.GetMessages(1, 3); len(msgs) != 0 || b.NextSenderMsgSeqNum() != 1 {
		t.Fatalf("after reset: %q seq %d", msgs, b.NextSenderMsgSeqNum())
	}
}

// The quote store never reuses a sender sequence number after a node change.
func TestCheckpointStoreJumpsForward(t *testing.T) {
	c := jstest.Start(t, 1)
	id := quickfix.SessionID{BeginString: "FIX.4.4", SenderCompID: "OKXBridge_Q", TargetCompID: "HUB_Q"}
	a, _ := newFactory(t, c.URLs()[0]).Create(id)
	first := a.NextSenderMsgSeqNum()
	for i := 0; i < 500; i++ {
		_ = a.SaveMessageAndIncrNextSenderMsgSeqNum(first+i, []byte("W"))
	}
	used := a.NextSenderMsgSeqNum()
	// node dies without a final checkpoint
	b, _ := newFactory(t, c.URLs()[0]).Create(id)
	if b.NextSenderMsgSeqNum() <= used {
		t.Fatalf("sender %d would reuse numbers below %d", b.NextSenderMsgSeqNum(), used)
	}
	if msgs, _ := b.GetMessages(1, 10); len(msgs) != 0 {
		t.Fatal("quote bodies stored")
	}
	_ = a.Close()
	_ = b.Close()
}

// Sender numbers come from the stored messages when the KV value is behind
// (one write per outbound message), and a later explicit set still wins.
func TestSenderSeqFromStoredMessages(t *testing.T) {
	c := jstest.Start(t, 1)
	id := quickfix.SessionID{BeginString: "FIX.4.4", SenderCompID: "OKXBridge_T", TargetCompID: "HUB_T"}
	a, _ := newFactory(t, c.URLs()[0]).Create(id)
	for i := 1; i <= 12; i++ {
		if err := a.SaveMessageAndIncrNextSenderMsgSeqNum(i, []byte("m")); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := newFactory(t, c.URLs()[0]).Create(id)
	if b.NextSenderMsgSeqNum() != 13 {
		t.Fatalf("sender = %d, want 13", b.NextSenderMsgSeqNum())
	}
	if err := b.SetNextSenderMsgSeqNum(40); err != nil {
		t.Fatal(err)
	}
	c2, _ := newFactory(t, c.URLs()[0]).Create(id)
	if c2.NextSenderMsgSeqNum() != 40 {
		t.Fatalf("sender = %d, want 40", c2.NextSenderMsgSeqNum())
	}
}
