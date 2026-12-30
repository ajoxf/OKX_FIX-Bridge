// Package marketdata turns OKX order books into Hub quotes.
//
// Two independent OKX feeds (A and B) push the same books; the engine keeps
// whichever update is newest (by OKX seqId, else timestamp) and drops the
// rest, so one feed dropping causes no gap. Snapshots go to the Hub at most
// once per throttle interval per symbol, latest value wins (never a growing
// queue). If no fresh update arrives within StaleAfter, the price is pulled:
// the Hub gets an empty book until data is fresh again.
package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Entry is one side's price level in Hub units.
type Entry struct {
	Px  string // formatted to the OKX tick
	Qty string // Hub quantity (base units / lot multiplier)
}

// Snapshot is what the Hub receives for one symbol.
type Snapshot struct {
	HubSymbol string
	Bids      []Entry // best first
	Asks      []Entry
	Stale     bool // true: price pulled, Bids/Asks empty
	SourceTs  time.Time
}

// Subscription identifies a Hub market data request.
type Subscription struct {
	Session   string // FIX session ID string
	MDReqID   string
	HubSymbol string
	Depth     int
}

// Sink receives snapshots for a subscription (the FIX quote session).
type Sink interface {
	Publish(sub Subscription, snap Snapshot)
}

// Errors returned by Subscribe.
var (
	ErrUnknownSymbol = errors.New("unknown symbol")
	ErrDisabled      = errors.New("market data disabled for symbol")
	ErrDuplicateReq  = errors.New("duplicate MDReqID")
)

// Config for the engine.
type Config struct {
	Depth      int           // max levels per side (1..5)
	Throttle   time.Duration // min interval between snapshots per symbol
	StaleAfter time.Duration // pull price after this much silence
}

type symState struct {
	hub      string // Hub symbol
	inst     string
	lastSeq  int64
	lastTs   time.Time
	lastRecv time.Time
	book     okx.Book
	have     bool
	dirty    bool
	stalePub bool // last thing published was a stale (empty) book
	lat      latency
	subs     map[string]Subscription // key: session|MDReqID
	watched  bool                    // followed with no subscriber (Watch)
	lastPub  time.Time               // last fresh snapshot sent to subscribers
}

// Engine is safe for concurrent use.
type Engine struct {
	cfg  Config
	inst *instruments.Service
	sink Sink
	log  *slog.Logger
	now  func() time.Time

	// OnSubscribe / OnUnsubscribe are called when a symbol gains its first or
	// loses its last Hub subscriber (wired to the OKX feeds).
	OnSubscribe   func(instIDs ...string)
	OnUnsubscribe func(instIDs ...string)

	// Offset, when set, is OKX server time minus local time (okx.Clock), so
	// the OKX → Nexus delay is not distorted by the server's clock.
	Offset func() time.Duration

	// pubMu keeps snapshots of a symbol in order: it is held from building
	// a snapshot until it is handed to the sink (taken before mu).
	pubMu sync.Mutex
	mu    sync.Mutex
	syms  map[string]*symState // by Hub symbol
	byIns map[string]*symState // by instId
	stats Stats
}

// Stats are counters for the console and metrics.
type Stats struct {
	BooksIn    uint64
	Duplicates uint64
	Crossed    uint64
	Published  uint64
	StalePulls uint64
}

// New creates an engine.
func New(cfg Config, inst *instruments.Service, sink Sink, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	if cfg.Depth < 1 || cfg.Depth > 5 {
		cfg.Depth = 5
	}
	return &Engine{cfg: cfg, inst: inst, sink: sink, log: log, now: time.Now,
		syms: map[string]*symState{}, byIns: map[string]*symState{}}
}

func subKey(s Subscription) string { return s.Session + "|" + s.MDReqID + "|" + s.HubSymbol }

