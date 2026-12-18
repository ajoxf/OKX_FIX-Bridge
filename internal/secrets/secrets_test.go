package secrets

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestEnvStore(t *testing.T) {
	env := map[string]string{
		"BRIDGE_SECRET_FIX_OKX_LIVE_T":        "pw",
		"BRIDGE_SECRET_OKX_SUB_01_API_KEY":    "k",
		"BRIDGE_SECRET_OKX_SUB_01_SECRET_KEY": "s",
		"BRIDGE_SECRET_OKX_SUB_01_PASSPHRASE": "p",
	}
	st := EnvStore{Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}

	if v, err := st.Secret("fix/okx_live_t"); err != nil || v != "pw" {
		t.Fatalf("Secret = %q, %v", v, err)
	}
	c, err := st.OKX("okx/sub-01")
	if err != nil || c.APIKey != "k" || c.SecretKey != "s" || c.Passphrase != "p" {
		t.Fatalf("OKX = %v, %v", c, err)
	}
	if _, err := st.OKX("okx/sub-02"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCredentialsNeverPrint(t *testing.T) {
	c := OKXCredentials{APIKey: "AKEY", SecretKey: "SKEY", Passphrase: "PP"}
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v", c, c, c)} {
		if strings.Contains(s, "AKEY") || strings.Contains(s, "SKEY") || strings.Contains(s, "PP}") {
			t.Fatalf("credentials leaked: %s", s)
		}
	}
}
