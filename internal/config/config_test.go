package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func loadExample(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../configs/bridge.example.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Parse(loadExample(t))
	if err != nil {
		t.Fatalf("example config should be valid: %v", err)
	}
	if c.MarketData.Throttle.Duration != 100*time.Millisecond {
		t.Errorf("throttle = %v", c.MarketData.Throttle)
	}
	q, ok := c.Session(RoleQuote)
	if !ok || q.Port != 10528 {
		t.Errorf("quote session not loaded: %+v", q)
	}
	if got := c.Instruments[2].InstType; got != "SWAP" {
		t.Errorf("inst type = %s", got)
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	b := strings.Replace(string(loadExample(t)), `"node_id"`, `"nodeid_typo": "x", "node_id"`, 1)
	if _, err := Parse([]byte(b)); err == nil {
		t.Fatal("expected unknown field to be rejected")
	}
}

func TestProductionGuards(t *testing.T) {
	b := strings.Replace(string(loadExample(t)), `"environment": "uat"`, `"environment": "production"`, 1)
	_, err := Parse([]byte(b))
	if err == nil {
		t.Fatal("expected production validation errors")
	}
	for _, want := range []string{"tls.enabled", "secrets.provider", "okx.demo"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing error about %s in: %v", want, err)
		}
	}
}

func TestCancelAllAfterRange(t *testing.T) {
	b := strings.Replace(string(loadExample(t)), `"cancel_all_after_s": 15`, `"cancel_all_after_s": 5`, 1)
	if _, err := Parse([]byte(b)); err == nil || !strings.Contains(err.Error(), "10..120") {
		t.Fatalf("expected cancel_all_after range error, got %v", err)
	}
}

func TestDerivativeCashModeRejected(t *testing.T) {
	b := strings.Replace(string(loadExample(t)), `"inst_type": "SWAP", "td_mode": "cross"`, `"inst_type": "SWAP", "td_mode": "cash"`, 1)
	if _, err := Parse([]byte(b)); err == nil || !strings.Contains(err.Error(), "cannot use td_mode cash") {
		t.Fatalf("expected td_mode error, got %v", err)
	}
}
