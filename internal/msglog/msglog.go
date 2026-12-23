// Package msglog keeps the most recent FIX and OKX order messages in memory
// for the operations console's Message Log. It is a fixed-size ring: old
// entries are overwritten, nothing grows, nothing is written to disk (the
// FIX logs and the journal are the records of truth).
//
// Market data (35=W, public WS) and heartbeats are not recorded. Passwords
// (FIX 554 / 925) and OKX login ops are masked before an entry is stored.
package msglog

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

// Entry is one recorded message.
type Entry struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Source  string    `json:"source"`  // "FIX" or "OKX"
	Dir     string    `json:"dir"`     // "in" (to Nexus) or "out" (from Nexus)
	Channel string    `json:"channel"` // FIX session or OKX link / "REST"
	Kind    string    `json:"kind"`    // FIX MsgType, OKX op / channel / REST path
	Text    string    `json:"text"`    // raw message (masked, cut at MaxText)
}

// MaxText is the longest text kept per entry.
const MaxText = 4096

// Log is a ring of entries. A nil *Log records nothing.
type Log struct {
	mu   sync.Mutex
	buf  []Entry
	next uint64 // seq of the next entry (starts at 1)
	now  func() time.Time
}

// New returns a log keeping the last size entries (size <= 0: nil, off).
func New(size int) *Log {
	if size <= 0 {
		return nil
	}
	return &Log{buf: make([]Entry, size), next: 1, now: time.Now}
}

// Add records an entry (Seq and, when zero, Time are set here).
func (l *Log) Add(e Entry) {
	if l == nil {
		return
	}
	if len(e.Text) > MaxText {
		e.Text = e.Text[:MaxText] + "…"
	}
	l.mu.Lock()
	if e.Time.IsZero() {
		e.Time = l.now().UTC()
	}
	e.Seq = l.next
	l.buf[int(l.next%uint64(len(l.buf)))] = e
	l.next++
	l.mu.Unlock()
}

// Query selects entries.
type Query struct {
	After  uint64   // only entries with Seq > After
	Before uint64   // only entries with Seq < Before (0 = no bound); newest first when set
	Limit  int      // default 500, max 2000
	Terms  []string // every entry containing any term (case-insensitive); none = all
	Source string   // "FIX" / "OKX" / ""
}

// Result is a page of entries, oldest first.
type Result struct {
	Entries []Entry `json:"entries"`
	Last    uint64  `json:"last"`   // newest seq in the log (poll with After=Last)
	Oldest  uint64  `json:"oldest"` // oldest seq still held
}

// Find returns matching entries. With Before set it walks back from there
// (for scrolling up); otherwise it returns the oldest matches after After.
func (l *Log) Find(q Query) Result {
	if l == nil {
		return Result{}
	}
	if q.Limit <= 0 {
		q.Limit = 500
	}
	if q.Limit > 2000 {
		q.Limit = 2000
	}
	terms := make([]string, 0, len(q.Terms))
	for _, t := range q.Terms {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			terms = append(terms, t)
		}
	}
	match := func(e *Entry) bool {
		if q.Source != "" && e.Source != q.Source {
			return false
		}
		if len(terms) == 0 {
			return true
		}
		lt := strings.ToLower(e.Text)
		for _, t := range terms {
			if strings.Contains(lt, t) || strings.EqualFold(e.Channel, t) {
				return true
			}
		}
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	last := l.next - 1
	oldest := uint64(1)
	if n := uint64(len(l.buf)); l.next > n {
		oldest = l.next - n
	}
	res := Result{Last: last, Oldest: oldest}
	at := func(seq uint64) *Entry { return &l.buf[int(seq%uint64(len(l.buf)))] }
	if q.Before > 0 {
		hi := q.Before - 1
		if hi > last {
			hi = last
		}
		var rev []Entry
		for s := hi; s >= oldest && s > q.After && s > 0 && len(rev) < q.Limit; s-- {
			if e := at(s); match(e) {
				rev = append(rev, *e)
			}
		}
		for i := len(rev) - 1; i >= 0; i-- {
			res.Entries = append(res.Entries, rev[i])
		}
		return res
	}
	from := q.After + 1
	if from < oldest {
		from = oldest
	}
	for s := from; s <= last && len(res.Entries) < q.Limit; s++ {
		if e := at(s); match(e) {
			res.Entries = append(res.Entries, *e)
		}
	}
	return res
}

var (
	fixSecret = regexp.MustCompile("(^|\x01)(554|925|553)=[^\x01]*")
	okxSecret = regexp.MustCompile(`"(apiKey|passphrase|sign|secretKey)"\s*:\s*"[^"]*"`)
)

// MaskFIX hides passwords (554, 925) and usernames (553) in a raw FIX
// message.
func MaskFIX(raw string) string {
	return fixSecret.ReplaceAllString(raw, "${1}${2}=*****")
}

// MaskOKX hides credentials in an OKX JSON message.
func MaskOKX(raw string) string {
	return okxSecret.ReplaceAllString(raw, `"$1":"*****"`)
}

// FIXTag returns the value of tag in a raw FIX message ("" if absent).
func FIXTag(raw, tag string) string {
	var start int
	if strings.HasPrefix(raw, tag+"=") {
		start = len(tag) + 1
	} else {
		p := "\x01" + tag + "="
		i := strings.Index(raw, p)
		if i < 0 {
			return ""
		}
		start = i + len(p)
	}
	rest := raw[start:]
	if j := strings.IndexByte(rest, '\x01'); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// RecordFIX records a FIX message unless it is market data or a heartbeat.
func (l *Log) RecordFIX(dir, session, raw string) {
	if l == nil {
		return
	}
	mt := FIXTag(raw, "35")
	switch mt {
	case "W", "X", "0", "1":
		return
	}
	l.Add(Entry{Source: "FIX", Dir: dir, Channel: session, Kind: mt, Text: MaskFIX(raw)})
}

// RecordOKX records an OKX message. Login ops are reduced to their name.
func (l *Log) RecordOKX(dir, channel, kind, raw string) {
	if l == nil {
		return
	}
	if kind == "login" && dir == "out" {
		raw = `{"op":"login","args":["*****"]}`
	}
	l.Add(Entry{Source: "OKX", Dir: dir, Channel: channel, Kind: kind, Text: MaskOKX(raw)})
}
