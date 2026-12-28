// Package secrets resolves vault references (FIX passwords, OKX API keys)
// into values held only in memory.
//
// Production uses AWS Secrets Manager (AWSStore). The env provider exists for
// local development and UAT only; config validation refuses it in production.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrNotFound is returned when a reference has no value.
var ErrNotFound = errors.New("secret not found")

// OKXCredentials is an OKX API key triple. Never log it.
type OKXCredentials struct {
	APIKey     string
	SecretKey  string
	Passphrase string
}

// String redacts the credentials so they cannot leak through %v logging.
func (c OKXCredentials) String() string { return "OKXCredentials{redacted}" }

// GoString redacts for %#v as well.
func (c OKXCredentials) GoString() string { return c.String() }

// Store resolves secret references.
type Store interface {
	// Secret returns a single secret value, e.g. a FIX logon password.
	Secret(ref string) (string, error)
	// OKX returns the API key triple stored under ref, e.g. "okx/sub-01".
	OKX(ref string) (OKXCredentials, error)
}

// Writer stores single secret values. The console uses it for counterparty
// FIX passwords only; OKX keys are never written from the console.
type Writer interface {
	PutSecret(ctx context.Context, ref, value string) error
}

// Refresher is implemented by stores that keep values in memory: Forget
// makes the next read fetch the current value.
type Refresher interface {
	Forget(ref string)
}

// EnvStore reads secrets from environment variables. A reference such as
// "okx/sub-01" maps to BRIDGE_SECRET_OKX_SUB_01 for single values, and to
// BRIDGE_SECRET_OKX_SUB_01_API_KEY / _SECRET_KEY / _PASSPHRASE for OKX keys.
type EnvStore struct {
	Lookup func(string) (string, bool) // defaults to os.LookupEnv
}

// EnvName converts a reference into its environment variable prefix.
func EnvName(ref string) string {
	var b strings.Builder
	b.WriteString("BRIDGE_SECRET_")
	for _, r := range strings.ToUpper(ref) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (e EnvStore) lookup(k string) (string, bool) {
	if e.Lookup != nil {
		return e.Lookup(k)
	}
	return os.LookupEnv(k)
}

// Secret implements Store.
func (e EnvStore) Secret(ref string) (string, error) {
	v, ok := e.lookup(EnvName(ref))
	if !ok || v == "" {
		return "", fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	return v, nil
}

// OKX implements Store.
func (e EnvStore) OKX(ref string) (OKXCredentials, error) {
	p := EnvName(ref)
	k, ok1 := e.lookup(p + "_API_KEY")
	s, ok2 := e.lookup(p + "_SECRET_KEY")
	pp, ok3 := e.lookup(p + "_PASSPHRASE")
	if !ok1 || !ok2 || !ok3 || k == "" || s == "" || pp == "" {
		return OKXCredentials{}, fmt.Errorf("%w: okx credentials %s", ErrNotFound, ref)
	}
	return OKXCredentials{APIKey: k, SecretKey: s, Passphrase: pp}, nil
}