// Subscribe registers a Hub request. The first subscriber of a symbol starts
// its OKX feed. The current snapshot (or a stale/empty book) is sent at once.
func (e *Engine) Subscribe(sub Subscription) error {
	ent, ok := e.inst.ByHub(sub.HubSymbol)
	if !ok {
		return ErrUnknownSymbol
	}
	if !ent.Config.MarketData {
		return ErrDisabled
	}
	if sub.Depth <= 0 || sub.Depth > e.cfg.Depth {
		sub.Depth = e.cfg.Depth
	}
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	e.mu.Lock()
	for _, st := range e.syms {
		if _, dup := st.subs[subKey(sub)]; dup {
			e.mu.Unlock()
			return ErrDuplicateReq
		}
	}
	st, ok := e.syms[sub.HubSymbol]
	first := !ok
	if first {
		st = &symState{hub: sub.HubSymbol, inst: ent.Config.InstID, subs: map[string]Subscription{}}
		e.syms[sub.HubSymbol] = st
		e.byIns[ent.Config.InstID] = st
	}
	st.subs[subKey(sub)] = sub
	snap := e.snapshotLocked(sub.HubSymbol, st, ent, e.now())
	e.mu.Unlock()

	if first && e.OnSubscribe != nil {
		e.OnSubscribe(ent.Config.InstID)
	}
	e.sink.Publish(sub, trim(snap, sub.Depth))
	return nil
}

// Unsubscribe removes every symbol of a Hub request (session + MDReqID).
// The last unsubscribe of a symbol stops its OKX feed.
func (e *Engine) Unsubscribe(session, mdReqID string) bool {
	e.mu.Lock()
	var stop []string
	found := false
	for sym, st := range e.syms {
		for k, s := range st.subs {
			if s.Session == session && s.MDReqID == mdReqID {
				found = true
				delete(st.subs, k)
			}
		}
		if len(st.subs) == 0 && !st.watched {
			stop = append(stop, st.inst)
			delete(e.syms, sym)
			delete(e.byIns, st.inst)
		}
	}
	e.mu.Unlock()
	if len(stop) > 0 && e.OnUnsubscribe != nil {
		e.OnUnsubscribe(stop...)
	}
	return found
}

// Watch keeps these symbols' OKX prices flowing with no FIX subscriber, so
// the console shows prices and OKX delays before any counterparty connects
// (and orders have a fresh mid for the price collar). It replaces the
// previous list; unknown symbols are ignored.
func (e *Engine) Watch(symbols ...string) {
	want := map[string]string{}
	for _, s := range symbols {
		if ent, ok := e.inst.ByHub(s); ok && ent.Config.MarketData {
			want[s] = ent.Config.InstID
		}
	}
	e.mu.Lock()
	var start, stop []string
	for sym, inst := range want {
		st, ok := e.syms[sym]
		if !ok {
			st = &symState{hub: sym, inst: inst, subs: map[string]Subscription{}}
			e.syms[sym] = st
			e.byIns[inst] = st
			start = append(start, inst)
		}
		st.watched = true
	}
	for sym, st := range e.syms {
		if _, keep := want[sym]; keep || !st.watched {
			continue
		}
		st.watched = false
		if len(st.subs) == 0 {
			stop = append(stop, st.inst)
			delete(e.syms, sym)
			delete(e.byIns, st.inst)
		}
	}
	e.mu.Unlock()
	sort.Strings(start)
	sort.Strings(stop)
	if len(start) > 0 && e.OnSubscribe != nil {
		e.OnSubscribe(start...)
	}
	if len(stop) > 0 && e.OnUnsubscribe != nil {
		e.OnUnsubscribe(stop...)
	}
}

// DropSession removes every subscription of a FIX session (on logout).
func (e *Engine) DropSession(session string) {
	e.mu.Lock()
	var ids []string
	for _, st := range e.syms {
		for _, s := range st.subs {
			if s.Session == session {
				ids = append(ids, s.MDReqID)
			}
		}
	}
	e.mu.Unlock()
	for _, id := range ids {
		e.Unsubscribe(session, id)
	}
}

