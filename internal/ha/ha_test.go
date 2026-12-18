package ha

import "testing"

func TestStatic(t *testing.T) {
	if _, err := NewStatic("leader"); err == nil {
		t.Fatal("bad role accepted")
	}
	s, _ := NewStatic(Standby)
	if s.Role() != Standby || s.Set(Standby) {
		t.Fatal("no-op set reported a change")
	}
	s.Set(Active)
	s.Set(Standby)
	s.Set(Active)
	if got := <-s.Changes(); got != Active || s.Role() != Active {
		t.Fatalf("latest change = %s, role %s", got, s.Role())
	}
	select {
	case r := <-s.Changes():
		t.Fatalf("stale change delivered: %s", r)
	default:
	}
}
