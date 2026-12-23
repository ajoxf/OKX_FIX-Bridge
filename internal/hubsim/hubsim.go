// Package hubsim is a FIX 4.4 initiator that behaves like the oneZero Hub
// connecting to an LP: it opens the Quote and Trade sessions with a Logon
// password. It is used by cmd/hub-sim and by integration tests. Later
// milestones add MarketDataRequest and order flows.
package hubsim

import (
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/quickfixgo/quickfix"
	qcfg "github.com/quickfixgo/quickfix/config"
)

// Session describes one initiator session. CompIDs are from the Hub's side:
// SenderCompID is the Hub (e.g. API-MentoMarkets_OKX_T) and TargetCompID is
// the bridge (e.g. OKXBridge_T).
type Session struct {
	Name         string
	SenderCompID string
	TargetCompID string
	Host         string
	Port         int
	Password     string
	// AltPorts are failover ports (oneZero host list), on AltHosts[i] when
	// given, else on Host.
	AltPorts []int
	AltHosts []string
	// KeepSeqNums: do not reset sequence numbers on Logon (like a Hub that
	// continues its sessions across reconnects and failovers).
	KeepSeqNums bool
	// BeginString defaults to FIX.4.4; "FIX.4.3" behaves like FXCubic.
	BeginString string
	// DataDictionary overrides Start's dictionary for this session.
	DataDictionary string
	// Username is sent in Logon tag 553 when set (FXCubic).
	Username string
}

// Event is a session state change.
type Event struct {
	Session  string
	LoggedOn bool
	Text     string
}

// Quote is a MarketDataSnapshotFullRefresh (W) or a reject (Y) received.
type Quote struct {
	Session  string
	MDReqID  string
	Symbol   string
	Bids     []Level
	Asks     []Level
	Rejected bool
	Text     string
}

// Exec is an ExecutionReport (8) received on the trade session.
type Exec struct {
	Session                          string
	ClOrdID, OrigClOrdID             string
	OrderID, ExecID                  string
	ExecType, OrdStatus              string
	Symbol, Side, OrderQty, Price    string
	CumQty, LeavesQty, AvgPx         string
	LastPx, LastQty, Text, DeliverTo string
	SecondaryClOrdID                 string // 526 (FXCubic)
	PossResend, PossDup              bool
	Unexplained                      bool // drop copy tag 20001=Y
}

// CancelReject is an OrderCancelReject (9) received.
type CancelReject struct {
	ClOrdID, OrigClOrdID, OrderID string
	OrdStatus, ResponseTo, Reason string
	Text                          string
}

// Level is one quote entry.
type Level struct{ Px, Qty string }

// Client is a running hub simulator.
type Client struct {
	init   *quickfix.Initiator
	app    *simApp
	Events chan Event
	Quotes chan Quote
	Execs  chan Exec
	// DropCopy receives ExecutionReports from a session named "dropcopy".
	DropCopy chan Exec
	Rejects  chan CancelReject
}

type simApp struct {
	byID   map[quickfix.SessionID]Session
	byName map[string]quickfix.SessionID
	events chan Event
	quotes chan Quote
	execs  chan Exec
	dc     chan Exec
	rejs   chan CancelReject
	log    *slog.Logger
}

func (a *simApp) emit(e Event) {
	select {
	case a.events <- e:
	default: // never block the FIX engine
	}
}

func (a *simApp) OnCreate(quickfix.SessionID) {}
func (a *simApp) OnLogon(id quickfix.SessionID) {
	a.log.Info("hub-sim logged on", "session", a.byID[id].Name)
	a.emit(Event{Session: a.byID[id].Name, LoggedOn: true})
}
func (a *simApp) OnLogout(id quickfix.SessionID) {
	a.log.Info("hub-sim logged out", "session", a.byID[id].Name)
	a.emit(Event{Session: a.byID[id].Name, LoggedOn: false})
}

