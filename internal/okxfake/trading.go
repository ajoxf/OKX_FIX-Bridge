package okxfake

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Credentials the fake accepts for private WS login and signed REST. Each
// API key is a separate sub-account (orders, pushes, fills, Cancel All After
// and balances are per key).
const (
	FakeAPIKey     = "fake-key"
	FakeSecret     = "fake-secret"
	FakePassphrase = "fake-pass"

	FakeAPIKey2     = "fake-key-2"
	FakeSecret2     = "fake-secret-2"
	FakePassphrase2 = "fake-pass-2"
)

var fakeAccounts = map[string][2]string{ // key -> secret, passphrase
	FakeAPIKey:  {FakeSecret, FakePassphrase},
	FakeAPIKey2: {FakeSecret2, FakePassphrase2},
}

// fakeOrder is the fake's view of an order (OKX units).
type fakeOrder struct {
	okx.OrderUpdate
	remaining decimal.Decimal
	acct      string // API key of the sub-account
}

type privConn struct {
	write func([]byte) error
	acct  string
}

type heldPush struct {
	acct string
	b    []byte
}

type fakeFill struct {
	okx.Fill
	acct string
}

type caaState struct {
	until time.Time
	calls []int
	timer *time.Timer
}

type acctState struct {
	cash      map[string]decimal.Decimal // ccy -> cash balance
	positions map[string]decimal.Decimal // SWAP instId -> contracts (net)
	totalEq   string
	adjEq     string
	imr       string
}

type tradingState struct {
	mu         sync.Mutex
	expired    int                   // orders dropped because expTime had passed
	orders     map[string]*fakeOrder // by clOrdId
	nextOrdID  int64
	nextTrade  int64
	dropAcks   bool   // execute but never answer the op
	loseOrders bool   // neither execute nor answer
	rejectCode string // reject next orders with this sCode
	rejectMsg  string
	privConns  map[*websocket.Conn]privConn

	holding   bool       // queue orders pushes instead of sending
	held      []heldPush // queued pushes
	fills     []fakeFill
	caa       map[string]*caaState
	accts     map[string]*acctState
	failAmend bool // amend ops are accepted but fail on the push
}

func (t *tradingState) caaFor(acct string) *caaState {
	c, ok := t.caa[acct]
	if !ok {
		c = &caaState{}
		t.caa[acct] = c
	}
	return c
}

func (t *tradingState) acct(key string) *acctState {
	a, ok := t.accts[key]
	if !ok {
		a = &acctState{cash: map[string]decimal.Decimal{
			"USDT": decimal.NewFromInt(1_000_000), "BTC": decimal.NewFromInt(10), "ETH": decimal.NewFromInt(100),
		}, positions: map[string]decimal.Decimal{}, totalEq: "1000000"}
		t.accts[key] = a
	}
	return a
}

