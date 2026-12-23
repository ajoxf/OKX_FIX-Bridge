package msglog

import (
	"fmt"
	"strings"
	"testing"
)

const soh = "\x01"

func fix(fields ...string) string { return strings.Join(fields, soh) + soh }

func TestRingAndFind(t *testing.T) {
	l := New(5)
	for i := 1; i <= 8; i++ {
		l.RecordFIX("in", "S", fix("8=FIX.4.4", "35=D", fmt.Sprintf("11=ORD%d", i)))
	}
	r := l.Find(Query{})
	if r.Last != 8 || r.Oldest != 4 || len(r.Entries) != 5 || r.Entries[0].Seq != 4 {
		t.Fatalf("%+v", r)
	}
	r = l.Find(Query{After: 6})
	if len(r.Entries) != 2 || r.Entries[0].Seq != 7 {
		t.Fatalf("after: %+v", r.Entries)
	}
	r = l.Find(Query{Terms: []string{"ord5", "ORD7"}})
	if len(r.Entries) != 2 || r.Entries[0].Seq != 5 || r.Entries[1].Seq != 7 {
		t.Fatalf("terms: %+v", r.Entries)
	}
	r = l.Find(Query{Before: 8, Limit: 2})
	if len(r.Entries) != 2 || r.Entries[0].Seq != 6 || r.Entries[1].Seq != 7 {
		t.Fatalf("before: %+v", r.Entries)
	}
	var nl *Log
	nl.RecordFIX("in", "S", "35=D")
	if New(0) != nil || len(nl.Find(Query{}).Entries) != 0 {
		t.Fatal("nil log must be a no-op")
	}
}

func TestSkipsMarketDataAndMasksSecrets(t *testing.T) {
	l := New(10)
	l.RecordFIX("out", "Q", fix("8=FIX.4.4", "35=W", "55=BTCUSD"))
	l.RecordFIX("in", "Q", fix("8=FIX.4.4", "35=0"))
	l.RecordFIX("in", "T", fix("8=FIX.4.4", "35=A", "553=user1", "554=hunter2", "925=newpw"))
	l.RecordOKX("out", "OKX-1/1", "login", `{"op":"login","args":[{"apiKey":"k","passphrase":"p","sign":"s"}]}`)
	l.RecordOKX("in", "REST", "GET /x", `{"data":[{"apiKey":"abc"}]}`)
	r := l.Find(Query{})
	if len(r.Entries) != 3 {
		t.Fatalf("want 3 entries, got %+v", r.Entries)
	}
	for _, e := range r.Entries {
		for _, s := range []string{"hunter2", "newpw", "user1", `"k"`, `"p"`, `"abc"`} {
			if strings.Contains(e.Text, s) {
				t.Errorf("secret %s in %q", s, e.Text)
			}
		}
	}
	if !strings.Contains(r.Entries[0].Text, "554=*****") || r.Entries[0].Kind != "A" {
		t.Fatalf("%q", r.Entries[0].Text)
	}
	if FIXTag(fix("35=8", "11=A1", "37=X"), "37") != "X" || FIXTag("35=8"+soh, "35") != "8" {
		t.Fatal("FIXTag")
	}
}

func TestLongTextCut(t *testing.T) {
	l := New(2)
	l.RecordOKX("in", "c", "k", strings.Repeat("x", MaxText+10))
	if e := l.Find(Query{}).Entries[0]; len(e.Text) > MaxText+4 {
		t.Fatalf("len %d", len(e.Text))
	}
}