// OnBook ingests a book from feed A or B. Safe to call from WS goroutines.
func (e *Engine) OnBook(feed string, b okx.Book) {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	now := e.now()
	e.mu.Lock()
	out, ok := e.onBookLocked(feed, b, now)
	e.mu.Unlock()
	if ok {
		for _, p := range out {
			e.sink.Publish(p.sub, p.snap)
		}
	}
}

// onBookLocked takes a book update. When nothing was sent for the symbol in
// the last throttle interval the snapshot goes out at once (returned);
// otherwise it waits for flush, so a symbol never gets more than one
// snapshot per interval.
func (e *Engine) onBookLocked(feed string, b okx.Book, now time.Time) ([]pub, bool) {
	e.stats.BooksIn++
	st, ok := e.byIns[b.InstID]
	if !ok {
		return nil, false
	}
	// Arbitration across feeds A and B: keep only strictly newer data. The
	// exchange timestamp orders updates; seqId breaks ties within the same
	// millisecond. Anything older or equal is the other feed's duplicate.
	switch {
	case b.Ts.Before(st.lastTs):
		e.stats.Duplicates++
		return nil, false
	case b.Ts.Equal(st.lastTs) && (b.SeqID == 0 || b.SeqID <= st.lastSeq):
		e.stats.Duplicates++
		return nil, false
	}
	if b.Crossed() {
		e.stats.Crossed++
		e.log.Warn("crossed book from okx ignored", "inst", b.InstID, "feed", feed)
		return nil, false
	}
	st.lastSeq, st.lastTs = b.SeqID, b.Ts
	st.book, st.have, st.dirty, st.lastRecv = b, true, true, now
	if !b.Ts.IsZero() {
		off := time.Duration(0)
		if e.Offset != nil {
			off = e.Offset()
		}
		st.lat.feed(now.Add(off).Sub(b.Ts))
	}
	st.lat.in.add(now)
	if len(st.subs) == 0 || now.Sub(st.lastPub) < e.interval() {
		return nil, false
	}
	return e.publishLocked(st.hub, st, now), true
}

func (e *Engine) interval() time.Duration {
	if e.cfg.Throttle <= 0 {
		return 100 * time.Millisecond
	}
	return e.cfg.Throttle
}

// Run sends held-back snapshots once their symbol's interval is up, and
// pulls stale prices, until ctx ends. It checks four times per interval.
func (e *Engine) Run(ctx context.Context) {
	tick := e.interval() / 4
	if tick < time.Millisecond {
		tick = time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.flush()
		}
	}
}

type pub struct {
	sub  Subscription
	snap Snapshot
}

// flush publishes every dirty symbol whose interval is up and pulls stale ones.
func (e *Engine) flush() {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	now := e.now()
	var out []pub
	e.mu.Lock()
	for sym, st := range e.syms {
		ent, ok := e.inst.ByHub(sym)
		if !ok {
			continue
		}
		stale := !st.have || now.Sub(st.lastRecv) > e.cfg.StaleAfter
		switch {
		case stale && !st.stalePub:
			e.stats.StalePulls++
			e.log.Warn("price pulled: okx feed stale", "symbol", sym, "inst", st.inst, "silence", now.Sub(st.lastRecv).String())
		case stale, !st.dirty:
			continue
		case len(st.subs) > 0 && now.Sub(st.lastPub) < e.interval():
			continue // sent recently: wait for the interval
		}
		out = append(out, e.snapshotPubsLocked(sym, st, ent, now, stale)...)
	}
	e.mu.Unlock()
	for _, p := range out {
		e.sink.Publish(p.sub, p.snap)
	}
}

