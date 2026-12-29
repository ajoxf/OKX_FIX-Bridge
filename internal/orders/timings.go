package orders

import (
	"sync"
	"time"
)

// OrderTiming is how long one order took inside and outside Nexus, for the
// console. Durations are milliseconds; 0 means not reached yet.
type OrderTiming struct {
	At      time.Time `json:"at"` // FIX order received
	ClOrdID string    `json:"cl_ord_id"`
	Client  string    `json:"client"`
	Symbol  string    `json:"symbol"`
	Side    string    `json:"side"`
	Status  string    `json:"status"`
	// FIX order received → order written to OKX (time inside Nexus).
	ToOKXMs float64 `json:"to_okx_ms"`
	// Written to OKX → OKX's first answer (network + OKX).
	AckMs float64 `json:"ack_ms"`
	// FIX order received → final state (filled, cancelled or rejected).
	TotalMs float64 `json:"total_ms"`
}

// timingRing keeps the most recent orders' timings. The router writes it
// from its own goroutine; the console reads it from others.
type timingRing struct {
	mu   sync.Mutex
	buf  []OrderTiming
	idx  map[string]int // okx clOrdId → position in buf
	keys []string       // okx clOrdId at each position
	next int
	full bool
}

const timingKeep = 200

func ms(d time.Duration) float64 {
	if d <= 0 {
		return 0.001 // reached, below the clock's resolution
	}
	return float64(d.Microseconds()) / 1000
}

func (t *timingRing) start(okxID string, n NewOrder, toOKX time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buf == nil {
		t.buf, t.keys, t.idx = make([]OrderTiming, timingKeep), make([]string, timingKeep), map[string]int{}
	}
	if t.full {
		delete(t.idx, t.keys[t.next])
	}
	side := "buy"
	if n.Side == '2' {
		side = "sell"
	}
	t.buf[t.next] = OrderTiming{At: n.Received.UTC(), ClOrdID: n.ClOrdID, Client: n.OnBehalfOf, Symbol: n.Symbol, Side: side,
		Status: "sent", ToOKXMs: ms(toOKX)}
	t.keys[t.next] = okxID
	t.idx[okxID] = t.next
	t.next = (t.next + 1) % timingKeep
	if t.next == 0 {
		t.full = true
	}
}

func (t *timingRing) update(okxID string, f func(*OrderTiming)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i, ok := t.idx[okxID]; ok {
		f(&t.buf[i])
	}
}

// list returns the timings, newest first.
func (t *timingRing) list() []OrderTiming {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.next
	if t.full {
		n = timingKeep
	}
	out := make([]OrderTiming, 0, n)
	for k := 1; k <= n; k++ {
		out = append(out, t.buf[(t.next-k+timingKeep)%timingKeep])
	}
	return out
}

// Timings returns the most recent orders' timings, newest first.
func (r *Router) Timings() []OrderTiming { return r.timings.list() }

func statusWord(s byte) string {
	switch s {
	case StatusFilled:
		return "filled"
	case StatusCanceled:
		return "cancelled"
	case StatusRejected:
		return "rejected"
	case StatusPartial:
		return "part filled"
	}
	return "working"
}
