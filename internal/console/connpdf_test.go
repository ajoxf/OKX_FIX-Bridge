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
	b := connectionDoc(cfg, "nexus.example.com", time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC), "admin")
	if !bytes.HasPrefix(b, []byte("%PDF-1.4")) || !bytes.HasSuffix(b, []byte("%%EOF\n")) {
		t.Fatal("not a PDF")
	}
	s := string(b)
	for _, want := range []string{"nexus.example.com", "BTC-USDT", "FIX connection details"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, sess := range cfg.FIX.Sessions {
		if !strings.Contains(s, sess.TargetCompID) || !strings.Contains(s, sess.SenderCompID) {
			t.Errorf("session %s missing", sess.TargetCompID)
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
