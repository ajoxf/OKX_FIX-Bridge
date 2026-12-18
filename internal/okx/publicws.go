package okx

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"
)

// PublicWSConfig configures one public WebSocket feed.
type PublicWSConfig struct {
	Name    string // e.g. "A" or "B" (dual feeds)
	URL     string // e.g. wss://ws.okx.com:443/ws/v5/public
	Channel string // books5 or bbo-tbt
	// PingAfter: send "ping" after this much silence (OKX drops at 30 s).
	PingAfter time.Duration
	// PongWait: reconnect if nothing arrives this long after a ping.
	PongWait time.Duration
	// Backoff bounds for reconnects. OKX allows 3 connects/s per IP.
	MinBackoff, MaxBackoff time.Duration
	Dialer                 *websocket.Dialer
	Header                 http.Header
}

func (c *PublicWSConfig) defaults() {
	if c.PingAfter == 0 {
		c.PingAfter = 20 * time.Second
	}
	if c.PongWait == 0 {
		c.PongWait = 8 * time.Second
	}
	if c.MinBackoff == 0 {
		c.MinBackoff = 500 * time.Millisecond
	}
	if c.MaxBackoff == 0 {
		c.MaxBackoff = 10 * time.Second
	}
	if c.Dialer == nil {
		c.Dialer = &websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 10 * time.Second}
	}
}

// PublicWS is one connection to OKX public market data. A single goroutine
// (Run) owns the connection; writes are serialised by a mutex. It reconnects
// forever with backoff and resubscribes everything on each new connection.
type PublicWS struct {
	cfg PublicWSConfig
	log *slog.Logger

	// OnBook is called from the reader goroutine for every book received.
	OnBook func(feed string, b Book)
	// OnState is called when the connection goes up or down.
	OnState func(feed string, up bool)

	mu     sync.Mutex
	subs   map[string]bool
	conn   *websocket.Conn
	subLim *rate.Limiter // per connection
}

// NewPublicWS creates a feed. Set OnBook/OnState before calling Run.
func NewPublicWS(cfg PublicWSConfig, log *slog.Logger) *PublicWS {
	cfg.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &PublicWS{cfg: cfg, log: log.With("feed", cfg.Name), subs: map[string]bool{}}
}

type subArg struct {
	Channel string `json:"channel"`
	InstID  string `json:"instId"`
}

type opReq struct {
	Op   string   `json:"op"`
	Args []subArg `json:"args"`
}

// Subscribe adds instruments; they are sent now if connected and on every reconnect.
func (w *PublicWS) Subscribe(instIDs ...string) error {
	w.mu.Lock()
	var add []string
	for _, id := range instIDs {
		if !w.subs[id] {
			w.subs[id] = true
			add = append(add, id)
		}
	}
	conn := w.conn
	w.mu.Unlock()
	if conn == nil || len(add) == 0 {
		return nil
	}
	return w.send(conn, "subscribe", add)
}

// Unsubscribe removes instruments.
func (w *PublicWS) Unsubscribe(instIDs ...string) error {
	w.mu.Lock()
	var del []string
	for _, id := range instIDs {
		if w.subs[id] {
			delete(w.subs, id)
			del = append(del, id)
		}
	}
	conn := w.conn
	w.mu.Unlock()
	if conn == nil || len(del) == 0 {
		return nil
	}
	return w.send(conn, "unsubscribe", del)
}

func (w *PublicWS) send(conn *websocket.Conn, op string, ids []string) error {
	w.mu.Lock()
	lim := w.subLim
	w.mu.Unlock()
	if lim != nil && !lim.Allow() {
		return ErrSubscribeRate
	}
	req := opReq{Op: op}
	for _, id := range ids {
		req.Args = append(req.Args, subArg{Channel: w.cfg.Channel, InstID: id})
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return w.write(conn, websocket.TextMessage, b)
}

func (w *PublicWS) write(conn *websocket.Conn, typ int, b []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn != conn {
		return errors.New("connection replaced")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteMessage(typ, b)
}

// Run connects and reads until ctx is cancelled.
func (w *PublicWS) Run(ctx context.Context) {
	backoff := w.cfg.MinBackoff
	for ctx.Err() == nil {
		start := time.Now()
		err := w.session(ctx)
		if ctx.Err() != nil {
			return
		}
		w.log.Warn("okx public ws disconnected", "err", err)
		if time.Since(start) > time.Minute {
			backoff = w.cfg.MinBackoff // healthy session: reset backoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > w.cfg.MaxBackoff {
			backoff = w.cfg.MaxBackoff
		}
	}
}

func (w *PublicWS) session(ctx context.Context) error {
	if err := waitConnect(ctx); err != nil {
		return err
	}
	conn, _, err := w.cfg.Dialer.DialContext(ctx, w.cfg.URL, w.cfg.Header)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.conn = conn
	w.subLim = newSubscribeLimiter()
	ids := make([]string, 0, len(w.subs))
	for id := range w.subs {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	sort.Strings(ids)

	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		stop()
		w.mu.Lock()
		if w.conn == conn {
			w.conn = nil
		}
		w.mu.Unlock()
		conn.Close()
		if w.OnState != nil {
			w.OnState(w.cfg.Name, false)
		}
	}()

	w.log.Info("okx public ws connected", "url", w.cfg.URL, "instruments", len(ids))
	if w.OnState != nil {
		w.OnState(w.cfg.Name, true)
	}
	// One batched subscribe per reconnect (OKX: 480 subscribe ops/hour/connection).
	if len(ids) > 0 {
		if err := w.send(conn, "subscribe", ids); err != nil {
			return err
		}
	}

	// Keep-alive: OKX closes a connection after 30 s without traffic. A
	// helper goroutine sends "ping" after PingAfter of silence; the read
	// deadline (PingAfter + PongWait) drops the connection if nothing,
	// not even the pong, arrives in time.
	var lastRecv atomic.Int64
	lastRecv.Store(time.Now().UnixNano())
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(w.cfg.PingAfter / 4)
		defer t.Stop()
		var pingedAt int64
		for {
			select {
			case <-done:
				return
			case <-t.C:
				last := lastRecv.Load()
				if time.Since(time.Unix(0, last)) >= w.cfg.PingAfter && pingedAt < last {
					pingedAt = time.Now().UnixNano()
					_ = w.write(conn, websocket.TextMessage, []byte("ping"))
				}
			}
		}
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(w.cfg.PingAfter + w.cfg.PongWait))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		lastRecv.Store(time.Now().UnixNano())
		if string(msg) == "pong" {
			continue
		}
		w.handle(msg)
	}
}

func (w *PublicWS) handle(msg []byte) {
	if len(msg) > 0 && msg[0] == '{' && containsEvent(msg) {
		var ev struct {
			Event string `json:"event"`
			Code  string `json:"code"`
			Msg   string `json:"msg"`
		}
		if json.Unmarshal(msg, &ev) == nil && ev.Event == "error" {
			w.log.Error("okx public ws error", "code", ev.Code, "msg", ev.Msg)
		}
		return
	}
	books, ok, err := ParseBookPush(msg)
	if err != nil {
		w.log.Error("okx book decode failed", "err", err)
		return
	}
	if !ok || w.OnBook == nil {
		return
	}
	for _, b := range books {
		w.OnBook(w.cfg.Name, b)
	}
}

func containsEvent(b []byte) bool {
	const k = `"event"`
	for i := 0; i+len(k) <= len(b) && i < 64; i++ {
		if string(b[i:i+len(k)]) == k {
			return true
		}
	}
	return false
}
