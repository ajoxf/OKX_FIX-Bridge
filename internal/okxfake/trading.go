package okxfake

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Credentials the fake accepts for private WS login and signed REST.
const (
	FakeAPIKey     = "fake-key"
	FakeSecret     = "fake-secret"
	FakePassphrase = "fake-pass"
)

// fakeOrder is the fake's view of an order (OKX units).
type fakeOrder struct {
	okx.OrderUpdate
	remaining decimal.Decimal
}

type tradingState struct {
	mu         sync.Mutex
	orders     map[string]*fakeOrder // by clOrdId
	nextOrdID  int64
	nextTrade  int64
	dropAcks   bool   // execute but never answer the op
	loseOrders bool   // neither execute nor answer
	rejectCode string // reject next orders with this sCode
	rejectMsg  string
	privConns  map[*websocket.Conn]func([]byte) error
}

func (s *Server) trading() *tradingState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tr == nil {
		s.tr = &tradingState{orders: map[string]*fakeOrder{}, nextOrdID: 1000, privConns: map[*websocket.Conn]func([]byte) error{}}
	}
	return s.tr
}

// DropAcks makes the fake execute orders without answering the order op.
func (s *Server) DropAcks(v bool) { t := s.trading(); t.mu.Lock(); t.dropAcks = v; t.mu.Unlock() }

// LoseOrders makes the fake ignore order ops entirely.
func (s *Server) LoseOrders(v bool) { t := s.trading(); t.mu.Lock(); t.loseOrders = v; t.mu.Unlock() }

// RejectOrders makes the fake reject orders with an sCode ("" to stop).
func (s *Server) RejectOrders(code, msg string) {
	t := s.trading()
	t.mu.Lock()
	t.rejectCode, t.rejectMsg = code, msg
	t.mu.Unlock()
}

// Order returns the fake's record of an order by clOrdId.
func (s *Server) Order(clOrdID string) (okx.OrderUpdate, bool) {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	o, ok := t.orders[clOrdID]
	if !ok {
		return okx.OrderUpdate{}, false
	}
	return o.OrderUpdate, true
}

func (s *Server) servePrivateWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	var wmu sync.Mutex
	write := func(b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	s.mu.Lock()
	s.conns[conn] = &fakeConn{subs: map[string]string{}}
	s.mu.Unlock()
	t := s.trading()
	defer func() {
		t.mu.Lock()
		delete(t.privConns, conn)
		t.mu.Unlock()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	loggedIn := false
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
			ID   string            `json:"id"`
			Op   string            `json:"op"`
			Args []json.RawMessage `json:"args"`
		}
		if json.Unmarshal(msg, &req) != nil || len(req.Args) == 0 {
			continue
		}
		switch req.Op {
		case "login":
			var a okx.LoginArgs
			_ = json.Unmarshal(req.Args[0], &a)
			if a.APIKey != FakeAPIKey || a.Passphrase != FakePassphrase || a.Sign != okx.Sign(FakeSecret, a.Timestamp+"GET/users/self/verify") {
				b, _ := json.Marshal(map[string]string{"event": "error", "code": "60009", "msg": "Login failed."})
				_ = write(b)
				return
			}
			loggedIn = true
			b, _ := json.Marshal(map[string]string{"event": "login", "code": "0", "msg": "", "connId": "fakepriv"})
			_ = write(b)
		case "subscribe":
			if !loggedIn {
				continue
			}
			t.mu.Lock()
			t.privConns[conn] = write
			t.mu.Unlock()
			b, _ := json.Marshal(map[string]any{"event": "subscribe", "arg": map[string]string{"channel": "orders", "instType": "ANY"}, "connId": "fakepriv"})
			_ = write(b)
		case "order":
			if !loggedIn {
				continue
			}
			var a okx.OrderArgs
			_ = json.Unmarshal(req.Args[0], &a)
			s.placeOrder(req.ID, a, write)
		}
	}
}

// placeOrder acknowledges and matches an order against the current book.
func (s *Server) placeOrder(id string, a okx.OrderArgs, write func([]byte) error) {
	t := s.trading()
	t.mu.Lock()
	lose, drop, rejCode, rejMsg := t.loseOrders, t.dropAcks, t.rejectCode, t.rejectMsg
	t.mu.Unlock()
	if lose {
		return
	}
	if rejCode != "" {
		b, _ := json.Marshal(okx.OpResponse{ID: id, Op: "order", Code: "1", Msg: "", Data: []okx.OpResult{{ClOrdID: a.ClOrdID, SCode: rejCode, SMsg: rejMsg}}})
		_ = write(b)
		return
	}
	sz, err1 := decimal.NewFromString(a.Sz)
	if err1 != nil || !sz.IsPositive() {
		b, _ := json.Marshal(okx.OpResponse{ID: id, Op: "order", Code: "1", Data: []okx.OpResult{{ClOrdID: a.ClOrdID, SCode: "51000", SMsg: "Parameter sz error"}}})
		_ = write(b)
		return
	}
	t.mu.Lock()
	t.nextOrdID++
	ordID := strconv.FormatInt(t.nextOrdID, 10)
	o := &fakeOrder{OrderUpdate: okx.OrderUpdate{InstID: a.InstID, OrdID: ordID, ClOrdID: a.ClOrdID, Px: a.Px, Sz: a.Sz,
		OrdType: a.OrdType, Side: string(a.Side), State: "live", AccFillSz: "0", AvgPx: ""}, remaining: sz}
	t.orders[a.ClOrdID] = o
	t.mu.Unlock()

	if !drop {
		b, _ := json.Marshal(okx.OpResponse{ID: id, Op: "order", Code: "0", Data: []okx.OpResult{{ClOrdID: a.ClOrdID, OrdID: ordID, SCode: "0", SMsg: "Order placed"}}})
		_ = write(b)
	}
	s.match(o)
}

