// Package okxfake is a fake OKX server for tests and local runs. It serves
// GET /api/v5/public/instruments, the public WebSocket (/ws/v5/public) with
// books5 / bbo-tbt pushes, the private WebSocket (/ws/v5/private: login,
// orders channel, order op with simple matching against the book) and signed
// REST order lookup / account config. It answers "ping" with "pong" and can
// go silent, drop connections, drop acks, lose or reject orders to exercise
// the bridge's failure paths.
package okxfake

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Instrument is a fake instrument definition (OKX string fields).
type Instrument struct {
	InstID, InstType, TickSz, LotSz, MinSz, CtVal, CtValCcy, CtType, State string
}

// Level is [price, size] as OKX strings.
type Level [2]string

// Server is the fake. Create with New, mount Handler() on an httptest server.
type Server struct {
	// AcctLv is the account mode reported by /account/config: "2"
	// (single-currency margin, default), "3" multi-currency, "4" portfolio.
	// In 3 and 4, spot orders in cash mode are refused as OKX does.
	AcctLv string
	// PriceBandPct, when set, enables an OKX price band of ± that percent
	// around the book's mid (public/price-limit); buys above it are refused
	// with 51137 as OKX does.
	PriceBandPct string
	Interval     time.Duration // push interval (books5 pushes every 100 ms on OKX)

	mu          sync.Mutex
	instruments []Instrument
	books       map[string][2][]Level // instId -> bids, asks
	seq         map[string]int64
	paused      bool
	conns       map[*websocket.Conn]*fakeConn
	subscribes  int
	upgrader    websocket.Upgrader
	tr          *tradingState
	clockOff    atomic.Int64 // server clock skew (SetClockOffset), ns
}

type fakeConn struct {
	mu   sync.Mutex
	subs map[string]string // instId -> channel
}

// New returns a fake with default instruments for BTC-USDT spot and swap.
func New() *Server {
	return &Server{
		Interval: 50 * time.Millisecond,
		instruments: []Instrument{
			{InstID: "BTC-USDT", InstType: "SPOT", TickSz: "0.1", LotSz: "0.00000001", MinSz: "0.00001", State: "live"},
			{InstID: "ETH-USDT", InstType: "SPOT", TickSz: "0.01", LotSz: "0.000001", MinSz: "0.0001", State: "live"},
			{InstID: "BTC-USDT-SWAP", InstType: "SWAP", TickSz: "0.1", LotSz: "0.01", MinSz: "0.01", CtVal: "0.01", CtValCcy: "BTC", CtType: "linear", State: "live"},
			// Gold perpetual. Contract terms here are the fake's own; the
			// bridge always reads the real ones from OKX at start.
			{InstID: "XAU-USDT-SWAP", InstType: "SWAP", TickSz: "0.01", LotSz: "1", MinSz: "1", CtVal: "0.01", CtValCcy: "XAU", CtType: "linear", State: "live"},
		},
		books: map[string][2][]Level{},
		seq:   map[string]int64{},
		conns: map[*websocket.Conn]*fakeConn{},
	}
}

// SetBook sets the book pushed for instId.
func (s *Server) SetBook(instID string, bids, asks []Level) {
	s.mu.Lock()
	s.books[instID] = [2][]Level{bids, asks}
	s.mu.Unlock()
}

// Pause stops (true) or resumes (false) all pushes, simulating a stale feed.
func (s *Server) Pause(p bool) {
	s.mu.Lock()
	s.paused = p
	s.mu.Unlock()
}

// DropConnections closes every open WebSocket.
func (s *Server) DropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.Close()
	}
}

// Subscribes returns how many subscribe ops were received (all connections).
func (s *Server) Subscribes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscribes
}

