package okx_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okxfake"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestParseBookPush(t *testing.T) {
	msg := []byte(`{"arg":{"channel":"books5","instId":"BTC-USDT"},"data":[{"asks":[["50000.1","0.5","0","3"],["50000.2","0","0","0"]],"bids":[["50000","1.25","0","2"]],"ts":"1700000000123","seqId":42}]}`)
	books, ok, err := okx.ParseBookPush(msg)
	if err != nil || !ok || len(books) != 1 {
		t.Fatalf("got %v %v %v", books, ok, err)
	}
	b := books[0]
	if b.InstID != "BTC-USDT" || b.SeqID != 42 || b.Ts.UnixMilli() != 1700000000123 {
		t.Fatalf("bad header %+v", b)
	}
	if len(b.Asks) != 1 { // zero-size level dropped
		t.Fatalf("asks = %v", b.Asks)
	}
	if b.Bids[0].Px.String() != "50000" || b.Bids[0].Sz.String() != "1.25" || b.Crossed() {
		t.Fatalf("bids = %v", b.Bids)
	}
	if _, ok, _ := okx.ParseBookPush([]byte(`{"arg":{"channel":"tickers","instId":"BTC-USDT"},"data":[]}`)); ok {
		t.Fatal("tickers must not parse as a book")
	}
}

func TestRESTInstruments(t *testing.T) {
	fake := okxfake.New()
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	c := &okx.RESTClient{BaseURL: srv.URL, Simulated: true}
	specs, err := c.Instruments(context.Background(), "SWAP")
	if err != nil || len(specs) != 2 || specs[0].InstID != "BTC-USDT-SWAP" || specs[0].CtVal.String() != "0.01" {
		t.Fatalf("got %+v %v", specs, err)
	}
}

type recorder struct {
	mu    sync.Mutex
	books []okx.Book
	ups   int
}

func (r *recorder) onBook(_ string, b okx.Book) {
	r.mu.Lock()
	r.books = append(r.books, b)
	r.mu.Unlock()
}
func (r *recorder) onState(_ string, up bool) {
	if up {
		r.mu.Lock()
		r.ups++
		r.mu.Unlock()
	}
}
func (r *recorder) count() (int, int) { r.mu.Lock(); defer r.mu.Unlock(); return len(r.books), r.ups }

func waitFor(t *testing.T, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPublicWSReceivesAndReconnects(t *testing.T) {
	fake := okxfake.New()
	fake.SetBook("BTC-USDT", []okxfake.Level{{"50000", "1"}}, []okxfake.Level{{"50000.1", "2"}})
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()

	rec := &recorder{}
	ws := okx.NewPublicWS(okx.PublicWSConfig{Name: "A", URL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/v5/public", Channel: "books5", MinBackoff: 20 * time.Millisecond}, quiet())
	ws.OnBook, ws.OnState = rec.onBook, rec.onState
	if err := ws.Subscribe("BTC-USDT"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ws.Run(ctx)

	waitFor(t, 3*time.Second, func() bool { n, _ := rec.count(); return n >= 3 })

	// Drop the connection: the client must reconnect and resubscribe by itself.
	fake.DropConnections()
	waitFor(t, 3*time.Second, func() bool { _, ups := rec.count(); return ups >= 2 })
	before, _ := rec.count()
	waitFor(t, 3*time.Second, func() bool { n, _ := rec.count(); return n > before+2 })
	if fake.Subscribes() < 2 {
		t.Fatalf("expected a resubscribe after reconnect, got %d subscribe ops", fake.Subscribes())
	}
}

func TestPublicWSPingsOnSilence(t *testing.T) {
	fake := okxfake.New()
	fake.Pause(true)
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()

	rec := &recorder{}
	ws := okx.NewPublicWS(okx.PublicWSConfig{Name: "A", URL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/v5/public", Channel: "books5",
		PingAfter: 100 * time.Millisecond, PongWait: 150 * time.Millisecond, MinBackoff: 20 * time.Millisecond}, quiet())
	ws.OnState = rec.onState
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ws.Run(ctx)

	// With no pushes, only pings and pongs keep the link up: it must not reconnect.
	waitFor(t, 2*time.Second, func() bool { _, ups := rec.count(); return ups >= 1 })
	time.Sleep(800 * time.Millisecond)
	if _, ups := rec.count(); ups != 1 {
		t.Fatalf("connection was recycled %d times despite ping/pong", ups-1)
	}
}