// ToAdmin adds the Logon password (tag 554).
func (a *simApp) ToAdmin(m *quickfix.Message, id quickfix.SessionID) {
	if mt, _ := m.Header.GetString(35); mt == "A" {
		m.Body.SetString(554, a.byID[id].Password)
		if u := a.byID[id].Username; u != "" {
			m.Body.SetString(553, u)
		}
	}
}
func (a *simApp) ToApp(*quickfix.Message, quickfix.SessionID) error { return nil }
func (a *simApp) FromAdmin(m *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	if mt, _ := m.Header.GetString(35); mt == "5" {
		txt, _ := m.Body.GetString(58)
		a.emit(Event{Session: a.byID[id].Name, Text: "logout: " + txt})
	}
	return nil
}
func (a *simApp) FromApp(m *quickfix.Message, id quickfix.SessionID) quickfix.MessageRejectError {
	mt, _ := m.Header.GetString(35)
	switch mt {
	case "W":
		q := Quote{Session: a.byID[id].Name}
		q.MDReqID, _ = m.Body.GetString(262)
		q.Symbol, _ = m.Body.GetString(55)
		g := quickfix.NewRepeatingGroup(268, quickfix.GroupTemplate{
			quickfix.GroupElement(269), quickfix.GroupElement(270), quickfix.GroupElement(271), quickfix.GroupElement(290)})
		if m.Body.Has(268) {
			if err := m.Body.GetGroup(g); err != nil {
				return err
			}
		}
		for i := 0; i < g.Len(); i++ {
			e := g.Get(i)
			typ, _ := e.GetString(269)
			px, _ := e.GetString(270)
			sz, _ := e.GetString(271)
			if typ == "0" {
				q.Bids = append(q.Bids, Level{px, sz})
			} else if typ == "1" {
				q.Asks = append(q.Asks, Level{px, sz})
			}
		}
		a.quote(q)
	case "8":
		e := Exec{Session: a.byID[id].Name}
		get := func(tag quickfix.Tag) string { v, _ := m.Body.GetString(tag); return v }
		hdr := func(tag quickfix.Tag) string { v, _ := m.Header.GetString(tag); return v }
		e.ClOrdID, e.OrigClOrdID, e.OrderID, e.ExecID = get(11), get(41), get(37), get(17)
		e.ExecType, e.OrdStatus = get(150), get(39)
		e.Symbol, e.Side, e.OrderQty, e.Price = get(55), get(54), get(38), get(44)
		e.CumQty, e.LeavesQty, e.AvgPx = get(14), get(151), get(6)
		e.LastPx, e.LastQty, e.Text = get(31), get(32), get(58)
		e.DeliverTo = hdr(128)
		e.SecondaryClOrdID = get(526)
		e.PossResend, e.PossDup = hdr(97) == "Y", hdr(43) == "Y"
		e.Unexplained = get(20001) == "Y"
		out := a.execs
		if e.Session == "dropcopy" {
			out = a.dc
		}
		select {
		case out <- e:
		default:
		}
	case "9":
		get := func(tag quickfix.Tag) string { v, _ := m.Body.GetString(tag); return v }
		r := CancelReject{ClOrdID: get(11), OrigClOrdID: get(41), OrderID: get(37), OrdStatus: get(39),
			ResponseTo: get(434), Reason: get(102), Text: get(58)}
		select {
		case a.rejs <- r:
		default:
		}
	case "Y":
		q := Quote{Session: a.byID[id].Name, Rejected: true}
		q.MDReqID, _ = m.Body.GetString(262)
		q.Text, _ = m.Body.GetString(58)
		a.quote(q)
	}
	return nil
}

func (a *simApp) quote(q Quote) {
	select {
	case a.quotes <- q:
	default: // drop when the consumer is slow; tests read promptly
	}
}