// match fills against the book (book sizes are not depleted), then applies
// the order type's rule for any remainder.
func (s *Server) match(o *fakeOrder) {
	s.mu.Lock()
	bk := s.books[o.InstID]
	s.mu.Unlock()
	levels := bk[1] // buy takes asks
	if o.Side == "sell" {
		levels = bk[0]
	}
	limit, _ := decimal.NewFromString(o.Px)
	crosses := func(px decimal.Decimal) bool {
		if o.OrdType == okx.OrdMarket {
			return true
		}
		if o.Side == "buy" {
			return px.LessThanOrEqual(limit)
		}
		return px.GreaterThanOrEqual(limit)
	}
	type fill struct{ px, sz decimal.Decimal }
	var fills []fill
	rem := o.remaining
	for _, l := range levels {
		px, _ := decimal.NewFromString(l[0])
		sz, _ := decimal.NewFromString(l[1])
		if !crosses(px) || !rem.IsPositive() {
			break
		}
		take := decimal.Min(rem, sz)
		fills = append(fills, fill{px, take})
		rem = rem.Sub(take)
	}

	switch {
	case o.OrdType == okx.OrdPostOnly && len(fills) > 0:
		s.finish(o, "canceled", "31", "This post-only order will take liquidity from maker orders")
		return
	case o.OrdType == okx.OrdFOK && rem.IsPositive():
		s.finish(o, "canceled", "", "FOK order not fully filled")
		return
	case o.OrdType == okx.OrdLimit || o.OrdType == okx.OrdPostOnly:
		if len(fills) == 0 {
			s.push(o.OrderUpdate)
		}
	}

	acc := decimal.Zero
	notional := decimal.Zero
	for i, f := range fills {
		t := s.trading()
		t.mu.Lock()
		t.nextTrade++
		tid := strconv.FormatInt(t.nextTrade, 10)
		acc = acc.Add(f.sz)
		notional = notional.Add(f.px.Mul(f.sz))
		o.remaining = o.remaining.Sub(f.sz)
		o.AccFillSz = acc.String()
		o.AvgPx = notional.Div(acc).Round(8).String()
		o.FillPx, o.FillSz, o.TradeID = f.px.String(), f.sz.String(), tid
		o.State = "partially_filled"
		if !o.remaining.IsPositive() {
			o.State = "filled"
		}
		o.UTime = strconv.FormatInt(time.Now().UnixMilli()+int64(i), 10)
		u := o.OrderUpdate
		t.mu.Unlock()
		s.push(u)
	}
	if o.remaining.IsPositive() && (o.OrdType == okx.OrdIOC || o.OrdType == okx.OrdMarket) {
		s.finish(o, "canceled", "17", "")
	}
}

func (s *Server) finish(o *fakeOrder, state, src, reason string) {
	t := s.trading()
	t.mu.Lock()
	o.State, o.CancelSource, o.CancelSourceReason = state, src, reason
	o.FillPx, o.FillSz, o.TradeID = "", "", ""
	u := o.OrderUpdate
	t.mu.Unlock()
	s.push(u)
}

// push sends an orders-channel update to every logged-in, subscribed private
// connection (like OKX does for each connection subscribed to "orders").
func (s *Server) push(u okx.OrderUpdate) {
	b, _ := json.Marshal(map[string]any{"arg": map[string]string{"channel": "orders", "instType": "ANY"}, "data": []okx.OrderUpdate{u}})
	t := s.trading()
	t.mu.Lock()
	ws := make([]func([]byte) error, 0, len(t.privConns))
	for _, w := range t.privConns {
		ws = append(ws, w)
	}
	t.mu.Unlock()
	for _, w := range ws {
		_ = w(b)
	}
}

// signedOK verifies OKX REST signing headers against the fake credentials.
func signedOK(r *http.Request) bool {
	ts := r.Header.Get("OK-ACCESS-TIMESTAMP")
	return r.Header.Get("OK-ACCESS-KEY") == FakeAPIKey &&
		r.Header.Get("OK-ACCESS-PASSPHRASE") == FakePassphrase &&
		r.Header.Get("OK-ACCESS-SIGN") == okx.Sign(FakeSecret, ts+r.Method+r.URL.RequestURI())
}

func writeEnvelope(w http.ResponseWriter, code, msg string, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": msg, "data": data})
}

func (s *Server) serveGetOrder(w http.ResponseWriter, r *http.Request) {
	if !signedOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		writeEnvelope(w, "50113", "Invalid Sign", []any{})
		return
	}
	u, ok := s.Order(r.URL.Query().Get("clOrdId"))
	if !ok {
		writeEnvelope(w, "51603", "Order does not exist", []any{})
		return
	}
	writeEnvelope(w, "0", "", []okx.OrderUpdate{u})
}

func (s *Server) serveAccountConfig(w http.ResponseWriter, r *http.Request) {
	if !signedOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		writeEnvelope(w, "50113", "Invalid Sign", []any{})
		return
	}
	writeEnvelope(w, "0", "", []map[string]string{{"posMode": okx.PosModeNet}})
}
