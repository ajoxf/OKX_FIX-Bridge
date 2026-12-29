package secrets

import (
	"context"
	"errors"
	"testing"
)

type mapStore map[string]string

func (m mapStore) Secret(ref string) (string, error) {
	if v, ok := m[ref]; ok {
		return v, nil
	}
	if ref == "broken" {
		return "", errors.New("aws secrets: access denied")
	}
	return "", ErrNotFound
}

func (m mapStore) OKX(ref string) (OKXCredentials, error) {
	if v, ok := m[ref]; ok {
		return OKXCredentials{APIKey: v, SecretKey: "s", Passphrase: "p"}, nil
	}
	return OKXCredentials{}, errors.Join(ErrNotFound, errors.New("aws secret nexus/okx/a"))
}

func (m mapStore) PutSecret(_ context.Context, ref, v string) error { m[ref] = v; return nil }

func TestChain(t *testing.T) {
	primary := mapStore{"okx/a": "from-aws", "fix/q": "aws-pw"}
	fallback := mapStore{"fix/q": "env-pw", "db/bridge": "dsn", "broken": "env-value", "okx/b": "env-key"}
	fallback["okx/a"] = "stale-env-key"
	primary["db/bridge"] = "must-not-be-read"
	c := Chain{Primary: primary, Fallback: fallback, Local: map[string]bool{"db/bridge": true}}
	if v, _ := c.Secret("fix/q"); v != "aws-pw" {
		t.Fatalf("primary first: %q", v)
	}
	if v, _ := c.Secret("db/bridge"); v != "dsn" {
		t.Fatalf("fallback: %q", v)
	}
	if _, err := c.Secret("broken"); err == nil {
		t.Fatal("a primary error other than not-found must not fall back")
	}
	if v, err := c.OKX("okx/a"); err != nil || v.APIKey != "from-aws" {
		t.Fatalf("okx: %v %v", v, err)
	}
	if _, err := c.OKX("okx/b"); err == nil {
		t.Fatal("OKX keys must come only from AWS")
	}
	if _, err := c.OKX("okx/none"); err == nil || err.Error() == "" || !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := c.PutSecret(context.Background(), "fix/t", "new"); err != nil || primary["fix/t"] != "new" {
		t.Fatalf("put: %v", err)
	}
}
