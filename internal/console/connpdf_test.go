package console

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

func TestConnectionDoc(t *testing.T) {
	cfg, err := config.Load("../../deploy/livetest/bridge.json")
	if err != nil {
		t.Skip("livetest config:", err)
	}
	var only []config.FIXSession
	for _, s := range cfg.FIX.Sessions {
		if counterpartyOf(s.TargetCompID) == "FXCUBIC" {
			only = append(only, s)
		}
	}
	if len(only) != 2 {
		t.Fatalf("FXCUBIC sessions: %d", len(only))
	}
	others := cfg.FIX.Sessions
	cfg.FIX.Sessions = only
	b := connectionDoc(cfg, "nexus.example.com", time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC), "admin", "FXCUBIC")
	if !bytes.HasPrefix(b, []byte("%PDF-1.4")) || !bytes.HasSuffix(b, []byte("%%EOF\n")) {
		t.Fatal("not a PDF")
	}
	s := string(b)
	for _, want := range []string{"nexus.example.com", "BTC-USDT", "FIX connection details"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, sess := range others {
		in := strings.Contains(s, sess.TargetCompID)
		if want := counterpartyOf(sess.TargetCompID) == "FXCUBIC"; in != want {
			t.Errorf("session %s in document: %v, want %v", sess.TargetCompID, in, want)
		}
	}
	if p := os.Getenv("CONNPDF_OUT"); p != "" {
		_ = os.WriteFile(p, b, 0o644)
	}
}

func TestPDFWrapAndClean(t *testing.T) {
	if got := pdfClean("a→b – c ü"); got != "a->b - c ?" {
		t.Fatalf("clean: %q", got)
	}
	l := wrap(fontRegular, 10, 100, "one two three four five six seven eight nine ten")
	if len(l) < 3 {
		t.Fatalf("wrap: %v", l)
	}
	for _, x := range l {
		if textWidth(fontRegular, 10, x) > 100 {
			t.Fatalf("too wide: %q", x)
		}
	}
}

func TestCounterpartyOf(t *testing.T) {
	for in, want := range map[string]string{"FXCUBIC_Q": "FXCUBIC", "FXCUBIC_T": "FXCUBIC", "API-MentoMarkets_OKX_Q": "API-MentoMarkets_OKX", "HUB-DC": "HUB", "PLAIN": "PLAIN"} {
		if got := counterpartyOf(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