func (s *Server) trading() *tradingState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tr == nil {
		s.tr = &tradingState{orders: map[string]*fakeOrder{}, nextOrdID: 1000, privConns: map[*websocket.Conn]privConn{},
			caa: map[string]*caaState{}, accts: map[string]*acctState{}}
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

// HoldPushes queues orders-channel pushes (true) until released (false),
// simulating pushes delayed or lost on a broken connection.
func (s *Server) HoldPushes(hold bool) {
	t := s.trading()
	t.mu.Lock()
	t.holding = hold
	held := t.held
	t.held = nil
	t.mu.Unlock()
	if !hold {
		for _, h := range held {
			s.broadcast(h.acct, h.b)
		}
	}
}

// DropHeldPushes discards queued pushes and closes every private
// connection (the pushes are lost; the bridge must reconcile).
func (s *Server) DropHeldPushes() {
	t := s.trading()
	t.mu.Lock()
	t.held = nil
	conns := make([]*websocket.Conn, 0, len(t.privConns))
	for c := range t.privConns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// FailAmends makes amend ops fail (amendResult -1 on the push).
func (s *Server) FailAmends(v bool) { t := s.trading(); t.mu.Lock(); t.failAmend = v; t.mu.Unlock() }

// FillResting fills the remainder of a resting order at its limit price.
func (s *Server) FillResting(clOrdID string) bool {
	t := s.trading()
	t.mu.Lock()
	o, ok := t.orders[clOrdID]
	if !ok || (o.State != "live" && o.State != "partially_filled") {
		t.mu.Unlock()
		return false
	}
	px, _ := decimal.NewFromString(o.Px)
	u := s.fillLocked(o, px, o.remaining, true) // resting: maker
	t.mu.Unlock()
	s.push(o.acct, u)
	return true
}

// ExternalFill records a fill that no bridge order caused (a manual trade
// in the OKX app, a liquidation, ADL). It appears only in the fills endpoint.
func (s *Server) ExternalFill(instID, side, px, sz string) string {
	return s.ExternalFillFor(FakeAPIKey, instID, side, px, sz)
}

// ExternalFillFor records an external fill on a given sub-account.
func (s *Server) ExternalFillFor(key, instID, side, px, sz string) string {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextTrade++
	t.nextOrdID++
	tid := strconv.FormatInt(t.nextTrade, 10)
	t.fills = append(t.fills, fakeFill{okx.Fill{InstID: instID, TradeID: tid, OrdID: strconv.FormatInt(t.nextOrdID, 10), Side: side,
		FillPx: px, FillSz: sz, BillID: tid, Ts: strconv.FormatInt(time.Now().UnixMilli(), 10)}, key})
	return tid
}

// CancelAllAfter returns the timeOut values received for the default
// sub-account, in order, and whether its dead-man switch is armed now.
func (s *Server) CancelAllAfter() ([]int, bool) { return s.CancelAllAfterFor(FakeAPIKey) }

// CancelAllAfterFor is CancelAllAfter for a given API key.
func (s *Server) CancelAllAfterFor(key string) ([]int, bool) {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.caaFor(key)
	return append([]int(nil), c.calls...), !c.until.IsZero()
}

// OrderAccount returns the API key of the sub-account an order was sent on.
func (s *Server) OrderAccount(clOrdID string) string {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	if o, ok := t.orders[clOrdID]; ok {
		return o.acct
	}
	return ""
}

// SetMargin sets the account-level equity fields returned by the balance
// endpoint (adjEq "" means a simple / cash account: totalEq is used).
func (s *Server) SetMargin(key, totalEq, adjEq, imr string) {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.acct(key)
	a.totalEq, a.adjEq, a.imr = totalEq, adjEq, imr
}

// SetCash sets an account's cash balance in one currency (e.g. a USDT-only
// live-test sub-account: SetCash(key, "BTC", "0")).
func (s *Server) SetCash(key, ccy, amount string) {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.acct(key).cash[ccy] = decimal.RequireFromString(amount)
}

// Orders returns the clOrdIds of every order the fake has seen.
func (s *Server) Orders() []string {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.orders))
	for id := range t.orders {
		out = append(out, id)
	}
	return out
}

