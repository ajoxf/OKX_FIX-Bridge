package okx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// OrderUpdate is one push from the private "orders" channel. Sizes are in
// OKX units (contracts for SWAP/FUTURES).
type OrderUpdate struct {
	InstID    string `json:"instId"`
	OrdID     string `json:"ordId"`
	ClOrdID   string `json:"clOrdId"`
	Px        string `json:"px"`
	Sz        string `json:"sz"`
	OrdType   string `json:"ordType"`
	Side      string `json:"side"`
	State     string `json:"state"` // live, partially_filled, filled, canceled, mmp_canceled
	AccFillSz string `json:"accFillSz"`
	AvgPx     string `json:"avgPx"`
	FillPx    string `json:"fillPx"`
	FillSz    string `json:"fillSz"`
	TradeID   string `json:"tradeId"`
	FillTime  string `json:"fillTime"`
	// Per fill: fee (negative = charged, positive = rebate) and its coin,
	// and execType T (taker) or M (maker). Fee/FeeCcy: whole order so far.
	FillFee            string `json:"fillFee"`
	FillFeeCcy         string `json:"fillFeeCcy"`
	ExecType           string `json:"execType"`
	Fee                string `json:"fee"`
	FeeCcy             string `json:"feeCcy"`
	CancelSource       string `json:"cancelSource"`
	CancelSourceReason string `json:"cancelSourceReason"`
	UTime              string `json:"uTime"`
	ReqID              string `json:"reqId"`       // amend request id echoed on the push
	AmendResult        string `json:"amendResult"` // "0" amended, "-1" amend failed
	Code               string `json:"code"`
	Msg                string `json:"msg"`
}

// OpResult is one entry of an order-op response.
type OpResult struct {
	ClOrdID string `json:"clOrdId"`
	OrdID   string `json:"ordId"`
	SCode   string `json:"sCode"`
	SMsg    string `json:"sMsg"`
}

// OpResponse answers an "order" / "cancel-order" / "amend-order" op.
type OpResponse struct {
	ID   string     `json:"id"`
	Op   string     `json:"op"`
	Code string     `json:"code"`
	Msg  string     `json:"msg"`
	Data []OpResult `json:"data"`
}

// PrivateWSConfig configures one logged-in order link.
type PrivateWSConfig struct {
	Name       string // e.g. "OKX-UAT/1"
	URL        string // wss://.../ws/v5/private
	APIKey     string
	SecretKey  string
	Passphrase string
	PingAfter  time.Duration
	PongWait   time.Duration
	MinBackoff time.Duration
	MaxBackoff time.Duration
	Dialer     *websocket.Dialer
	Now        func() time.Time // signing clock (synced to OKX server time)
	// MsgLog records order ops and pushes for the console (nil: off).
	MsgLog *msglog.Log
}

// String redacts credentials.
func (c PrivateWSConfig) String() string { return "PrivateWSConfig{" + c.Name + " " + c.URL + "}" }

// ErrNotReady is returned when the link is not logged in and subscribed.
var ErrNotReady = errors.New("okx order link not ready")

// PrivateWS is one logged-in private connection used for order entry and the
// orders channel. One goroutine owns the connection; writes are serialised.
// On every reconnect it logs in again and resubscribes before reporting ready.
type PrivateWS struct {
	cfg PrivateWSConfig
	log *slog.Logger

	OnOrder    func(link string, u OrderUpdate)
	OnResponse func(link string, r OpResponse)
	OnState    func(link string, ready bool)

	mu    sync.Mutex
	conn  *websocket.Conn
	ready bool
}

