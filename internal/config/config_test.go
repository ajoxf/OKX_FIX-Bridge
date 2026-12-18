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

func TestLiveAccountOutsideProductionNeedsLiveTest(t *testing.T) {
	b := strings.Replace(string(loadExample(t)), `"demo": true`, `"demo": false`, 1)
	if _, err := Parse([]byte(b)); err == nil || !strings.Contains(err.Error(), "live_test.enabled must be true") {
		t.Fatalf("expected live_test guard, got %v", err)
	}
}

func TestLiveTestExampleIsValid(t *testing.T) {
	b, err := os.ReadFile("../../configs/bridge.livetest.example.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(b)
	if err != nil {
		t.Fatalf("live-test example should be valid: %v", err)
	}
	if c.OKX.Demo || !c.LiveTest.Enabled || !c.LiveTest.MaxOrderNotional.IsPositive() {
		t.Fatalf("unexpected live-test config: %+v", c.LiveTest)
	}
}

func TestLiveTestNotAllowedInProduction(t *testing.T) {
	b, err := os.ReadFile("../../configs/bridge.livetest.example.json")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(b), `"environment": "uat"`, `"environment": "production"`, 1)
	if _, err := Parse([]byte(s)); err == nil || !strings.Contains(err.Error(), "must not be enabled in production") {
		t.Fatalf("got %v", err)
	}
}

func TestLeaseExampleIsValid(t *testing.T) {
	c, err := Load("../../configs/bridge.lease.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.HA.Mode != "lease" || c.HA.LeaseTTL.Duration.String() != "3s" || c.Storage.JournalReplicas != 3 || len(c.Storage.JetStreamURLs) != 3 {
		t.Fatalf("lease config = %+v %+v", c.HA, c.Storage)
	}
}
