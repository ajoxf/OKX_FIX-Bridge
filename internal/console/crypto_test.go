package console

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

// RFC 6238 appendix B (SHA1), cut to 6 digits.
func TestTOTPRFCVectors(t *testing.T) {
	key := []byte("12345678901234567890")
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key)
	for _, c := range []struct {
		at   int64
		want string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}} {
		if got := totpCode(key, c.at/30); got != c.want {
			t.Errorf("T=%d: %s want %s", c.at, got, c.want)
		}
		step, ok := VerifyTOTP(secret, c.want, time.Unix(c.at, 0), 0)
		if !ok || step != c.at/30 {
			t.Errorf("verify T=%d failed", c.at)
		}
		if _, ok := VerifyTOTP(secret, c.want, time.Unix(c.at, 0), step); ok {
			t.Errorf("T=%d: replay accepted", c.at)
		}
	}
	// ±1 step drift accepted, 2 steps refused.
	if _, ok := VerifyTOTP(secret, "287082", time.Unix(59+30, 0), 0); !ok {
		t.Error("one step late refused")
	}
	if _, ok := VerifyTOTP(secret, "287082", time.Unix(59+61, 0), 0); ok {
		t.Error("two steps late accepted")
	}
	if !strings.HasPrefix(TOTPURI("Nexus", "alice", secret), "otpauth://totp/Nexus:alice?") {
		t.Error(TOTPURI("Nexus", "alice", secret))
	}
}

func TestSealerAndPasswords(t *testing.T) {
	if _, err := NewSealer("short"); err == nil {
		t.Fatal("short key accepted")
	}
	s, err := NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	sealed := s.Seal("JBSWY3DPEHPK3PXP")
	if strings.Contains(sealed, "JBSWY3DP") || sealed == s.Seal("JBSWY3DPEHPK3PXP") {
		t.Fatal("not encrypted or no fresh nonce")
	}
	if p, err := s.Open(sealed); err != nil || p != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("%q %v", p, err)
	}
	other, _ := NewSealer("YWJjZGVmMDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODk=")
	if _, err := other.Open(sealed); err == nil {
		t.Fatal("wrong key opened it")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password accepted")
	}
	h, err := HashPassword("correct horse battery")
	if err != nil || !PasswordOK(h, "correct horse battery") || PasswordOK(h, "correct horse batterx") {
		t.Fatal("password hash")
	}
}
