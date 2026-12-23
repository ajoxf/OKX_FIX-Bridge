package journal

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/journal/jstest"
)

// Benchmarks for journal appends: go test -bench Append ./internal/journal/
func benchAppend(b *testing.B, nodes int) {
	c := jstest.Start(b, nodes)
	j, err := Connect(context.Background(), Config{URLs: c.URLs(), Prefix: "bench", Replicas: nodes, Node: "a"}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	payload := map[string]string{"clOrdId": "BAabcdef0001", "instId": "BTC-USDT", "side": "buy", "sz": "0.1", "px": "50000.1"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := j.Append("okx.update", payload); err != nil {
			b.Fatal(err)
		}
	}
}

// benchBatch measures group commit: one message of size records per op.
// Report records/s as size * ops/s.
func benchBatch(b *testing.B, nodes, size int) {
	c := jstest.Start(b, nodes)
	j, err := Connect(context.Background(), Config{URLs: c.URLs(), Prefix: "bench", Replicas: nodes, Node: "a"}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	d, _ := json.Marshal(map[string]string{"clOrdId": "BAabcdef0001", "instId": "BTC-USDT", "side": "buy", "sz": "0.1", "px": "50000.1"})
	items := make([]Item, size)
	for i := range items {
		items[i] = Item{Kind: "okx.update", Data: d}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ack, err := j.AppendBatchAsync(items)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := ack.Wait(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(size*b.N)/b.Elapsed().Seconds(), "records/s")
}

func BenchmarkAppendBatch100R3(b *testing.B) { benchBatch(b, 3, 100) }
func BenchmarkAppendBatch500R3(b *testing.B) { benchBatch(b, 3, 500) }

func BenchmarkAppendR1(b *testing.B) { benchAppend(b, 1) }
func BenchmarkAppendR3(b *testing.B) { benchAppend(b, 3) }
