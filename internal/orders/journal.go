package orders

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Journal is the write-ahead journal (JetStream in production). Append must
// return only after the entry is durable on a majority of the cluster.
type Journal interface {
	Append(kind string, v any) (uint64, error)
}

// Journal record kinds. Inputs and decisions are replayed to rebuild order
// state; out.* entries are the reports the bridge decided to send (the
// outbox), resent after a failover if they never reached the FIX store.
const (
	jHubNew    = "hub.new"      // order accepted, about to be sent to OKX
	jDrop      = "order.drop"   // nothing was written to OKX after all
	jPending   = "order.pend"   // cancel / amend sent (Hub or bridge)
	jPendClear = "order.unpend" // cancel / amend abandoned
	jLost      = "order.lost"   // no record at OKX after the lookup window
	jOKXResp   = "okx.resp"     // order-op response
	jOKXUpdate = "okx.update"   // orders push, lookup or reconciliation state
	jOKXFills  = "okx.fills"    // reconciliation fills
	jOutExec   = "out.exec"     // ExecutionReport decided
	jOutCxlRej = "out.cxlrej"   // OrderCancelReject decided
	jOutUnexpl = "out.unexpl"   // unexplained fill (drop copy)
	jKill      = "risk.kill"    // kill switch on / off (audited)
)

type jFillsRec struct {
	Account string
	Fills   []okx.Fill
}

type jNewRec struct {
	N       NewOrder
	OKXID   string
	OKXType string
	Base    decimal.Decimal
	Sent    time.Time
	Account string `json:",omitempty"` // OKX sub-account (route)
}

type jPendRec struct {
	OKXID   string
	Kind    string // c, r, x
	ID      string
	ClOrdID string
	NewQty  decimal.Decimal
	NewPx   decimal.Decimal
	NewBase decimal.Decimal
	HubKey  string
}

type jIDRec struct {
	OKXID string
	Text  string `json:",omitempty"`
}

type jUpdateRec struct {
	U     okx.OrderUpdate
	Recon bool `json:",omitempty"`
}

// JournalRecord is one entry read back from the journal.
type JournalRecord struct {
	Kind string
	Time time.Time
	Data json.RawMessage
}

// Outbox is a report decided before a failover. Key identifies it in the
// FIX store (session|ExecID for reports, session|9|ClOrdID for cancel
// rejects, dropcopy|ExecID for unexplained fills).
type Outbox struct {
	Key    string
	Exec   *ExecReport
	Cxl    *CancelReject
	Unexpl *UnexplainedFill
}

// OutboxKeyExec etc. build the keys that the FIX store lookup must match.
func OutboxKeyExec(session, execID string) string { return session + "|" + execID }
func OutboxKeyCxl(session, clOrdID string) string { return session + "|9|" + clOrdID }
func OutboxKeyUnexplained(execID string) string   { return "dropcopy|" + execID }
func UnexplainedExecID(u UnexplainedFill) string {
	return "U-" + u.Account + "-" + u.InstID + "-" + u.TradeID
}

// SetJournal sets the write-ahead journal (before Run).
func (r *Router) SetJournal(j Journal) { r.d.Journal = j }

// journal appends unless replaying or no journal is configured.
func (r *Router) journal(kind string, v any) error {
	if r.d.Journal == nil || r.replaying {
		return nil
	}
	if _, err := r.d.Journal.Append(kind, v); err != nil {
		r.stats.JournalErrors++
		r.d.Log.Error("JOURNAL WRITE FAILED", "kind", kind, "err", err)
		return err
	}
	return nil
}

// ---- outbox: every report is journaled before it is sent ----

// While replaying, reports are collected (regenerated from the journaled
// inputs) instead of sent: a crash between journaling an OKX event and
// journaling its report must not lose the report.
func (r *Router) emit(rep ExecReport) {
	if r.replaying {
		r.replayOut = append(r.replayOut, Outbox{Key: OutboxKeyExec(rep.Session, rep.ExecID), Exec: &rep})
		return
	}
	_ = r.journal(jOutExec, rep) // a report is never held back for the journal
	r.d.Reporter.Report(rep)
}

func (r *Router) emitCxl(c CancelReject) {
	if r.replaying {
		r.replayOut = append(r.replayOut, Outbox{Key: OutboxKeyCxl(c.Session, c.ClOrdID), Cxl: &c})
		return
	}
	_ = r.journal(jOutCxlRej, c)
	r.d.Reporter.CancelReject(c)
}

func (r *Router) emitUnexplained(u UnexplainedFill) {
	if r.replaying {
		r.replayOut = append(r.replayOut, Outbox{Key: OutboxKeyUnexplained(UnexplainedExecID(u)), Unexpl: &u})
		return
	}
	_ = r.journal(jOutUnexpl, u)
	r.d.Reporter.Unexplained(u)
}

// ---- replay ----

// Reset forgets every order (before a replay on promotion).
func (r *Router) Reset() {
	r.doWait(func() {
		r.byOKX, r.byHub, r.reqs = map[string]*order{}, map[string]*order{}, map[string]*order{}
		r.unexplained, r.cancelQueue = map[string]time.Time{}, nil
		r.risk.kills = map[string]KillSwitch{}
	}, 5*time.Second)
}