// OpenOrders returns how many orders are working at the fake.
func (s *Server) OpenOrders() int {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, o := range t.orders {
		if o.State == "live" || o.State == "partially_filled" {
			n++
		}
	}
	return n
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

	loggedIn, acct := false, ""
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
			ID      string            `json:"id"`
			Op      string            `json:"op"`
			ExpTime string            `json:"expTime"`
			Args    []json.RawMessage `json:"args"`
		}
		if json.Unmarshal(msg, &req) != nil || len(req.Args) == 0 {
			continue
		}
		switch req.Op {
		case "login":
			var a okx.LoginArgs
			_ = json.Unmarshal(req.Args[0], &a)
			cr, known := fakeAccounts[a.APIKey]
			sec, _ := strconv.ParseInt(a.Timestamp, 10, 64)
			if !known || a.Passphrase != cr[1] || a.Sign != okx.Sign(cr[0], a.Timestamp+"GET/users/self/verify") ||
				s.skewed(time.Unix(sec, 0)) {
				b, _ := json.Marshal(map[string]string{"event": "error", "code": "60009", "msg": "Login failed."})
				_ = write(b)
				return
			}
			loggedIn, acct = true, a.APIKey
			b, _ := json.Marshal(map[string]string{"event": "login", "code": "0", "msg": "", "connId": "fakepriv"})
			_ = write(b)
		case "subscribe":
			if !loggedIn {
				continue
			}
			t.mu.Lock()
			t.privConns[conn] = privConn{write: write, acct: acct}
			t.mu.Unlock()
			b, _ := json.Marshal(map[string]any{"event": "subscribe", "arg": map[string]string{"channel": "orders", "instType": "ANY"}, "connId": "fakepriv"})
			_ = write(b)
		case "order":
			if !loggedIn {
				continue
			}
			var a okx.OrderArgs
			_ = json.Unmarshal(req.Args[0], &a)
			// Like OKX: WebSocket order ops identify the instrument by instIdCode.
			if a.InstID = s.instByCode(a.InstIDCode); a.InstID == "" {
				b, _ := json.Marshal(noInstIDCode(req.ID, "order", a.ClOrdID))
				_ = write(b)
				continue
			}
			if ms, err := strconv.ParseInt(req.ExpTime, 10, 64); err == nil && s.Now().After(time.UnixMilli(ms)) {
				// OKX drops a request whose expTime has passed on its clock.
				b, _ := json.Marshal(okx.OpResponse{ID: req.ID, Op: "order", Code: "1", Msg: "",
					Data: []okx.OpResult{{ClOrdID: a.ClOrdID, SCode: "50102", SMsg: "Request timeout (expTime passed)"}}})
				_ = write(b)
				s.trading().countExpired()
				continue
			}
			s.placeOrder(acct, req.ID, a, write)
		case "cancel-order":
			if !loggedIn {
				continue
			}
			var a okx.CancelArgs
			_ = json.Unmarshal(req.Args[0], &a)
			if s.instByCode(a.InstIDCode) == "" {
				b, _ := json.Marshal(noInstIDCode(req.ID, "cancel-order", a.ClOrdID))
				_ = write(b)
				continue
			}
			res := s.cancelFor(acct, a.ClOrdID, "1", "")
			b, _ := json.Marshal(opResp(req.ID, "cancel-order", a.ClOrdID, res))
			_ = write(b)
		case "amend-order":
			if !loggedIn {
				continue
			}
			var a okx.AmendArgs
			_ = json.Unmarshal(req.Args[0], &a)
			if a.InstID = s.instByCode(a.InstIDCode); a.InstID == "" {
				b, _ := json.Marshal(noInstIDCode(req.ID, "amend-order", a.ClOrdID))
				_ = write(b)
				continue
			}
			s.amend(acct, req.ID, a, write)
		}
	}
}

// placeOrder acknowledges and matches an order against the current book.
func (s *Server) placeOrder(acct, id string, a okx.OrderArgs, write func([]byte) error) {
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
	if spot := len(strings.Split(a.InstID, "-")) == 2; spot && (s.AcctLv == "3" || s.AcctLv == "4") {
		var bad string
		switch {
		case a.TdMode == "cash":
			bad = "Parameter tdMode  error" // OKX: cash is not a trade mode in multi-currency / portfolio margin
		case a.OrdType == okx.OrdMarket && a.Side == okx.Buy:
			bad = "fake: margin market buy sizes are in the quote currency" // Nexus must not send these
		case a.TgtCcy != "":
			bad = "Parameter tgtCcy error"
		}
		if bad != "" {
			b, _ := json.Marshal(okx.OpResponse{ID: id, Op: "order", Code: "1", Data: []okx.OpResult{{ClOrdID: a.ClOrdID, SCode: "51000", SMsg: bad}}})
			_ = write(b)
			return
		}
	}
	if buyLmt, _, ok := s.band(a.InstID); ok && a.Side == okx.Buy && a.Px != "" {
		if px, err := decimal.NewFromString(a.Px); err == nil && px.GreaterThan(buyLmt) {
			b, _ := json.Marshal(okx.OpResponse{ID: id, Op: "order", Code: "1", Data: []okx.OpResult{{ClOrdID: a.ClOrdID, SCode: "51137",
				SMsg: "The highest price limit for buy orders is " + buyLmt.String() + "."}}})
			_ = write(b)
			return
		}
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
		OrdType: a.OrdType, Side: string(a.Side), State: "live", AccFillSz: "0", AvgPx: ""}, remaining: sz, acct: acct}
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
	t := s.trading()
	t.mu.Lock()
	side, ordType, pxStr, rem := o.Side, o.OrdType, o.Px, o.remaining
	snapshot := o.OrderUpdate
	t.mu.Unlock()

	levels := bk[1] // buy takes asks
	if side == "sell" {
		levels = bk[0]
	}
	limit, _ := decimal.NewFromString(pxStr)
	crosses := func(px decimal.Decimal) bool {
		if ordType == okx.OrdMarket {
			return true
		}
		if side == "buy" {
			return px.LessThanOrEqual(limit)
		}
		return px.GreaterThanOrEqual(limit)
	}
	type fill struct{ px, sz decimal.Decimal }
	var fills []fill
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
	case ordType == okx.OrdPostOnly && len(fills) > 0:
		s.finish(o, "canceled", "31", "This post-only order will take liquidity from maker orders")
		return
	case ordType == okx.OrdFOK && rem.IsPositive():
		s.finish(o, "canceled", "", "FOK order not fully filled")
		return
	case ordType == okx.OrdLimit || ordType == okx.OrdPostOnly:
		if len(fills) == 0 {
			s.push(o.acct, snapshot)
		}
	}

	for _, f := range fills {
		t.mu.Lock()
		u := s.fillLocked(o, f.px, f.sz, false) // crosses the book: taker
		t.mu.Unlock()
		s.push(o.acct, u)
	}
	if rem.IsPositive() && (ordType == okx.OrdIOC || ordType == okx.OrdMarket) {
		s.finish(o, "canceled", "14", "")
	}
}

