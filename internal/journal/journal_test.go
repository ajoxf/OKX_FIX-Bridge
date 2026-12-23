package journal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
)

func TestAppendReplay(t *testing.T) {
	c := jstest.Start(t, 1)
	j, err := Connect(context.Background(), Config{URLs: c.URLs(), Prefix: "t1", Replicas: 1, Node: "a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if n, err := j.Replay(context.Background(), func(uint64, Record) error { return nil }); err != nil || n != 0 {
		t.Fatalf("empty replay = %d, %v", n, err)
	}
	for i := 0; i < 1200; i++ {
		if _, err := j.Append("order.new", map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	var got []int
	n, err := j.Replay(context.Background(), func(_ uint64, r Record) error {
		var v map[string]int
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		if r.Kind != "order.new" || r.Node != "a" {
			t.Fatalf("record = %+v", r)
		}
		got = append(got, v["i"])
		return nil
	})
	if err != nil || n != 1200 || got[0] != 0 || got[1199] != 1199 {
		t.Fatalf("replay n=%d err=%v", n, err)
	}
}

// An R3 journal keeps accepting appends with one node down and refuses
// them (fails closed) without a majority.
func TestQuorum(t *testing.T) {
	c := jstest.Start(t, 3)
	j, err := Connect(context.Background(), Config{URLs: c.AllURLs(), Prefix: "t2", Replicas: 3, Node: "a", Timeout: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.Append("x", 1); err != nil {
		t.Fatal(err)
	}
	c.Stop(2)
	var lastErr error
	for i := 0; i < 50; i++ { // the stream may need a moment to move its leader
		if _, lastErr = j.Append("x", 2); lastErr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("append with 2 of 3 nodes: %v", lastErr)
	}
	c.Stop(1)
	if _, err := j.Append("x", 3); err == nil {
		t.Fatal("append acknowledged without a majority")
	}
}

// Batch messages (group commit) replay as their records, in order, mixed
// with single appends.
func TestBatchReplay(t *testing.T) {
	c := jstest.Start(t, 1)
	j, err := Connect(context.Background(), Config{URLs: c.URLs(), Prefix: "tb", Replicas: 1, Node: "a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.Append("single", 0); err != nil {
		t.Fatal(err)
	}
	ack, err := j.AppendBatchAsync([]Item{{Kind: "a", Data: []byte("1")}, {Kind: "b", Data: []byte("2")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ack.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := ack.Wait(); err != nil { // a second Wait returns the same outcome
		t.Fatal(err)
	}
	if _, err := j.Append("single", 3); err != nil {
		t.Fatal(err)
	}
	var got []string
	n, err := j.Replay(context.Background(), func(_ uint64, r Record) error {
		got = append(got, r.Kind+"="+string(r.Data))
		if r.Node != "a" || r.Time.IsZero() {
			t.Errorf("record %+v", r)
		}
		return nil
	})
	if err != nil || n != 4 || strings.Join(got, ",") != "single=0,a=1,b=2,single=3" {
		t.Fatalf("replay = %d %v: %v", n, err, got)
	}
}
