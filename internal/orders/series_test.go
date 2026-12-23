package orders

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestSeries(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := decimal.RequireFromString
	var s series
	for i := 1; i <= 5; i++ { // 1..5 at t0+1s..t0+5s
		s.add(t0.Add(time.Duration(i)*time.Second), d(string(rune('0'+i))))
	}
	check := func(after time.Time, want string) {
		t.Helper()
		if got := s.sumAfter(after); !got.Equal(d(want)) {
			t.Fatalf("sumAfter(%s) = %s, want %s", after.Sub(t0), got, want)
		}
	}
	check(t0, "15")
	check(t0.Add(2*time.Second), "12") // strictly after
	check(t0.Add(5*time.Second), "0")
	s.prune(t0.Add(2 * time.Second))
	check(t0, "12")
	check(t0.Add(3*time.Second), "9")
	s.add(t0.Add(3500*time.Millisecond), d("-4")) // out of order
	check(t0.Add(3*time.Second), "5")
	check(t0.Add(3500*time.Millisecond), "9")
	check(t0.Add(4*time.Second), "5")
	s.prune(t0.Add(time.Hour))
	check(t0, "0")
	s.add(t0.Add(2*time.Hour), d("7"))
	check(t0, "7")
}
