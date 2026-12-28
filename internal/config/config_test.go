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

func TestAWSSecretsConfig(t *testing.T) {
	base := string(loadExample(t))
	ok := strings.Replace(base, `"secrets": { "provider": "env" }`,
		`"secrets": { "provider": "aws", "region": "ap-south-1", "prefix": "nexus/uat/" }`, 1)
	c, err := Parse([]byte(ok))
	if err != nil {
		t.Fatalf("aws secrets config rejected: %v", err)
	}
	if c.Secrets.Region != "ap-south-1" || c.Secrets.Prefix != "nexus/uat/" {
		t.Fatalf("not loaded: %+v", c.Secrets)
	}
	for bad, want := range map[string]string{
		`"secrets": { "provider": "aws" }`:                                                 "secrets.region",
		`"secrets": { "provider": "aws", "region": "ap-south-1", "endpoint": "http://x" }`: "https",
		`"secrets": { "provider": "aws", "region": "ap-south-1", "prefix": "nexus" }`:      "prefix",
		`"secrets": { "provider": "vault" }`:                                               `"aws" or "env"`,
	} {
		_, err := Parse([]byte(strings.Replace(base, `"secrets": { "provider": "env" }`, bad, 1)))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error about %s, got %v", bad, want, err)
		}
	}
	// In production, aws satisfies the secrets guard.
	prod := strings.Replace(ok, `"environment": "uat"`, `"environment": "production"`, 1)
	if _, err := Parse([]byte(prod)); err != nil && strings.Contains(err.Error(), "secrets.provider") {
		t.Fatalf("aws refused in production: %v", err)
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

// The one-server live-test kit (deploy/livetest) must stay valid: live
// caps on, console on, FXCubic sessions present.
func TestLiveTestKitIsValid(t *testing.T) {
	c, err := Load("../../deploy/livetest/bridge.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.OKX.Demo || !c.LiveTest.Enabled || c.Console.Listen == "" || c.Console.TLSCertFile == "" || c.Environment == EnvProduction {
		t.Fatalf("live-test kit config = okx %+v live %+v console %+v env %s", c.OKX, c.LiveTest, c.Console, c.Environment)
	}
	fx := 0
	for _, s := range c.FIX.Sessions {
		if s.Dialect == "fxcubic" {
			fx++
		}
	}
	if fx != 2 {
		t.Fatalf("want the 2 FXCubic sessions, got %d", fx)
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

func TestFXCubicExampleConfig(t *testing.T) {
	c, err := Load("../../configs/bridge.fxcubic.example.json")
	if err != nil {
		t.Fatalf("fxcubic example should be valid: %v", err)
	}
	n := 0
	for _, s := range c.FIX.Sessions {
		if s.Dialect == DialectFXCubic {
			n++
			if c.FIX.BeginStringOf(s) != "FIX.4.3" || c.FIX.DictionaryOf(s) != "spec/FXCUBIC43.xml" {
				t.Errorf("fxcubic session %s: %s %s", s.Role, c.FIX.BeginStringOf(s), c.FIX.DictionaryOf(s))
			}
		} else if s.Dialect != DialectOneZero || c.FIX.BeginStringOf(s) != "FIX.4.4" {
			t.Errorf("default dialect: %+v", s)
		}
	}
	if n != 2 || c.FIX.FXCubic.FillExecType != "2" || !c.FIX.FXCubic.EchoLinkIDOn() || c.FIX.FXCubic.HoldReports != 100000 {
		t.Errorf("fxcubic options: %d sessions, %+v", n, c.FIX.FXCubic)
	}
}

func TestFXCubicValidation(t *testing.T) {
	b, err := os.ReadFile("../../configs/bridge.fxcubic.example.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to, want string }{
		{`"username": "[FXCUBIC USERNAME]", "password_ref": "fix/fxcubic_t"`, `"password_ref": "fix/fxcubic_t"`, "username is required"},
		{`"dialect": "fxcubic", "sender_comp_id": "NEXUS_T"`, `"dialect": "fix", "sender_comp_id": "NEXUS_T"`, "dialect must be"},
		{`"role": "trade", "dialect": "fxcubic"`, `"role": "quote", "dialect": "fxcubic"`, "only one quote session per dialect"},
		{`"fill_exec_type": "2"`, `"fill_exec_type": "1"`, "fill_exec_type"},
		{`"groups": {}`, `"groups": {"VIP": {"max_order_notional": "-1"}}`, "risk.groups.VIP"},
	} {
		s := strings.Replace(string(b), tc.from, tc.to, 1)
		if s == string(b) {
			t.Fatalf("test edit %q did not apply", tc.from)
		}
		if _, err := Parse([]byte(s)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", tc.want, err)
		}
	}
}

func TestCheckSymbolNames(t *testing.T) {
	hub := map[string]bool{"BTCUSD": true, "ETHUSD": true}
	good := map[string]string{"BTCUSD": "BTC/USD", "ETHUSD": "ETHUSD"}
	if err := CheckSymbolNames(good, hub); err != nil {
		t.Fatal(err)
	}
	for i, bad := range []map[string]string{
		{"XAUUSD": "XAU"}, {"BTCUSD": "ETHUSD"}, {"BTCUSD": "A", "ETHUSD": "A"},
		{"BTCUSD": "has space"}, {"BTCUSD": "abcdefghijklmnopqrstuvwxyz0123456789"},
	} {
		if err := CheckSymbolNames(bad, hub); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