// Handler serves REST and WS.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v5/public/instruments", s.serveInstruments)
	mux.HandleFunc("/api/v5/public/price-limit", s.servePriceLimit)
	mux.HandleFunc("/api/v5/public/time", s.serveTime)
	mux.HandleFunc("/ws/v5/public", s.serveWS)
	mux.HandleFunc("/ws/v5/private", s.servePrivateWS)
	mux.HandleFunc("/api/v5/trade/order", s.serveGetOrder)
	mux.HandleFunc("/api/v5/account/config", s.serveAccountConfig)
	mux.HandleFunc("/api/v5/account/trade-fee", s.serveTradeFee)
	mux.HandleFunc("/api/v5/trade/cancel-order", s.serveCancelOrder)
	mux.HandleFunc("/api/v5/trade/cancel-all-after", s.serveCancelAllAfter)
	mux.HandleFunc("/api/v5/trade/orders-pending", s.servePending)
	mux.HandleFunc("/api/v5/trade/fills", s.serveFills)
	mux.HandleFunc("/api/v5/account/balance", s.serveBalance)
	mux.HandleFunc("/api/v5/account/positions", s.servePositions)
	return mux
}

func (s *Server) serveInstruments(w http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("instType")
	type rawInst struct {
		InstID   string `json:"instId"`
		InstType string `json:"instType"`
		State    string `json:"state"`
		TickSz   string `json:"tickSz"`
		LotSz    string `json:"lotSz"`
		MinSz    string `json:"minSz"`
		CtVal    string `json:"ctVal"`
		CtValCcy string `json:"ctValCcy"`
		CtType   string `json:"ctType"`
		Code     int64  `json:"instIdCode"`
	}
	out := []rawInst{}
	s.mu.Lock()
	for i, in := range s.instruments {
		if in.InstType == t {
			out = append(out, rawInst{in.InstID, in.InstType, in.State, in.TickSz, in.LotSz, in.MinSz, in.CtVal, in.CtValCcy, in.CtType, instCode(i)})
		}
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "msg": "", "data": out})
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	fc := &fakeConn{subs: map[string]string{}}
	s.mu.Lock()
	s.conns[conn] = fc
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()

	var wmu sync.Mutex
	write := func(b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, b)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(s.Interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				for _, msg := range s.pushes(fc) {
					if write(msg) != nil {
						return
					}
				}
			}
		}
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if string(msg) == "ping" {
			_ = write([]byte("pong"))
			continue
		}
		var req struct {
			ID   string `json:"id"`
			Op   string `json:"op"`
			Args []struct {
				Channel string `json:"channel"`
				InstID  string `json:"instId"`
			} `json:"args"`
		}
		if json.Unmarshal(msg, &req) != nil {
			continue
		}
		for _, a := range req.Args {
			fc.mu.Lock()
			if req.Op == "subscribe" {
				fc.subs[a.InstID] = a.Channel
			} else if req.Op == "unsubscribe" {
				delete(fc.subs, a.InstID)
			}
			fc.mu.Unlock()
			ack, _ := json.Marshal(map[string]any{"event": req.Op, "arg": a, "connId": "fake"})
			_ = write(ack)
		}
		if req.Op == "subscribe" {
			s.mu.Lock()
			s.subscribes++
			s.mu.Unlock()
		}
	}
}

func (s *Server) pushes(fc *fakeConn) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused {
		return nil
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	var out [][]byte
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	for inst, ch := range fc.subs {
		bk, ok := s.books[inst]
		if !ok {
			continue
		}
		s.seq[inst]++
		lv := func(ls []Level) [][]string {
			r := make([][]string, 0, len(ls))
			for _, l := range ls {
				r = append(r, []string{l[0], l[1], "0", "1"})
			}
			return r
		}
		msg, _ := json.Marshal(map[string]any{
			"arg":  map[string]string{"channel": ch, "instId": inst},
			"data": []map[string]any{{"asks": lv(bk[1]), "bids": lv(bk[0]), "ts": now, "seqId": s.seq[inst]}},
		})
		out = append(out, msg)
	}
	return out
}

// DropOnePublic closes one public connection that has subscriptions,
// simulating the loss of one of the redundant market data feeds.
func (s *Server) DropOnePublic() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, fc := range s.conns {
		fc.mu.Lock()
		n := len(fc.subs)
		fc.mu.Unlock()
		if n > 0 {
			c.Close()
			return true
		}
	}
	return false
}

// instCode is the fake's instIdCode for the i-th instrument.
func instCode(i int) int64 { return int64(10001 + i) }

// instByCode resolves an instIdCode to its instId ("" if unknown).
func (s *Server) instByCode(code int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, in := range s.instruments {
		if instCode(i) == code {
			return in.InstID
		}
	}
	return ""
}