// NewPrivateWS creates a link. Set callbacks before Run.
func NewPrivateWS(cfg PrivateWSConfig, log *slog.Logger) *PrivateWS {
	if cfg.PingAfter == 0 {
		cfg.PingAfter = 20 * time.Second
	}
	if cfg.PongWait == 0 {
		cfg.PongWait = 8 * time.Second
	}
	if cfg.MinBackoff == 0 {
		cfg.MinBackoff = 500 * time.Millisecond
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = 10 * time.Second
	}
	if cfg.Dialer == nil {
		cfg.Dialer = &websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 10 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &PrivateWS{cfg: cfg, log: log.With("link", cfg.Name)}
}

// Name of the link.
func (p *PrivateWS) Name() string { return p.cfg.Name }

// Ready reports whether the link is logged in and subscribed.
func (p *PrivateWS) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

type wsOp struct {
	ID      string `json:"id,omitempty"`
	Op      string `json:"op"`
	ExpTime string `json:"expTime,omitempty"`
	Args    any    `json:"args"`
}

// PlaceOrder sends an "order" op. id correlates the response (use the
// clOrdId). expTime is the absolute deadline after which OKX must drop it.
func (p *PrivateWS) PlaceOrder(id string, args OrderArgs, expTime time.Time) error {
	if args.InstIDCode != 0 {
		args.InstID = "" // OKX WebSocket order ops identify the instrument by instIdCode
	}
	op := wsOp{ID: id, Op: "order", Args: []OrderArgs{args}}
	if !expTime.IsZero() {
		op.ExpTime = strconv.FormatInt(expTime.UnixMilli(), 10)
	}
	return p.sendReady(op)
}

// CancelArgs identifies an order to cancel.
type CancelArgs struct {
	InstID     string `json:"instId,omitempty"`
	InstIDCode int64  `json:"instIdCode,omitempty"` // WebSocket only; REST uses instId
	ClOrdID    string `json:"clOrdId,omitempty"`
	OrdID      string `json:"ordId,omitempty"`
}

// CancelOrder sends a "cancel-order" op.
func (p *PrivateWS) CancelOrder(id string, args CancelArgs) error {
	if args.InstIDCode != 0 {
		args.InstID = ""
	}
	return p.sendReady(wsOp{ID: id, Op: "cancel-order", Args: []CancelArgs{args}})
}

// AmendArgs amends a live order. NewSz is the new total size in OKX units
// (including any filled part); ReqID is echoed on the orders push.
type AmendArgs struct {
	InstID     string `json:"instId,omitempty"`
	InstIDCode int64  `json:"instIdCode,omitempty"` // WebSocket only
	ClOrdID    string `json:"clOrdId,omitempty"`
	OrdID      string `json:"ordId,omitempty"`
	ReqID      string `json:"reqId"`
	NewSz      string `json:"newSz,omitempty"`
	NewPx      string `json:"newPx,omitempty"`
	// CxlOnFail: never; a failed amend leaves the order as it was and the
	// Hub decides what to do.
}

// AmendOrder sends an "amend-order" op.
func (p *PrivateWS) AmendOrder(id string, args AmendArgs) error {
	if args.InstIDCode != 0 {
		args.InstID = ""
	}
	return p.sendReady(wsOp{ID: id, Op: "amend-order", Args: []AmendArgs{args}})
}

func (p *PrivateWS) sendReady(op wsOp) error {
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ready || p.conn == nil {
		return ErrNotReady
	}
	p.cfg.MsgLog.RecordOKX("out", p.cfg.Name, op.Op, string(b))
	_ = p.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return p.conn.WriteMessage(websocket.TextMessage, b)
}

func (p *PrivateWS) writeRaw(conn *websocket.Conn, b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != conn {
		return errors.New("connection replaced")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, b)
}

// Run connects, logs in and reads until ctx is cancelled.
func (p *PrivateWS) Run(ctx context.Context) {
	backoff := p.cfg.MinBackoff
	for ctx.Err() == nil {
		start := time.Now()
		err := p.session(ctx)
		if ctx.Err() != nil {
			return
		}
		p.log.Warn("okx order link down", "err", err)
		if time.Since(start) > time.Minute {
			backoff = p.cfg.MinBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > p.cfg.MaxBackoff {
			backoff = p.cfg.MaxBackoff
		}
	}
}

func (p *PrivateWS) setReady(r bool) {
	p.mu.Lock()
	changed := p.ready != r
	p.ready = r
	p.mu.Unlock()
	if changed && p.OnState != nil {
		p.OnState(p.cfg.Name, r)
	}
}

func (p *PrivateWS) session(ctx context.Context) error {
	if err := waitConnect(ctx); err != nil {
		return err
	}
	conn, _, err := p.cfg.Dialer.DialContext(ctx, p.cfg.URL, nil)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		stop()
		p.mu.Lock()
		if p.conn == conn {
			p.conn = nil
		}
		p.mu.Unlock()
		p.setReady(false)
		conn.Close()
	}()

	login := WSLogin(p.cfg.APIKey, p.cfg.SecretKey, p.cfg.Passphrase, p.cfg.Now())
	b, _ := json.Marshal(wsOp{Op: "login", Args: []LoginArgs{login}})
	if err := p.writeRaw(conn, b); err != nil {
		return err
	}

	var lastRecv atomic.Int64
	lastRecv.Store(time.Now().UnixNano())
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(p.cfg.PingAfter / 4)
		defer t.Stop()
		var pingedAt int64
		for {
			select {
			case <-done:
				return
			case <-t.C:
				last := lastRecv.Load()
				if time.Since(time.Unix(0, last)) >= p.cfg.PingAfter && pingedAt < last {
					pingedAt = time.Now().UnixNano()
					_ = p.writeRaw(conn, []byte("ping"))
				}
			}
		}
	}()

	loggedIn := false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(p.cfg.PingAfter + p.cfg.PongWait))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		lastRecv.Store(time.Now().UnixNano())
		if string(msg) == "pong" {
			continue
		}
		if p.cfg.MsgLog != nil {
			p.cfg.MsgLog.RecordOKX("in", p.cfg.Name, okxKind(msg), string(msg))
		}
		var env struct {
			Event string `json:"event"`
			Code  string `json:"code"`
			Msg   string `json:"msg"`
			Op    string `json:"op"`
			ID    string `json:"id"`
			Arg   struct {
				Channel string `json:"channel"`
			} `json:"arg"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(msg, &env); err != nil {
			p.log.Error("okx private ws decode failed", "err", err)
			continue
		}
		switch {
		case env.Event == "login":
			if env.Code != "0" {
				return fmt.Errorf("okx login failed: %s %s", env.Code, env.Msg)
			}
			loggedIn = true
			sub, _ := json.Marshal(wsOp{Op: "subscribe", Args: []map[string]string{{"channel": "orders", "instType": "ANY"}}})
			if err := p.writeRaw(conn, sub); err != nil {
				return err
			}
		case env.Event == "subscribe" && env.Arg.Channel == "orders":
			if loggedIn {
				p.log.Info("okx order link ready")
				p.setReady(true)
			}
		case env.Event == "error":
			if !loggedIn {
				return fmt.Errorf("okx login error: %s %s", env.Code, env.Msg)
			}
			p.log.Error("okx private ws error", "code", env.Code, "msg", env.Msg)
		case env.Op != "":
			var r OpResponse
			if err := json.Unmarshal(msg, &r); err == nil && p.OnResponse != nil {
				p.OnResponse(p.cfg.Name, r)
			}
		case env.Arg.Channel == "orders" && len(env.Data) > 0:
			var ups []OrderUpdate
			if err := json.Unmarshal(env.Data, &ups); err != nil {
				p.log.Error("okx orders push decode failed", "err", err)
				continue
			}
			if p.OnOrder != nil {
				for _, u := range ups {
					p.OnOrder(p.cfg.Name, u)
				}
			}
		}
	}
}

// LinkPool spreads orders for one OKX account over several logged-in links
// and skips links that are not ready.
type LinkPool struct {
	links []*PrivateWS
	next  atomic.Uint64
}

// NewLinkPool wraps links.
func NewLinkPool(links ...*PrivateWS) *LinkPool { return &LinkPool{links: links} }

// Links returns the pool's links.
func (lp *LinkPool) Links() []*PrivateWS { return lp.links }

// Ready reports how many links are ready.
func (lp *LinkPool) Ready() int {
	n := 0
	for _, l := range lp.links {
		if l.Ready() {
			n++
		}
	}
	return n
}

func (lp *LinkPool) pick(try func(*PrivateWS) error) error {
	if len(lp.links) == 0 {
		return ErrNotReady
	}
	start := lp.next.Add(1)
	for i := 0; i < len(lp.links); i++ {
		l := lp.links[(int(start)+i)%len(lp.links)]
		if !l.Ready() {
			continue
		}
		err := try(l)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrNotReady):
			continue // nothing was written; try the next link
		default:
			// A write failed part-way: OKX may or may not have the request.
			// Never resend on another link (that could double an order);
			// the caller resolves it by clOrdId lookup.
			return fmt.Errorf("%w: %v", ErrSendUncertain, err)
		}
	}
	return ErrNotReady
}

// ErrSendUncertain means a request may or may not have reached OKX.
var ErrSendUncertain = errors.New("okx send uncertain")

// PlaceOrder sends on the next ready link.
func (lp *LinkPool) PlaceOrder(id string, args OrderArgs, expTime time.Time) error {
	return lp.pick(func(l *PrivateWS) error { return l.PlaceOrder(id, args, expTime) })
}

// CancelOrder sends on the next ready link.
func (lp *LinkPool) CancelOrder(id string, args CancelArgs) error {
	return lp.pick(func(l *PrivateWS) error { return l.CancelOrder(id, args) })
}

// AmendOrder sends on the next ready link.
func (lp *LinkPool) AmendOrder(id string, args AmendArgs) error {
	return lp.pick(func(l *PrivateWS) error { return l.AmendOrder(id, args) })
}

// okxKind names a pushed message for the Message Log: its op, event or
// channel.
func okxKind(msg []byte) string {
	var k struct {
		Op    string `json:"op"`
		Event string `json:"event"`
		Arg   struct {
			Channel string `json:"channel"`
		} `json:"arg"`
	}
	_ = json.Unmarshal(msg, &k)
	switch {
	case k.Op != "":
		return k.Op
	case k.Event != "":
		return k.Event
	case k.Arg.Channel != "":
		return k.Arg.Channel
	}
	return "message"
}

// TestLogin opens a private WebSocket, logs in with cr and closes it. It is
// the console's connection test; it counts against the connect limit like
// any other connection.
func TestLogin(ctx context.Context, url string, cr Credentials, now time.Time, dialer *websocket.Dialer) error {
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	if err := waitConnect(ctx); err != nil {
		return err
	}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	b, _ := json.Marshal(wsOp{Op: "login", Args: []LoginArgs{WSLogin(cr.APIKey, cr.SecretKey, cr.Passphrase, now)}})
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("no login answer: %w", err)
		}
		var ev struct{ Event, Code, Msg string }
		if json.Unmarshal(msg, &ev) != nil {
			continue
		}
		switch ev.Event {
		case "login":
			return nil
		case "error":
			return fmt.Errorf("login refused: %s %s", ev.Code, ev.Msg)
		}
	}
}
