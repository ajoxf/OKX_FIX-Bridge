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

// JournalAck is the pending outcome of an asynchronous append.
type JournalAck interface {
	Wait() (uint64, error)
}

// JournalItem is one record of a batch.
type JournalItem struct {
	Kind string
	Data json.RawMessage
}

// AsyncJournal is implemented by journals that support group commit: the
// records of a batch of events are stored as one message with one
// acknowledgement, and nothing leaves the bridge before it.
type AsyncJournal interface {
	Journal
	AppendBatch(items []JournalItem) (JournalAck, error)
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
	jSnapshot  = "state.snap"   // live orders and kill switches (outlive the retention window)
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
	OKXBase decimal.Decimal `json:",omitempty"` // grossed-up spot buy sent to OKX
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
	NewOKX  decimal.Decimal `json:",omitempty"`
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
	At     time.Time // journal time of the record that decided it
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
// A journal that also implements AsyncJournal gets group commit.
func (r *Router) SetJournal(j Journal) {
	r.d.Journal = j
	r.async, _ = j.(AsyncJournal)
}

// journal appends unless replaying or no journal is configured. In a batch
// (group commit) the record is buffered and published with the rest of the
// batch as one message; effects that depend on it wait (see after).
// Otherwise it waits for the acknowledgement.
func (r *Router) journal(kind string, v any) error {
	if r.d.Journal == nil || r.replaying {
		return nil
	}
	if r.batching {
		d, err := json.Marshal(v)
		if err != nil {
			r.stats.JournalErrors++
			r.d.Log.Error("JOURNAL WRITE FAILED", "kind", kind, "err", err)
			return err
		}
		r.pending = append(r.pending, JournalItem{Kind: kind, Data: d})
		return nil
	}
	if _, err := r.d.Journal.Append(kind, v); err != nil {
		r.stats.JournalErrors++
		r.d.Log.Error("JOURNAL WRITE FAILED", "kind", kind, "err", err)
		return err
	}
	return nil
}

// journalNow appends and waits, for rare actions (cancel, amend, kill
// switch) whose caller acts on the outcome at once. Effects queued before it
// run first, so OKX and the Hub see everything in order.
func (r *Router) journalNow(kind string, v any) error {
	if err := r.journal(kind, v); err != nil || !r.batching {
		return err
	}
	idx := len(r.pending) - 1
	failedAt := r.drainRound()
	r.drain()
	if failedAt >= 0 && failedAt <= idx {
		return fmt.Errorf("journal unavailable")
	}
	return nil
}

// effect is an action that leaves the bridge (a send to OKX, a report to the
// Hub). It runs only after the journal records before it are durable; if one
// of them failed, fail runs instead.
type effect struct {
	run, fail func()
	after     int // records of the round it depends on (a prefix of r.pending)
}

// after runs run once every journal record appended so far is durable, or
// fail if one of them (or jerr, a synchronous failure) failed.
func (r *Router) after(run, fail func(), jerr error) {
	switch {
	case jerr != nil:
		fail()
	case r.batching:
		r.effects = append(r.effects, effect{run: run, fail: fail, after: len(r.pending)})
	default:
		run()
	}
}

func (r *Router) beginBatch() {
	r.batching = r.async != nil && !r.replaying
}

// maxBatchBytes keeps one journal message well under the NATS payload limit
// (1 MB by default); a larger batch is split into several messages.
const maxBatchBytes = 256 << 10

// drainRound publishes the buffered records (one message per chunk), waits
// for them, then runs the queued effects in order, failing those that
// depend on a failed record. It returns the index of the first failed
// record, or -1.
func (r *Router) drainRound() int {
	items, effects := r.pending, r.effects
	r.pending, r.effects = nil, nil
	type chunk struct {
		start int
		ack   JournalAck
		err   error
	}
	var chunks []chunk
	for i := 0; i < len(items); {
		j, size := i, 0
		for j < len(items) && (j == i || size+len(items[j].Data) < maxBatchBytes) {
			size += len(items[j].Data) + 64
			j++
		}
		ack, err := r.async.AppendBatch(items[i:j])
		chunks = append(chunks, chunk{start: i, ack: ack, err: err})
		i = j
	}
	failedAt := -1
	for _, c := range chunks {
		err := c.err
		if err == nil {
			_, err = c.ack.Wait()
		}
		if err != nil && failedAt < 0 {
			failedAt = c.start
			r.stats.JournalErrors++
			r.d.Log.Error("JOURNAL WRITE FAILED", "records", len(items)-c.start, "err", err)
		}
	}
	for _, e := range effects {
		if failedAt >= 0 && e.after > failedAt {
			e.fail()
		} else {
			e.run()
		}
	}
	return failedAt
}

// drain repeats drainRound until no records or effects are left (effects
// may journal and queue more effects).
func (r *Router) drain() {
	for len(r.pending) > 0 || len(r.effects) > 0 {
		r.drainRound()
	}
}

// flushKeep makes everything so far durable and sent, staying in the batch
// (for calls whose caller waits for their effects).
func (r *Router) flushKeep() {
	if r.batching {
		r.drain()
	}
}

// flush ends a batch: every journal entry is durable and every effect has
// run when it returns.
func (r *Router) flush() {
	if r.batching {
		r.drain()
	}
	r.batching = false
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
	// A report waits for its journal write (and every earlier one in the
	// batch). If the write fails: a report that carries a fill is held and
	// sent once its record is written (write-ahead: the fill is safe at
	// OKX meanwhile); a report without a fill (reject, cancel, new) is sent
	// at once, as holding it back would leave the counterparty guessing
	// (DEVIATIONS #34).
	r.noteReport(rep)
	send := func() { r.d.Reporter.Report(rep) }
	fail := send
	if rep.LastQty != "" {
		fail = func() { r.journalLater(jOutExec, rep, send, "fill report "+rep.ExecID) }
	}
	r.after(send, fail, r.journal(jOutExec, rep))
}

func (r *Router) emitCxl(c CancelReject) {
	if r.replaying {
		r.replayOut = append(r.replayOut, Outbox{Key: OutboxKeyCxl(c.Session, c.ClOrdID), Cxl: &c})
		return
	}
	send := func() { r.d.Reporter.CancelReject(c) }
	r.after(send, send, r.journal(jOutCxlRej, c))
}

func (r *Router) emitUnexplained(u UnexplainedFill) {
	if r.replaying {
		r.replayOut = append(r.replayOut, Outbox{Key: OutboxKeyUnexplained(UnexplainedExecID(u)), Unexpl: &u})
		return
	}
	send := func() { r.d.Reporter.Unexplained(u) }
	r.after(send, send, r.journal(jOutUnexpl, u))
}

// ---- snapshots: state that must outlive the journal's retention ----

// The journal keeps 72 h. A kill switch or a resting order can live longer,
// so the active node writes their state as snapshot records every
// Config.SnapshotEvery; a replay that no longer has the original records
// rebuilds them from the latest snapshot.

type jSnapRec struct {
	First  bool          // the first record of a snapshot: kill switches are exactly these
	Kills  []KillSwitch  `json:",omitempty"`
	Orders []jOrderState `json:",omitempty"`
}

type jOrderState struct {
	New     jNewRec
	HubKeys []string
	OrdID   string
	AvgPx   string
	CumBase decimal.Decimal
	OKXCum  decimal.Decimal `json:",omitempty"`
	FillSum decimal.Decimal
	Trades  []string
	Status  byte
	Acked   bool
	SentNew bool
}

const ordersPerSnapshot = 200

// Snapshot journals the live orders and kill switches (active node).
func (r *Router) Snapshot() error {
	var err error
	if !r.do(func() { err = r.snapshot() }) {
		return fmt.Errorf("order router busy")
	}
	return err
}

func (r *Router) snapshot() error {
	if r.fenced.Load() || r.d.Journal == nil {
		return nil
	}
	recs := []jSnapRec{{First: true}}
	for _, k := range r.risk.kills {
		recs[0].Kills = append(recs[0].Kills, k)
	}
	for _, o := range r.live {
		last := &recs[len(recs)-1]
		if len(last.Orders) >= ordersPerSnapshot {
			recs = append(recs, jSnapRec{})
			last = &recs[len(recs)-1]
		}
		st := jOrderState{New: jNewRec{N: o.in, OKXID: o.okxID, OKXType: o.okxType, Base: o.baseQty, OKXBase: o.okxBase, Sent: o.sentAt, Account: o.account},
			HubKeys: o.hubKeys, OrdID: o.ordID, AvgPx: o.avgPx, CumBase: o.cumBase, OKXCum: o.okxCum, FillSum: o.fillSum,
			Status: o.status, Acked: o.acked, SentNew: o.sentNew}
		for t := range o.trades {
			st.Trades = append(st.Trades, t)
		}
		last.Orders = append(last.Orders, st)
	}
	for _, rec := range recs {
		if err := r.journalNow(jSnapshot, rec); err != nil {
			return err
		}
	}
	return nil
}

// applySnapshot sets kill switches and order states from a snapshot record
// (replay). Later records apply on top, as usual.
func (r *Router) applySnapshot(v jSnapRec) {
	if v.First {
		r.risk.kills = map[string]KillSwitch{}
		for _, k := range v.Kills {
			r.risk.kills[k.key()] = k
		}
	}
	for _, st := range v.Orders {
		o, ok := r.byOKX[st.New.OKXID]
		if !ok {
			ent, found := r.d.Instruments.ByHub(st.New.N.Symbol)
			if !found {
				r.d.Log.Error("replay: snapshot order for a symbol no longer configured", "symbol", st.New.N.Symbol, "clOrdId", st.New.OKXID)
				continue
			}
			acct := st.New.Account
			if acct == "" {
				acct = ent.Config.Account
			}
			o = &order{in: st.New.N, ent: ent, account: acct, okxID: st.New.OKXID, okxType: st.New.OKXType, baseQty: st.New.Base, okxBase: st.New.OKXBase,
				sentAt: st.New.Sent, ackDeadline: st.New.Sent.Add(r.cfg.AckTimeout)}
			r.byOKX[o.okxID] = o
		}
		o.hubKeys = st.HubKeys
		for _, k := range st.HubKeys {
			r.byHub[k] = o
		}
		o.ordID, o.avgPx, o.cumBase, o.fillSum = st.OrdID, st.AvgPx, st.CumBase, st.FillSum
		o.okxBase, o.okxCum = st.New.OKXBase, st.OKXCum
		o.status, o.acked, o.sentNew, o.final = st.Status, st.Acked, st.SentNew, false
		o.trades = map[string]bool{}
		for _, t := range st.Trades {
			o.trades[t] = true
		}
		r.syncWorking(o)
	}
}

// ---- backlog: journal records to write once the journal is back ----

// backlogItem is a journal record that could not be written. then, if set,
// is the effect that waits for it (a fill report).
type backlogItem struct {
	kind string
	v    any
	then func()
	what string
}

// maxBacklog bounds the backlog. Past it, a waiting effect runs without its
// record (logged as an error), so a fill report is never lost.
const maxBacklog = 100000

func (r *Router) journalLater(kind string, v any, then func(), what string) {
	if r.d.Journal == nil || r.replaying {
		if then != nil {
			then()
		}
		return
	}
	if len(r.backlog) >= maxBacklog {
		r.d.Log.Error("JOURNAL BACKLOG FULL: effect runs without its journal record", "what", what)
		if then != nil {
			then()
		}
		return
	}
	r.d.Log.Error("journal write failed; held until the journal is back", "what", what, "backlog", len(r.backlog)+1)
	r.backlog = append(r.backlog, backlogItem{kind: kind, v: v, then: then, what: what})
}

// retryBacklog writes held records in order (at most once a second while
// the journal is down) and runs their effects.
func (r *Router) retryBacklog(now time.Time) {
	if len(r.backlog) == 0 || now.Before(r.nextRetry) {
		return
	}
	r.nextRetry = now.Add(time.Second)
	for len(r.backlog) > 0 {
		it := r.backlog[0]
		if err := r.journalNow(it.kind, it.v); err != nil {
			return
		}
		r.backlog = r.backlog[1:]
		if it.then != nil {
			it.then()
		}
	}
	r.backlog = nil
	r.d.Log.Warn("journal back: held records written")
}

// Backlog is the number of journal records waiting for the journal.
func (r *Router) Backlog() int {
	n := 0
	r.do(func() { n = len(r.backlog) })
	return n
}

// ---- replay ----

// Reset forgets every order (before a replay on promotion).
//
// Risk state derived from orders (working totals, fills since the last
// account read, the account reads) is rebuilt too: the promotion reads the
// accounts again before taking orders.
func (r *Router) Reset() error {
	if !r.doWait(func() {
		r.byOKX, r.byHub, r.reqs = map[string]*order{}, map[string]*order{}, map[string]*order{}
		r.live, r.knownIDs = map[string]*order{}, map[string]time.Time{}
		r.unexplained, r.cancelQueue = map[string]time.Time{}, nil
		r.risk.kills = map[string]KillSwitch{}
		r.risk.working = map[string]*[2]decimal.Decimal{}
		r.risk.fills = map[string]*series{}
		r.risk.snaps = map[string]AccountSnapshot{}
		r.backlog = nil // the journal is the source of truth after a takeover
	}, 30*time.Second) {
		return fmt.Errorf("order router busy: reset not done")
	}
	return nil
}

// Replay rebuilds order state from the journal (records in journal order)
// without sending anything, and returns every report the journal implies:
// those journaled in the outbox plus those regenerated from the journaled
// OKX events, once each, in order. The caller resends those that never
// reached the FIX store.
func (r *Router) Replay(recs []JournalRecord) ([]Outbox, error) {
	type result struct {
		out []Outbox
		err error
	}
	// The closure keeps its own variables: if the wait times out it may
	// still run later, and must not write anything the caller reads.
	res := make(chan result, 1)
	ok := r.doWait(func() {
		var out []Outbox
		var rerr error
		defer func() { res <- result{out, rerr} }()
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
			r.replayAt = rec.Time
			o, err := r.replayOne(rec)
			if err != nil {
				rerr = fmt.Errorf("journal record %d (%s): %w", i, rec.Kind, err)
				return
			}
			for _, g := range r.replayOut {
				g.At = rec.Time
				add(g)
			}
			r.replayOut = r.replayOut[:0]
			if o != nil {
				o.At = rec.Time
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
	got := <-res
	return got.out, got.err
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
		o := &order{in: v.N, ent: ent, account: acct, okxID: v.OKXID, okxType: v.OKXType, baseQty: v.Base, okxBase: v.OKXBase, trades: map[string]bool{},
			sentAt: v.Sent, ackDeadline: v.Sent.Add(r.cfg.AckTimeout), status: StatusNew, hubKeys: []string{key}}
		r.byOKX[v.OKXID] = o
		r.byHub[key] = o
		r.addWorking(o)
	case jSnapshot:
		var v jSnapRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		r.applySnapshot(v)
	case jDrop:
		var v jIDRec
		if err := json.Unmarshal(rec.Data, &v); err != nil {
			return nil, err
		}
		if o, ok := r.byOKX[v.OKXID]; ok {
			o.final = true
			r.syncWorking(o)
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
		o.pend = &pending{kind: v.Kind[0], id: v.ID, clOrdID: v.ClOrdID, newQty: v.NewQty, newPx: v.NewPx, newBase: v.NewBase, newOKX: v.NewOKX}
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
