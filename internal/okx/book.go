package okx

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// Level is one price level. Sz is in OKX units (contracts for SWAP/FUTURES).
type Level struct {
	Px decimal.Decimal
	Sz decimal.Decimal
}

// Book is one order book snapshot from books5 or bbo-tbt.
type Book struct {
	InstID string
	Bids   []Level // best first
	Asks   []Level // best first
	SeqID  int64   // OKX seqId when present, else 0
	Ts     time.Time
}

// BestBid returns the best bid, if any.
func (b Book) BestBid() (Level, bool) {
	if len(b.Bids) == 0 {
		return Level{}, false
	}
	return b.Bids[0], true
}

// BestAsk returns the best ask, if any.
func (b Book) BestAsk() (Level, bool) {
	if len(b.Asks) == 0 {
		return Level{}, false
	}
	return b.Asks[0], true
}

// Crossed reports whether the best bid is at or above the best ask.
func (b Book) Crossed() bool {
	bb, ok1 := b.BestBid()
	ba, ok2 := b.BestAsk()
	return ok1 && ok2 && bb.Px.GreaterThanOrEqual(ba.Px)
}

// wsPush is the envelope of a public channel push.
type wsPush struct {
	Arg struct {
		Channel string `json:"channel"`
		InstID  string `json:"instId"`
	} `json:"arg"`
	Action string            `json:"action"`
	Data   []json.RawMessage `json:"data"`
}

type rawBook struct {
	Asks  [][]string  `json:"asks"`
	Bids  [][]string  `json:"bids"`
	Ts    string      `json:"ts"`
	SeqID json.Number `json:"seqId"`
}

// ParseBookPush decodes a books5 / bbo-tbt push. It returns ok=false for
// messages that are not book pushes (events, pongs, other channels).
func ParseBookPush(msg []byte) (books []Book, ok bool, err error) {
	var p wsPush
	if err := json.Unmarshal(msg, &p); err != nil {
		return nil, false, fmt.Errorf("decode push: %w", err)
	}
	if p.Arg.Channel != "books5" && p.Arg.Channel != "bbo-tbt" {
		return nil, false, nil
	}
	for _, d := range p.Data {
		var rb rawBook
		if err := json.Unmarshal(d, &rb); err != nil {
			return nil, true, fmt.Errorf("decode book %s: %w", p.Arg.InstID, err)
		}
		b := Book{InstID: p.Arg.InstID}
		if b.Bids, err = parseLevels(rb.Bids); err != nil {
			return nil, true, fmt.Errorf("%s bids: %w", p.Arg.InstID, err)
		}
		if b.Asks, err = parseLevels(rb.Asks); err != nil {
			return nil, true, fmt.Errorf("%s asks: %w", p.Arg.InstID, err)
		}
		if rb.Ts != "" {
			ms, err := strconv.ParseInt(rb.Ts, 10, 64)
			if err != nil {
				return nil, true, fmt.Errorf("%s ts: %w", p.Arg.InstID, err)
			}
			b.Ts = time.UnixMilli(ms).UTC()
		}
		if rb.SeqID != "" {
			if b.SeqID, err = rb.SeqID.Int64(); err != nil {
				return nil, true, fmt.Errorf("%s seqId: %w", p.Arg.InstID, err)
			}
		}
		books = append(books, b)
	}
	return books, true, nil
}

// parseLevels reads [price, size, deprecated, orderCount] entries.
func parseLevels(raw [][]string) ([]Level, error) {
	out := make([]Level, 0, len(raw))
	for _, r := range raw {
		if len(r) < 2 {
			return nil, fmt.Errorf("short level %v", r)
		}
		px, err := decimal.NewFromString(r[0])
		if err != nil {
			return nil, err
		}
		sz, err := decimal.NewFromString(r[1])
		if err != nil {
			return nil, err
		}
		if !px.IsPositive() || sz.IsNegative() {
			return nil, fmt.Errorf("invalid level %v", r)
		}
		if sz.IsZero() {
			continue
		}
		out = append(out, Level{Px: px, Sz: sz})
	}
	return out, nil
}