// Fee rates the fake charges (OKX's regular tier): taker 0.10%, maker 0.08%.
var (
	TakerRate = decimal.RequireFromString("0.001")
	MakerRate = decimal.RequireFromString("0.0008")
)

// feeLocked is OKX's fee for a fill: negative = charged. Spot buys pay in
// the base coin, spot sells in the quote coin, derivatives in the settle coin.
func (s *Server) feeLocked(o *fakeOrder, px, sz decimal.Decimal, maker bool) (string, string) {
	rate := TakerRate
	if maker {
		rate = MakerRate
	}
	parts := strings.Split(o.InstID, "-")
	if len(parts) == 2 {
		if o.Side == "buy" {
			return sz.Mul(rate).Neg().String(), parts[0]
		}
		return px.Mul(sz).Mul(rate).Neg().String(), parts[1]
	}
	ct := decimal.NewFromInt(1)
	for _, in := range s.instruments {
		if in.InstID == o.InstID && in.CtVal != "" {
			ct, _ = decimal.NewFromString(in.CtVal)
		}
	}
	return px.Mul(sz).Mul(ct).Mul(rate).Neg().String(), parts[1]
}

// fillLocked applies one fill to o (trading lock held) and records it.
func (s *Server) fillLocked(o *fakeOrder, px, sz decimal.Decimal, maker bool) okx.OrderUpdate {
	t := s.tr
	t.nextTrade++
	tid := strconv.FormatInt(t.nextTrade, 10)
	acc, _ := decimal.NewFromString(orZero(o.AccFillSz))
	avg, _ := decimal.NewFromString(orZero(o.AvgPx))
	notional := avg.Mul(acc).Add(px.Mul(sz))
	acc = acc.Add(sz)
	o.remaining = o.remaining.Sub(sz)
	o.AccFillSz = acc.String()
	o.AvgPx = notional.Div(acc).Round(8).String()
	o.FillPx, o.FillSz, o.TradeID = px.String(), sz.String(), tid
	o.FillFee, o.FillFeeCcy = s.feeLocked(o, px, sz, maker)
	o.ExecType = "T"
	if maker {
		o.ExecType = "M"
	}
	cum, _ := decimal.NewFromString(orZero(o.Fee))
	ff, _ := decimal.NewFromString(o.FillFee)
	o.Fee, o.FeeCcy = cum.Add(ff).String(), o.FillFeeCcy
	o.ReqID, o.AmendResult = "", ""
	o.State = "partially_filled"
	if !o.remaining.IsPositive() {
		o.State = "filled"
	}
	now := time.Now().UnixMilli()
	o.UTime = strconv.FormatInt(now, 10)
	o.FillTime = o.UTime
	t.fills = append(t.fills, fakeFill{okx.Fill{InstID: o.InstID, TradeID: tid, OrdID: o.OrdID, ClOrdID: o.ClOrdID, Side: o.Side,
		FillPx: o.FillPx, FillSz: o.FillSz, BillID: tid, Ts: o.UTime, ExecType: o.ExecType, Fee: o.FillFee, FeeCcy: o.FillFeeCcy}, o.acct})
	a := t.acct(o.acct)
	sign := decimal.NewFromInt(1)
	if o.Side == "sell" {
		sign = sign.Neg()
	}
	if parts := strings.Split(o.InstID, "-"); len(parts) == 3 && parts[2] == "SWAP" {
		a.positions[o.InstID] = a.positions[o.InstID].Add(sz.Mul(sign))
	} else if len(parts) == 2 {
		a.cash[parts[0]] = a.cash[parts[0]].Add(sz.Mul(sign))
		a.cash[parts[1]] = a.cash[parts[1]].Sub(sz.Mul(px).Mul(sign))
	}
	return o.OrderUpdate
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func (s *Server) finish(o *fakeOrder, state, src, reason string) {
	t := s.trading()
	t.mu.Lock()
	o.State, o.CancelSource, o.CancelSourceReason = state, src, reason
	o.FillPx, o.FillSz, o.TradeID = "", "", ""
	o.FillFee, o.FillFeeCcy, o.ExecType, o.FillTime = "", "", "", ""
	o.ReqID, o.AmendResult = "", ""
	u := o.OrderUpdate
	t.mu.Unlock()
	s.push(o.acct, u)
}

// push sends an orders-channel update to every logged-in, subscribed private
// connection (like OKX does for each connection subscribed to "orders").
func (s *Server) push(acct string, u okx.OrderUpdate) {
	b, _ := json.Marshal(map[string]any{"arg": map[string]string{"channel": "orders", "instType": "ANY"}, "data": []okx.OrderUpdate{u}})
	t := s.trading()
	t.mu.Lock()
	if t.holding {
		t.held = append(t.held, heldPush{acct, b})
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	s.broadcast(acct, b)
}

// broadcast sends to every subscribed connection of the sub-account.
func (s *Server) broadcast(acct string, b []byte) {
	t := s.trading()
	t.mu.Lock()
	ws := make([]func([]byte) error, 0, len(t.privConns))
	for _, pc := range t.privConns {
		if pc.acct == acct {
			ws = append(ws, pc.write)
		}
	}
	t.mu.Unlock()
	for _, w := range ws {
		_ = w(b)
	}
}

// signedOK verifies OKX REST signing headers against the fake credentials
// and returns the request body.
func (s *Server) signedOK(r *http.Request) ([]byte, bool) {
	body, _, ok := s.signedAcct(r)
	return body, ok
}

// signedAcct verifies the signature and returns the body and API key.
func (s *Server) signedAcct(r *http.Request) ([]byte, string, bool) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	ts := r.Header.Get("OK-ACCESS-TIMESTAMP")
	key := r.Header.Get("OK-ACCESS-KEY")
	cr, known := fakeAccounts[key]
	if t, err := time.Parse("2006-01-02T15:04:05.000Z", ts); err != nil || s.skewed(t) {
		return body, key, false // OKX: 50102 Timestamp request expired
	}
	return body, key, known && r.Header.Get("OK-ACCESS-PASSPHRASE") == cr[1] &&
		r.Header.Get("OK-ACCESS-SIGN") == okx.Sign(cr[0], ts+r.Method+r.URL.RequestURI()+string(body))
}

func unauthorized(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusUnauthorized)
	if _, known := fakeAccounts[r.Header.Get("OK-ACCESS-KEY")]; !known {
		writeEnvelope(w, "50111", "Invalid OK-ACCESS-KEY", []any{}) // as OKX for an unknown key
		return
	}
	writeEnvelope(w, "50113", "Invalid Sign", []any{})
}