// Replay rebuilds order state from the journal (records in journal order)
// without sending anything, and returns every report the journal implies:
// those journaled in the outbox plus those regenerated from the journaled
// OKX events, once each, in order. The caller resends those that never
// reached the FIX store.
func (r *Router) Replay(recs []JournalRecord) ([]Outbox, error) {
	var out []Outbox
	var rerr error
	ok := r.doWait(func() {
		r.replaying = true
		r.replayOut = nil
		defer func() { r.replaying, r.replayOut = false, nil }()
		seen := map[string]bool{}
		add := func(o Outbox) {
			if !seen[o.Key] {
				seen[o.Key] = true
				out = append(out, o)
			}
		}
		for i, rec := range recs {
			o, err := r.replayOne(rec)
			if err != nil {
				rerr = fmt.Errorf("journal record %d (%s): %w", i, rec.Kind, err)
				return
			}
			for _, g := range r.replayOut {
				add(g)
			}
			r.replayOut = r.replayOut[:0]
			if o != nil {
				add(*o)
			}
		}
		// Orders still in flight are resolved by lookups once active.
		now := r.d.Now()
		for _, o := range r.byOKX {
			if !o.final && !o.acked {
				o.ackDeadline = now
			}
			if o.pend != nil {
				o.pend.deadline = now.Add(r.cfg.PendingTimeout)
			}
		}
	}, 5*time.Minute)
	if !ok {
		return nil, fmt.Errorf("replay timed out")
	}
	return out, rerr
}

// Resend sends reports decided before a failover that never reached the FIX
// store, flagged PossResend.
func (r *Router) Resend(items []Outbox) {
	r.doWait(func() {
		for _, it := range items {
			switch {
			case it.Exec != nil:
				rep := *it.Exec
				rep.PossResend = true
				r.d.Reporter.Report(rep)
			case it.Cxl != nil:
				r.d.Reporter.CancelReject(*it.Cxl)
			case it.Unexpl != nil:
				r.d.Reporter.Unexplained(*it.Unexpl)
			}
		}
	}, 30*time.Second)
}

func (r *Router) replayOne(rec JournalRecord) (*Outbox, error) {
	switch rec.Kind {
	case jHubNew:
		var v jNewRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		ent, ok := r.d.Instruments.ByHub(v.N.Symbol)
		if !ok {
			r.d.Log.Error("replay: order for a symbol no longer configured", "symbol", v.N.Symbol, "clOrdId", v.OKXID)
			return nil, nil
		}
		key := hubKey(v.N.Session, v.N.ClOrdID)
		acct := v.Account
		if acct == "" {
			acct = ent.Config.Account
		}
		o := &order{in: v.N, ent: ent, account: acct, okxID: v.OKXID, okxType: v.OKXType, baseQty: v.Base, trades: map[string]bool{},
			sentAt: v.Sent, ackDeadline: v.Sent.Add(r.cfg.AckTimeout), status: StatusNew, hubKeys: []string{key}}
		r.byOKX[v.OKXID] = o
		r.byHub[key] = o
	case jDrop:
		var v jIDRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		if o, ok := r.byOKX[v.OKXID]; ok {
			delete(r.byOKX, v.OKXID)
			for _, k := range o.hubKeys {
				delete(r.byHub, k)
			}
		}
	case jPending:
		var v jPendRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		o, ok := r.byOKX[v.OKXID]
		if !ok {
			return nil, nil
		}
		o.pend = &pending{kind: v.Kind[0], id: v.ID, clOrdID: v.ClOrdID, newQty: v.NewQty, newPx: v.NewPx, newBase: v.NewBase}
		r.reqs[v.ID] = o
		if v.HubKey != "" {
			r.byHub[v.HubKey] = o
			o.hubKeys = append(o.hubKeys, v.HubKey)
		}
	case jPendClear:
		var v jIDRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		if o, ok := r.byOKX[v.OKXID]; ok && o.pend != nil {
			delete(r.reqs, o.pend.id)
			o.pend = nil
		}
	case jLost:
		var v jIDRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		if o, ok := r.byOKX[v.OKXID]; ok {
			r.finishRejected(o, v.Text)
		}
	case jOKXResp:
		var v okx.OpResponse
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		r.onResponse(v)
	case jOKXUpdate:
		var v jUpdateRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		if o, ok := r.byOKX[v.U.ClOrdID]; ok {
			r.apply(o, v.U)
		}
	case jOKXFills:
		var v jFillsRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		r.onFills(fillsEvent{account: v.Account, fills: v.Fills})
	case jKill:
		var k KillSwitch
		if err := json.Unmarshal(rec.Data, &k); err != nil {
			return nil, err
		}
		r.applyKill(k, false)
	case jOutExec:
		var v ExecReport
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		return &Outbox{Key: OutboxKeyExec(v.Session, v.ExecID), Exec: &v}, nil
	case jOutCxlRej:
		var v CancelReject
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		return &Outbox{Key: OutboxKeyCxl(v.Session, v.ClOrdID), Cxl: &v}, nil
	case jOutUnexpl:
		var v UnexplainedFill
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		return &Outbox{Key: OutboxKeyUnexplained(UnexplainedExecID(v)), Unexpl: &v}, nil
	}
	return nil, nil
}

// Exported names of journal record kinds and payloads, for readers of the
// journal (the Postgres projection).
const (
	KindHubNew    = jHubNew
	KindOKXUpdate = jOKXUpdate
	KindOKXFills  = jOKXFills
	KindOutExec   = jOutExec
	KindOutCxlRej = jOutCxlRej
	KindOutUnexpl = jOutUnexpl
	KindKill      = jKill
)

type (
	// NewRecord is the payload of KindHubNew.
	NewRecord = jNewRec
	// UpdateRecord is the payload of KindOKXUpdate.
	UpdateRecord = jUpdateRec
	// FillsRecord is the payload of KindOKXFills.
	FillsRecord = jFillsRec
)
