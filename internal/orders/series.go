package orders

import (
	"sort"
	"time"

	"github.com/shopspring/decimal"
)

// series is a time-ordered list of amounts with running totals, so the sum
// of the amounts after a time is O(log n) (the risk checks run on every
// order and must not scan a minute of history). Run goroutine only.
type series struct {
	at     []time.Time
	cum    []decimal.Decimal // running total including this mark
	before decimal.Decimal   // running total of the marks pruned so far
}

// add records v at t. Marks are normally added in time order; an earlier
// t (rare) is inserted in place.
func (s *series) add(t time.Time, v decimal.Decimal) {
	n := len(s.at)
	if n == 0 || !t.Before(s.at[n-1]) {
		s.at = append(s.at, t)
		s.cum = append(s.cum, s.total().Add(v))
		return
	}
	i := sort.Search(n, func(i int) bool { return s.at[i].After(t) })
	prev := s.before
	if i > 0 {
		prev = s.cum[i-1]
	}
	s.at = append(s.at, time.Time{})
	s.cum = append(s.cum, decimal.Zero)
	copy(s.at[i+1:], s.at[i:])
	copy(s.cum[i+1:], s.cum[i:])
	s.at[i], s.cum[i] = t, prev.Add(v)
	for j := i + 1; j < len(s.cum); j++ {
		s.cum[j] = s.cum[j].Add(v)
	}
}

func (s *series) total() decimal.Decimal {
	if n := len(s.cum); n > 0 {
		return s.cum[n-1]
	}
	return s.before
}

// sumAfter is the sum of the marks strictly after t.
func (s *series) sumAfter(t time.Time) decimal.Decimal {
	i := sort.Search(len(s.at), func(i int) bool { return s.at[i].After(t) })
	if i == 0 {
		return s.total().Sub(s.before)
	}
	return s.total().Sub(s.cum[i-1])
}

// prune drops the marks at or before t.
func (s *series) prune(t time.Time) {
	i := sort.Search(len(s.at), func(i int) bool { return s.at[i].After(t) })
	if i == 0 {
		return
	}
	s.before = s.cum[i-1]
	s.at = append(s.at[:0], s.at[i:]...)
	s.cum = append(s.cum[:0], s.cum[i:]...)
}
