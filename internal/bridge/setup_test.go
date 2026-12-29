package bridge

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/orders"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/secrets"
)

func TestHint(t *testing.T) {
	for _, c := range []struct{ err, want string }{
		{"account A: read OKX account config: okx http 401 code 50111: Invalid OK-ACCESS-KEY", "does not recognise the API key"},
		{"okx http 401 code 50113: Invalid Sign", "secret_key"},
		{"code 50110: Your IP 1.2.3.4 is not included in your API key's IP whitelist", "Elastic IP"},
		{"account A is in OKX position mode \"long_short_mode\"; the bridge requires net_mode", "One-way"},
		{"aws secrets: no credentials (no AWS_ACCESS_KEY_ID and no EC2 instance role): x", "IAM role"},
		{"aws secrets: nexus/x: Post \"https://secretsmanager.ap-southeast-1.amazonaws.com\": dial tcp: timeout", "network"},
		{"something else entirely", ""},
	} {
		got := Hint(errors.New(c.err))
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%q: hint %q", c.err, got)
		}
	}
	nf := fmt.Errorf("account A: %w: aws secret nexus/livetest/okx/a", secrets.ErrNotFound)
	if !strings.Contains(Hint(nf), "Secrets Manager") {
		t.Fatalf("not found: %q", Hint(nf))
	}
}

func TestSetupBackendShowsTheProblem(t *testing.T) {
	cfg := &config.Config{NodeID: "n1", Secrets: config.SecretsConfig{Prefix: "nexus/lt/"},
		Accounts:    []config.Account{{Name: "A", VaultRef: "okx/a", Enabled: true}, {Name: "B", VaultRef: "okx/b"}},
		Instruments: []config.Instrument{{HubSymbol: "BTCUSD", Account: "A"}}}
	err := errors.New("account A: read OKX account config: okx http 401 code 50111: Invalid OK-ACCESS-KEY")
	sb := &SetupBackend{cfg: cfg, err: err, ep: okx.Endpoints{}}
	ex := sb.Exchanges()
	if len(ex) != 2 || ex[0].Problem == "" || ex[0].Hint == "" || ex[1].Problem != "" || ex[0].VaultName != "nexus/lt/okx/a" ||
		len(ex[0].Symbols) != 1 {
		t.Fatalf("exchanges: %+v", ex)
	}
	if p, h := sb.Problem(); p != err.Error() || h == "" {
		t.Fatalf("problem: %q %q", p, h)
	}
	if _, e := sb.SetKill(orders0()); e == nil || sb.ReloadRisk("x") == nil || sb.HA().Role != "setup" || sb.OpenOrders() != 0 {
		t.Fatal("setup backend must refuse trading actions")
	}
}

func orders0() orders.KillSwitch { return orders.KillSwitch{} }