func writeEnvelope(w http.ResponseWriter, code, msg string, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": msg, "data": data})
}

func (s *Server) serveGetOrder(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.signedOK(r); !ok {
		unauthorized(w, r)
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
	if _, ok := s.signedOK(r); !ok {
		unauthorized(w, r)
		return
	}
	lv := s.AcctLv
	if lv == "" {
		lv = "2"
	}
	writeEnvelope(w, "0", "", []map[string]string{{"posMode": okx.PosModeNet, "uid": "100000001",
		"label": "nexus-fake", "perm": "read_only,trade", "ip": "203.0.113.10", "acctLv": lv}})
}

func opResp(id, op, clOrdID string, res okx.OpResult) okx.OpResponse {
	res.ClOrdID = clOrdID
	code := "0"
	if res.SCode != "0" {
		code = "1"
	}
	return okx.OpResponse{ID: id, Op: op, Code: code, Data: []okx.OpResult{res}}
}

// cancel cancels a working order (src/reason: OKX cancelSource fields).
func (s *Server) cancel(clOrdID, src, reason string) okx.OpResult {
	return s.cancelFor("", clOrdID, src, reason)
}

// cancelFor cancels an order of the sub-account acct ("" = any).
func (s *Server) cancelFor(acct, clOrdID, src, reason string) okx.OpResult {
	t := s.trading()
	t.mu.Lock()
	o, ok := t.orders[clOrdID]
	if ok && acct != "" && o.acct != acct {
		ok = false
	}
	switch {
	case !ok:
		t.mu.Unlock()
		return okx.OpResult{SCode: "51400", SMsg: "Order cancellation failed as the order has been filled, canceled or does not exist"}
	case o.State == "filled":
		t.mu.Unlock()
		return okx.OpResult{OrdID: o.OrdID, SCode: "51402", SMsg: "Order cancellation failed as the order has been completed"}
	case o.State == "canceled":
		t.mu.Unlock()
		return okx.OpResult{OrdID: o.OrdID, SCode: "51401", SMsg: "Order cancellation failed as the order has been canceled"}
	}
	o.State, o.CancelSource, o.CancelSourceReason = "canceled", src, reason
	o.FillPx, o.FillSz, o.TradeID, o.ReqID, o.AmendResult = "", "", "", "", ""
	u := o.OrderUpdate
	t.mu.Unlock()
	s.push(o.acct, u)
	return okx.OpResult{OrdID: u.OrdID, SCode: "0"}
}

func (s *Server) amend(acct, id string, a okx.AmendArgs, write func([]byte) error) {
	t := s.trading()
	t.mu.Lock()
	o, ok := t.orders[a.ClOrdID]
	if ok && o.acct != acct {
		ok = false
	}
	if !ok || (o.State != "live" && o.State != "partially_filled") {
		t.mu.Unlock()
		b, _ := json.Marshal(opResp(id, "amend-order", a.ClOrdID, okx.OpResult{SCode: "51503", SMsg: "Order modification failed as the order has been filled, canceled or does not exist"}))
		_ = write(b)
		return
	}
	fail := t.failAmend
	if !fail {
		if a.NewPx != "" {
			o.Px = a.NewPx
		}
		if a.NewSz != "" {
			nsz, _ := decimal.NewFromString(a.NewSz)
			acc, _ := decimal.NewFromString(orZero(o.AccFillSz))
			o.Sz = a.NewSz
			o.remaining = nsz.Sub(acc)
		}
	}
	o.ReqID, o.AmendResult = a.ReqID, "0"
	o.Code, o.Msg = "0", ""
	if fail {
		o.AmendResult, o.Code, o.Msg = "-1", "51503", "Order modification failed"
	}
	o.FillPx, o.FillSz, o.TradeID = "", "", ""
	u := o.OrderUpdate
	o.ReqID, o.AmendResult, o.Code, o.Msg = "", "", "", ""
	t.mu.Unlock()
	b, _ := json.Marshal(opResp(id, "amend-order", a.ClOrdID, okx.OpResult{OrdID: u.OrdID, SCode: "0"}))
	_ = write(b)
	s.push(o.acct, u)
	if !fail {
		s.rematch(o)
	}
}

// rematch fills a resting order whose amended price now crosses the book.
func (s *Server) rematch(o *fakeOrder) {
	t := s.trading()
	t.mu.Lock()
	inst, side := o.InstID, o.Side
	t.mu.Unlock()
	s.mu.Lock()
	bk := s.books[inst]
	s.mu.Unlock()
	levels := bk[1]
	if side == "sell" {
		levels = bk[0]
	}
	for _, l := range levels {
		px, _ := decimal.NewFromString(l[0])
		sz, _ := decimal.NewFromString(l[1])
		t.mu.Lock()
		limit, _ := decimal.NewFromString(o.Px)
		cross := (side == "buy" && px.LessThanOrEqual(limit)) || (side == "sell" && px.GreaterThanOrEqual(limit))
		if !cross || !o.remaining.IsPositive() {
			t.mu.Unlock()
			return
		}
		u := s.fillLocked(o, px, decimal.Min(sz, o.remaining), false)
		t.mu.Unlock()
		s.push(o.acct, u)
	}
}

func (s *Server) serveCancelOrder(w http.ResponseWriter, r *http.Request) {
	body, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	var a okx.CancelArgs
	_ = json.Unmarshal(body, &a)
	res := s.cancelFor(key, a.ClOrdID, "1", "")
	res.ClOrdID = a.ClOrdID
	code := "0"
	if res.SCode != "0" {
		code = "1"
	}
	writeEnvelope(w, code, "", []okx.OpResult{res})
}

// serveCancelAllAfter arms or disarms the dead-man switch. When it fires,
// every working order is cancelled.
func (s *Server) serveCancelAllAfter(w http.ResponseWriter, r *http.Request) {
	body, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	var a struct {
		TimeOut string `json:"timeOut"`
	}
	_ = json.Unmarshal(body, &a)
	n, err := strconv.Atoi(a.TimeOut)
	if err != nil || (n != 0 && (n < 10 || n > 120)) {
		writeEnvelope(w, "51000", "Parameter timeOut error", []any{})
		return
	}
	t := s.trading()
	t.mu.Lock()
	c := t.caaFor(key)
	c.calls = append(c.calls, n)
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.until = time.Time{}
	trigger := time.Now()
	if n > 0 {
		c.until = time.Now().Add(time.Duration(n) * time.Second)
		trigger = c.until
		var tm *time.Timer
		tm = time.AfterFunc(time.Duration(n)*time.Second, func() {
			t.mu.Lock()
			if c.timer != tm {
				t.mu.Unlock()
				return
			}
			c.timer, c.until = nil, time.Time{}
			var live []string
			for id, o := range t.orders {
				if o.acct == key && (o.State == "live" || o.State == "partially_filled") {
					live = append(live, id)
				}
			}
			t.mu.Unlock()
			for _, id := range live {
				s.cancelFor(key, id, "0", "Order canceled by Cancel All After")
			}
		})
		c.timer = tm
	}
	t.mu.Unlock()
	writeEnvelope(w, "0", "", []map[string]string{{"triggerTime": strconv.FormatInt(trigger.UnixMilli(), 10), "ts": strconv.FormatInt(time.Now().UnixMilli(), 10)}})
}

func (s *Server) servePending(w http.ResponseWriter, r *http.Request) {
	_, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	t := s.trading()
	t.mu.Lock()
	out := []okx.OrderUpdate{}
	for _, o := range t.orders {
		if o.acct == key && (o.State == "live" || o.State == "partially_filled") {
			out = append(out, o.OrderUpdate)
		}
	}
	t.mu.Unlock()
	writeEnvelope(w, "0", "", out)
}

func (s *Server) serveFills(w http.ResponseWriter, r *http.Request) {
	_, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	t := s.trading()
	t.mu.Lock()
	out := make([]okx.Fill, 0, len(t.fills))
	for i := len(t.fills) - 1; i >= 0; i-- { // newest first
		if t.fills[i].acct != key {
			continue
		}
		out = append(out, t.fills[i].Fill)
	}
	t.mu.Unlock()
	writeEnvelope(w, "0", "", out)
}

func (s *Server) serveBalance(w http.ResponseWriter, r *http.Request) {
	_, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	t := s.trading()
	t.mu.Lock()
	a := t.acct(key)
	b := okx.Balance{TotalEq: a.totalEq, AdjEq: a.adjEq, Imr: a.imr, UTime: strconv.FormatInt(time.Now().UnixMilli(), 10)}
	for ccy, v := range a.cash {
		b.Details = append(b.Details, okx.BalanceDetail{Ccy: ccy, CashBal: v.String(), Eq: v.String(), AvailBal: v.String()})
	}
	t.mu.Unlock()
	writeEnvelope(w, "0", "", []okx.Balance{b})
}

func (s *Server) servePositions(w http.ResponseWriter, r *http.Request) {
	_, key, ok := s.signedAcct(r)
	if !ok {
		unauthorized(w, r)
		return
	}
	t := s.trading()
	t.mu.Lock()
	out := []okx.Position{}
	for inst, pos := range t.acct(key).positions {
		if !pos.IsZero() {
			out = append(out, okx.Position{InstID: inst, InstType: "SWAP", Pos: pos.String(), PosSide: "net",
				UTime: strconv.FormatInt(time.Now().UnixMilli(), 10)})
		}
	}
	t.mu.Unlock()
	writeEnvelope(w, "0", "", out)
}

// SetClockOffset skews the fake's clock (server time = local + d), as if
// the bridge host's clock were off by -d.
func (s *Server) SetClockOffset(d time.Duration) { s.clockOff.Store(int64(d)) }

// Now is the fake's server time.
func (s *Server) Now() time.Time { return time.Now().Add(time.Duration(s.clockOff.Load())) }

// skewed reports whether a request timestamp is more than 30 s from the
// fake's clock (OKX's rule for REST timestamps and WS logins).
func (s *Server) skewed(t time.Time) bool {
	d := s.Now().Sub(t)
	return d > 30*time.Second || d < -30*time.Second
}

func (s *Server) serveTime(w http.ResponseWriter, r *http.Request) {
	writeEnvelope(w, "0", "", []map[string]string{{"ts": strconv.FormatInt(s.Now().UnixMilli(), 10)}})
}

func (t *tradingState) countExpired() {
	t.mu.Lock()
	t.expired++
	t.mu.Unlock()
}

// Expired counts orders OKX dropped because their expTime had passed.
func (s *Server) Expired() int {
	t := s.trading()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.expired
}

// Prune forgets finished orders and fills older than age (long soak runs;
// real OKX keeps history, the fake does not need to).
func (s *Server) Prune(age time.Duration) {
	t := s.trading()
	cut := time.Now().Add(-age).UnixMilli()
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, o := range t.orders {
		if (o.State == "filled" || o.State == "canceled") && msOr0(o.UTime) < cut {
			delete(t.orders, id)
		}
	}
	keep := t.fills[:0]
	for _, f := range t.fills {
		if msOr0(f.Ts) >= cut {
			keep = append(keep, f)
		}
	}
	t.fills = keep
}

func msOr0(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// noInstIDCode is OKX's answer to a WebSocket order op without instIdCode.
func noInstIDCode(id, op, clOrdID string) okx.OpResponse {
	return okx.OpResponse{ID: id, Op: op, Code: "1", Msg: "Parameter instIdCode can not be empty.",
		Data: []okx.OpResult{{ClOrdID: clOrdID, SCode: "50014", SMsg: "Parameter instIdCode can not be empty."}}}
}

// serveTradeFee answers GET /api/v5/account/trade-fee: the fake's spot
// rates in OKX's form (negative = commission), one fee group.
func (s *Server) serveTradeFee(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.signedOK(r); !ok {
		unauthorized(w, r)
		return
	}
	t, m := TakerRate.Neg().String(), MakerRate.Neg().String()
	writeEnvelope(w, "0", "", []map[string]any{{"instType": r.URL.Query().Get("instType"), "level": "Lv1", "taker": t, "maker": m,
		"feeGroup": []map[string]string{{"groupId": "1", "taker": t, "maker": m}}}})
}

// band is the fake's price band of an instrument; ok=false when disabled
// or the book is empty.
func (s *Server) band(instID string) (buy, sell decimal.Decimal, ok bool) {
	if s.PriceBandPct == "" {
		return decimal.Zero, decimal.Zero, false
	}
	s.mu.Lock()
	bk := s.books[instID]
	s.mu.Unlock()
	if len(bk[0]) == 0 || len(bk[1]) == 0 {
		return decimal.Zero, decimal.Zero, false
	}
	bid, _ := decimal.NewFromString(bk[0][0][0])
	ask, _ := decimal.NewFromString(bk[1][0][0])
	mid := bid.Add(ask).Div(decimal.NewFromInt(2))
	pct := decimal.RequireFromString(s.PriceBandPct).Div(decimal.NewFromInt(100))
	one := decimal.NewFromInt(1)
	return mid.Mul(one.Add(pct)).Round(1), mid.Mul(one.Sub(pct)).Round(1), true
}

func (s *Server) servePriceLimit(w http.ResponseWriter, r *http.Request) {
	inst := r.URL.Query().Get("instId")
	buy, sell, ok := s.band(inst)
	row := map[string]any{"instType": "SPOT", "instId": inst, "enabled": ok, "ts": strconv.FormatInt(time.Now().UnixMilli(), 10)}
	if ok {
		row["buyLmt"], row["sellLmt"] = buy.String(), sell.String()
	} else {
		row["buyLmt"], row["sellLmt"] = "", ""
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "msg": "", "data": []any{row}})
}
