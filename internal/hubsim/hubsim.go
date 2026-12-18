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
}

// Event is a session state change.
type Event struct {
	Session  string
	LoggedOn bool
	Text     string
}

// Client is a running hub simulator.
type Client struct {
	init   *quickfix.Initiator
	Events chan Event
}

type simApp struct {
	byID   map[quickfix.SessionID]Session
	events chan Event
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
func (a *simApp) FromApp(*quickfix.Message, quickfix.SessionID) quickfix.MessageRejectError {
	return nil
}

// Start connects all sessions (plain TCP; TLS support is added with the
// conformance milestone).
func Start(log *slog.Logger, heartbeat int, sessions []Session) (*Client, error) {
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
	app := &simApp{byID: map[quickfix.SessionID]Session{}, events: make(chan Event, 64), log: log}
	for _, s := range sessions {
		ss := quickfix.NewSessionSettings()
		ss.Set(qcfg.SenderCompID, s.SenderCompID)
		ss.Set(qcfg.TargetCompID, s.TargetCompID)
		ss.Set(qcfg.SocketConnectHost, s.Host)
		ss.Set(qcfg.SocketConnectPort, strconv.Itoa(s.Port))
		id, err := st.AddSession(ss)
		if err != nil {
			return nil, fmt.Errorf("session %s: %w", s.Name, err)
		}
		app.byID[id] = s
	}
	in, err := quickfix.NewInitiator(app, quickfix.NewMemoryStoreFactory(), st, quickfix.NewNullLogFactory())
	if err != nil {
		return nil, err
	}
	if err := in.Start(); err != nil {
		return nil, err
	}
	return &Client{init: in, Events: app.events}, nil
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
