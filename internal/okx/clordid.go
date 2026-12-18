package okx

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clOrdIdRe is OKX's rule: case-sensitive alphanumerics, up to 32 characters.
var clOrdIdRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

// ValidClOrdID reports whether s is acceptable to OKX as clOrdId.
func ValidClOrdID(s string) bool { return clOrdIdRe.MatchString(s) }

// ClOrdIDGen produces unique OKX client order IDs:
//
//	<node tag, 2 chars><unix ms, base36><sequence, base36 padded to 4>
//
// e.g. "BAlm3x0q2c0001" (about 15 characters). The millisecond component keeps
// IDs unique across restarts; the sequence keeps them unique within a
// millisecond. The generated ID is journaled with the FIX ClOrdID before the
// order is sent, so an order can always be looked up after a lost ack.
type ClOrdIDGen struct {
	tag    string
	now    func() time.Time
	mu     sync.Mutex
	lastMs int64
	seq    int64
}

// NewClOrdIDGen returns a generator. nodeTag must be 2 alphanumeric
// characters and differ per bridge node (e.g. "BA" for bridge-a).
func NewClOrdIDGen(nodeTag string, now func() time.Time) (*ClOrdIDGen, error) {
	// OKX's guide asks for client IDs that begin with a letter.
	if len(nodeTag) != 2 || !ValidClOrdID(nodeTag) || !isLetter(nodeTag[0]) {
		return nil, errors.New("node tag must be 2 alphanumeric characters starting with a letter")
	}
	if now == nil {
		now = time.Now
	}
	return &ClOrdIDGen{tag: nodeTag, now: now}, nil
}

const maxSeqPerMs = 36 * 36 * 36 * 36 // 4 base36 digits

// Next returns a new client order ID.
func (g *ClOrdIDGen) Next() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := g.now().UnixMilli()
	if ms < g.lastMs { // clock stepped back: keep monotonic
		ms = g.lastMs
	}
	if ms == g.lastMs {
		g.seq++
		if g.seq >= maxSeqPerMs {
			ms++ // borrow the next millisecond rather than repeat an ID
			g.seq = 0
		}
	} else {
		g.seq = 0
	}
	g.lastMs = ms
	seq := strconv.FormatInt(g.seq, 36)
	return g.tag + strconv.FormatInt(ms, 36) + strings.Repeat("0", 4-len(seq)) + seq
}

func isLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