// publishLocked builds a fresh snapshot of st for its subscribers.
func (e *Engine) publishLocked(sym string, st *symState, now time.Time) []pub {
	ent, ok := e.inst.ByHub(sym)
	if !ok {
		return nil
	}
	return e.snapshotPubsLocked(sym, st, ent, now, false)
}

func (e *Engine) snapshotPubsLocked(sym string, st *symState, ent instruments.Entry, now time.Time, stale bool) []pub {
	var out []pub
	if !stale && len(st.subs) > 0 {
		sent := e.now() // the moment of sending: includes Nexus's own processing
		st.lat.sent(sent, sent.Sub(st.lastRecv))
		st.lastPub = now
	}
	snap := e.snapshotLocked(sym, st, ent, now)
	for _, s := range st.subs {
		out = append(out, pub{s, trim(snap, s.Depth)})
	}
	e.stats.Published++
	return out
}

// snapshotLocked builds the Hub view of a symbol and updates publish flags.
func (e *Engine) snapshotLocked(sym string, st *symState, ent instruments.Entry, now time.Time) Snapshot {
	stale := !st.have || now.Sub(st.lastRecv) > e.cfg.StaleAfter
	st.stalePub = stale
	st.dirty = false
	if stale {
		return Snapshot{HubSymbol: sym, Stale: true}
	}
	conv := func(ls []okx.Level) []Entry {
		n := len(ls)
		if n > e.cfg.Depth {
			n = e.cfg.Depth
		}
		out := make([]Entry, 0, n)
		for _, l := range ls[:n] {
			base := ent.Spec.SzToBase(l.Sz)
			qty := base.Div(ent.Config.LotMultiplier)
			out = append(out, Entry{Px: formatPx(ent.Spec, l.Px), Qty: qty.String()})
		}
		return out
	}
	return Snapshot{HubSymbol: sym, Bids: conv(st.book.Bids), Asks: conv(st.book.Asks), SourceTs: st.book.Ts}
}

func formatPx(sp okx.InstrumentSpec, px decimal.Decimal) string {
	if s, err := sp.CheckPrice(px); err == nil {
		return s
	}
	return px.String()
}

func trim(s Snapshot, depth int) Snapshot {
	if depth > 0 {
		if len(s.Bids) > depth {
			s.Bids = s.Bids[:depth]
		}
		if len(s.Asks) > depth {
			s.Asks = s.Asks[:depth]
		}
	}
	return s
}

// Stats returns a copy of the counters.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stats
}

// Mid returns the mid price of a symbol's current OKX book if it is fresh.
// Orders use it for the price collar; no fresh price means no trading
// (fail closed). Only symbols the Hub has subscribed to have a book.
func (e *Engine) Mid(hubSymbol string) (decimal.Decimal, bool) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	st, ok := e.syms[hubSymbol]
	if !ok || !st.have || now.Sub(st.lastRecv) > e.cfg.StaleAfter {
		return decimal.Zero, false
	}
	bb, ok1 := st.book.BestBid()
	ba, ok2 := st.book.BestAsk()
	if !ok1 || !ok2 {
		return decimal.Zero, false
	}
	return bb.Px.Add(ba.Px).Div(decimal.NewFromInt(2)), true
}

// Quote is one symbol's top of book for the console (OKX prices; sizes in
// OKX units).
type Quote struct {
	Symbol      string    `json:"symbol"`
	InstID      string    `json:"inst_id"`
	Bid         string    `json:"bid,omitempty"`
	BidSz       string    `json:"bid_sz,omitempty"`
	Ask         string    `json:"ask,omitempty"`
	AskSz       string    `json:"ask_sz,omitempty"`
	State       string    `json:"state"` // live, stale, waiting (no book yet)
	Subscribers int       `json:"subscribers"`
	Watched     bool      `json:"watched"`
	LastUpdate  time.Time `json:"last_update"`
	LastSent    time.Time `json:"last_sent"`
	// OKX → Nexus: OKX's book time to Nexus receiving it (network), last
	// and average, in ms. Nexus → FIX: received to sent to the
	// counterparty (includes the throttle wait).
	OKXToNexusMs     float64 `json:"okx_to_nexus_ms"`
	OKXToNexusAvgMs  float64 `json:"okx_to_nexus_avg_ms"`
	NexusToFIXMs     float64 `json:"nexus_to_fix_ms"`
	NexusToFIXAvgMs  float64 `json:"nexus_to_fix_avg_ms"`
	UpdatesPerSec    float64 `json:"updates_per_sec"`     // sent to FIX
	OKXUpdatesPerSec float64 `json:"okx_updates_per_sec"` // received from OKX
}