// Start connects all sessions (plain TCP; TLS support is added with the
// conformance milestone).
func Start(log *slog.Logger, heartbeat int, dataDictionary string, sessions []Session) (*Client, error) {
	if log == nil {
		log = slog.Default()
	}
	st := quickfix.NewSettings()
	g := st.GlobalSettings()
	g.Set(qcfg.BeginString, "FIX.4.4")
	g.Set(qcfg.HeartBtInt, strconv.Itoa(heartbeat))
	g.Set(qcfg.ReconnectInterval, "1")
	g.Set(qcfg.ResetOnLogon, "Y")
	g.Set(qcfg.StartTime, "00:00:00")
	g.Set(qcfg.EndTime, "00:00:00")
	if dataDictionary != "" {
		g.Set(qcfg.DataDictionary, dataDictionary) // needed to parse repeating groups
	}
	app := &simApp{byID: map[quickfix.SessionID]Session{}, byName: map[string]quickfix.SessionID{},
		events: make(chan Event, 64), quotes: make(chan Quote, 4096), execs: make(chan Exec, 4096),
		dc: make(chan Exec, 4096), rejs: make(chan CancelReject, 1024), log: log}
	for _, s := range sessions {
		ss := quickfix.NewSessionSettings()
		ss.Set(qcfg.SenderCompID, s.SenderCompID)
		ss.Set(qcfg.TargetCompID, s.TargetCompID)
		ss.Set(qcfg.SocketConnectHost, s.Host)
		ss.Set(qcfg.SocketConnectPort, strconv.Itoa(s.Port))
		if s.BeginString != "" {
			ss.Set(qcfg.BeginString, s.BeginString)
		}
		if s.DataDictionary != "" {
			ss.Set(qcfg.DataDictionary, s.DataDictionary)
		}
		for i, p := range s.AltPorts {
			h := s.Host
			if i < len(s.AltHosts) && s.AltHosts[i] != "" {
				h = s.AltHosts[i]
			}
			ss.Set(qcfg.SocketConnectHost+strconv.Itoa(i+1), h)
			ss.Set(qcfg.SocketConnectPort+strconv.Itoa(i+1), strconv.Itoa(p))
		}
		if s.KeepSeqNums {
			ss.Set(qcfg.ResetOnLogon, "N")
		}
		id, err := st.AddSession(ss)
		if err != nil {
			return nil, fmt.Errorf("session %s: %w", s.Name, err)
		}
		app.byID[id] = s
		app.byName[s.Name] = id
	}
	in, err := quickfix.NewInitiator(app, lockedStoreFactory{quickfix.NewMemoryStoreFactory()}, st, quickfix.NewNullLogFactory())
	if err != nil {
		return nil, err
	}
	if err := in.Start(); err != nil {
		return nil, err
	}
	return &Client{init: in, app: app, Events: app.events, Quotes: app.quotes, Execs: app.execs, DropCopy: app.dc, Rejects: app.rejs}, nil
}

// Stop disconnects all sessions.
func (c *Client) Stop() { c.init.Stop() }

