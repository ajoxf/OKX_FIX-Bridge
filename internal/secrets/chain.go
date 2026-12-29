package secrets

import (
	"context"
	"errors"
	"fmt"
)

// Chain is the live-test kit's store: AWS Secrets Manager (Primary) plus
// the server's env file (Fallback) for what the setup script makes.
//
//   - OKX keys come only from Primary: they are typed in on the AWS website,
//     never kept in a file on the server.
//   - Local references (the database address, the console key) come only
//     from Fallback, so the console works even when AWS cannot be reached
//     and can say why.
//   - Anything else (FIX passwords) comes from Primary, or from Fallback
//     when Primary does not have it; new values are written to Primary.
//
// Not allowed in production (config validation).
type Chain struct {
	Primary  Store
	Fallback Store
	Local    map[string]bool
}

// Secret implements Store.
func (c Chain) Secret(ref string) (string, error) {
	if c.Local[ref] {
		return c.Fallback.Secret(ref)
	}
	v, err := c.Primary.Secret(ref)
	if !errors.Is(err, ErrNotFound) {
		return v, err
	}
	v, ferr := c.Fallback.Secret(ref)
	if ferr != nil {
		return "", err // the primary's error names where the secret belongs
	}
	return v, nil
}

// OKX implements Store: Primary only.
func (c Chain) OKX(ref string) (OKXCredentials, error) { return c.Primary.OKX(ref) }

// PutSecret implements Writer: values are written to Primary.
func (c Chain) PutSecret(ctx context.Context, ref, value string) error {
	w, ok := c.Primary.(Writer)
	if !ok {
		return fmt.Errorf("secrets: %T cannot store values", c.Primary)
	}
	return w.PutSecret(ctx, ref, value)
}

// Forget implements Refresher.
func (c Chain) Forget(ref string) {
	if r, ok := c.Primary.(Refresher); ok {
		r.Forget(ref)
	}
}