// Quotes returns the top of book of every symbol with a subscriber.
func (e *Engine) Quotes() []Quote {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Quote, 0, len(e.syms))
	for sym, st := range e.syms {
		q := Quote{Symbol: sym, InstID: st.inst, Subscribers: len(st.subs), LastUpdate: st.lastRecv.UTC(), LastSent: st.lat.lastSent.UTC(),
			OKXToNexusMs: msOf(st.lat.feedLast), OKXToNexusAvgMs: msOf(st.lat.feedAvg), NexusToFIXMs: msOf(st.lat.sendLast),
			NexusToFIXAvgMs: msOf(st.lat.sendAvg), UpdatesPerSec: st.lat.out.rate(now), OKXUpdatesPerSec: st.lat.in.rate(now),
			Watched: st.watched}
		switch {
		case !st.have:
			q.State = "waiting"
		case now.Sub(st.lastRecv) > e.cfg.StaleAfter:
			q.State = "stale"
		default:
			q.State = "live"
		}
		if bb, ok := st.book.BestBid(); ok && st.have {
			q.Bid, q.BidSz = bb.Px.String(), bb.Sz.String()
		}
		if ba, ok := st.book.BestAsk(); ok && st.have {
			q.Ask, q.AskSz = ba.Px.String(), ba.Sz.String()
		}
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// latency keeps a symbol's last and average delays (exponential average
// over about the last 20 updates) and its update rates.
type latency struct {
	feedLast, feedAvg time.Duration
	sendLast, sendAvg time.Duration
	lastSent          time.Time
	in, out           counter // books from OKX, snapshots sent to FIX
}

const avgWeight = 0.1

func ewma(avg, d time.Duration) time.Duration {
	if avg == 0 {
		return d
	}
	return avg + time.Duration(avgWeight*float64(d-avg))
}

func (l *latency) feed(d time.Duration) {
	if d < 0 {
		d = 0 // clocks a little apart: shown as 0, not negative
	}
	l.feedLast, l.feedAvg = d, ewma(l.feedAvg, d)
}

func (l *latency) sent(now time.Time, d time.Duration) {
	l.sendLast, l.sendAvg, l.lastSent = d, ewma(l.sendAvg, d), now
	l.out.add(now)
}

// counter measures events per second over 10 s windows.
type counter struct {
	last     time.Time
	winStart time.Time
	winCount int
	perSec   float64
}

func (c *counter) add(now time.Time) {
	c.last = now
	if c.winStart.IsZero() {
		c.winStart = now
	}
	c.winCount++
	if el := now.Sub(c.winStart); el >= 10*time.Second {
		c.perSec = float64(c.winCount) / el.Seconds()
		c.winStart, c.winCount = now, 0
	}
}

// rate is events per second over the last full 10 s window; 0 once
// nothing has happened for 10 s.
func (c *counter) rate(now time.Time) float64 {
	if c.last.IsZero() || now.Sub(c.last) > 10*time.Second {
		return 0
	}
	if c.perSec == 0 && c.winCount > 0 {
		if el := now.Sub(c.winStart).Seconds(); el > 0 {
			return float64(c.winCount) / el
		}
	}
	return c.perSec
}

func msOf(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