// WaitLogon waits until every named session has logged on.
func (c *Client) WaitLogon(timeout time.Duration, names ...string) error {
	pending := map[string]bool{}
	for _, n := range names {
		pending[n] = true
	}
	deadline := time.After(timeout)
	for len(pending) > 0 {
		select {
		case e := <-c.Events:
			if e.LoggedOn {
				delete(pending, e.Session)
			}
		case <-deadline:
			return fmt.Errorf("timed out waiting for logon of %v", keys(pending))
		}
	}
	return nil
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// SubscribeMD sends a MarketDataRequest (V) for symbols on the named session.
// subType: "1" subscribe, "2" unsubscribe, "0" snapshot only.
func (c *Client) SubscribeMD(session, mdReqID, subType string, depth int, symbols ...string) error {
	id, ok := c.app.byName[session]
	if !ok {
		return fmt.Errorf("unknown session %q", session)
	}
	m := quickfix.NewMessage()
	m.Header.SetString(35, "V")
	m.Body.SetString(262, mdReqID)
	m.Body.SetString(263, subType)
	m.Body.SetInt(264, depth)
	m.Body.SetString(265, "0") // full refresh
	types := quickfix.NewRepeatingGroup(267, quickfix.GroupTemplate{quickfix.GroupElement(269)})
	types.Add().SetString(269, "0")
	types.Add().SetString(269, "1")
	m.Body.SetGroup(types)
	syms := quickfix.NewRepeatingGroup(146, quickfix.GroupTemplate{quickfix.GroupElement(55)})
	for _, s := range symbols {
		syms.Add().SetString(55, s)
	}
	m.Body.SetGroup(syms)
	return quickfix.SendToTarget(m, id)
}

// Order describes a NewOrderSingle to send.
type Order struct {
	ClOrdID, Symbol     string
	Side, OrdType, TIF  string // FIX codes, e.g. "1", "2", "3"
	Qty, Price          string // Price empty for market orders
	Account, OnBehalfOf string
	ExecInst            string
	LinkID              string // ClOrdLinkID (583), FXCubic
}

// SendOrder sends a NewOrderSingle (D) on the named session.
func (c *Client) SendOrder(session string, o Order) error {
	id, ok := c.app.byName[session]
	if !ok {
		return fmt.Errorf("unknown session %q", session)
	}
	m := quickfix.NewMessage()
	m.Header.SetString(35, "D")
	if o.OnBehalfOf != "" {
		m.Header.SetString(115, o.OnBehalfOf)
	}
	m.Body.SetString(11, o.ClOrdID)
	m.Body.SetString(55, o.Symbol)
	m.Body.SetString(54, o.Side)
	m.Body.SetString(38, o.Qty)
	m.Body.SetString(40, o.OrdType)
	if o.Price != "" {
		m.Body.SetString(44, o.Price)
	}
	if o.TIF != "" {
		m.Body.SetString(59, o.TIF)
	}
	if o.Account != "" {
		m.Body.SetString(1, o.Account)
	}
	if o.ExecInst != "" {
		m.Body.SetString(18, o.ExecInst)
	}
	if o.LinkID != "" {
		m.Body.SetString(583, o.LinkID)
	}
	if id.BeginString == "FIX.4.3" {
		m.Body.SetString(21, "1") // HandlInst, required in FIX 4.3
	}
	m.Body.SetString(60, time.Now().UTC().Format("20060102-15:04:05.000"))
	return quickfix.SendToTarget(m, id)
}

// Cancel describes an OrderCancelRequest (F).
type Cancel struct {
	ClOrdID, OrigClOrdID, Symbol, Side, Qty string
	Account, OnBehalfOf                     string
}

// SendCancel sends an OrderCancelRequest (F).
func (c *Client) SendCancel(session string, x Cancel) error {
	id, ok := c.app.byName[session]
	if !ok {
		return fmt.Errorf("unknown session %q", session)
	}
	m := quickfix.NewMessage()
	m.Header.SetString(35, "F")
	if x.OnBehalfOf != "" {
		m.Header.SetString(115, x.OnBehalfOf)
	}
	m.Body.SetString(11, x.ClOrdID)
	m.Body.SetString(41, x.OrigClOrdID)
	m.Body.SetString(55, x.Symbol)
	m.Body.SetString(54, x.Side)
	m.Body.SetString(38, x.Qty) // required by FIX 4.4 on 35=F
	if x.Account != "" {
		m.Body.SetString(1, x.Account)
	}
	m.Body.SetString(60, time.Now().UTC().Format("20060102-15:04:05.000"))
	return quickfix.SendToTarget(m, id)
}

// Replace describes an OrderCancelReplaceRequest (G).
type Replace struct {
	ClOrdID, OrigClOrdID, Symbol, Side string
	OrdType, TIF, Qty, Price           string
	Account, OnBehalfOf                string
}

// SendReplace sends an OrderCancelReplaceRequest (G).
func (c *Client) SendReplace(session string, x Replace) error {
	id, ok := c.app.byName[session]
	if !ok {
		return fmt.Errorf("unknown session %q", session)
	}
	m := quickfix.NewMessage()
	m.Header.SetString(35, "G")
	if x.OnBehalfOf != "" {
		m.Header.SetString(115, x.OnBehalfOf)
	}
	m.Body.SetString(11, x.ClOrdID)
	m.Body.SetString(41, x.OrigClOrdID)
	m.Body.SetString(55, x.Symbol)
	m.Body.SetString(54, x.Side)
	m.Body.SetString(38, x.Qty)
	m.Body.SetString(40, x.OrdType)
	if x.Price != "" {
		m.Body.SetString(44, x.Price)
	}
	if x.TIF != "" {
		m.Body.SetString(59, x.TIF)
	}
	if x.Account != "" {
		m.Body.SetString(1, x.Account)
	}
	m.Body.SetString(60, time.Now().UTC().Format("20060102-15:04:05.000"))
	return quickfix.SendToTarget(m, id)
}

// SendStatus sends an OrderStatusRequest (H).
func (c *Client) SendStatus(session, clOrdID, symbol, side string) error {
	id, ok := c.app.byName[session]
	if !ok {
		return fmt.Errorf("unknown session %q", session)
	}
	m := quickfix.NewMessage()
	m.Header.SetString(35, "H")
	m.Body.SetString(11, clOrdID)
	m.Body.SetString(55, symbol)
	m.Body.SetString(54, side)
	return quickfix.SendToTarget(m, id)
}
