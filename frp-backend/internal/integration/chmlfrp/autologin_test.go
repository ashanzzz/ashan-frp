package chmlfrp

import (
	"testing"
	"time"
)

// RFC 6238 test vector: base32 "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" (which is "12345678901234567890")
// At T=59, 6-digit = 287082
func TestTotpCodeRFC6238Vector(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	// T=59 => counter = 1 (59/30=1), 6-digit = 287082
	code := totpCode(secret, time.Unix(59, 0))
	if code != "287082" {
		t.Errorf("totpCode RFC vector T=59: got %s, want 287082", code)
	}
	// T=1111111109 => counter = 37037036, 6-digit = 081804
	code2 := totpCode(secret, time.Unix(1111111109, 0))
	if code2 != "081804" {
		t.Errorf("totpCode RFC vector T=1111111109: got %s, want 081804", code2)
	}
}

func TestEncodeDecodeAccountPassword(t *testing.T) {
	pw := "my-secure-password"
	totp := "JBSWY3DPEHPK3PXP"
	raw, err := EncodeAccountPassword(pw, totp)
	if err != nil {
		t.Fatalf("EncodeAccountPassword: %v", err)
	}
	pw2, totp2 := DecodeAccountSecret(raw)
	if pw2 != pw || totp2 != totp {
		t.Errorf("decode mismatch: got pw=%q totp=%q, want pw=%q totp=%q", pw2, totp2, pw, totp)
	}
}
