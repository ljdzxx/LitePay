package model_test

import (
	"testing"

	"litepay/internal/crypto"
	"litepay/internal/model"
)

func TestParseCNYToCentsAndFormat(t *testing.T) {
	valid := []struct {
		in   string
		want int64
		fmt  string
	}{
		{"100", 10000, "100.00"},
		{"100.00", 10000, "100.00"},
		{"100.01", 10001, "100.01"},
		{"0.01", 1, "0.01"},
		{"19.9", 1990, "19.90"},
		{"9999.99", 999999, "9999.99"},
	}
	for _, tc := range valid {
		got, err := model.ParseCNYToCents(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseCNYToCents(%q) = (%d, %v), want %d", tc.in, got, err, tc.want)
		}
		if f := model.FormatCents(got); f != tc.fmt {
			t.Fatalf("FormatCents(%d) = %q, want %q", got, f, tc.fmt)
		}
	}

	invalid := []string{"", "0", "0.00", "-10", "+10", "1e2", "10.001", "abc", "999999999"}
	for _, raw := range invalid {
		if _, err := model.ParseCNYToCents(raw); err == nil {
			t.Fatalf("expected ParseCNYToCents(%q) to fail", raw)
		}
	}
}

func TestSecretBoxRoundTrip(t *testing.T) {
	secret := "my-32-byte-master-secret-key-xyz"
	plain := "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkAgEAAoIBAQC..."
	enc, err := crypto.EncryptAtRest(plain, secret)
	if err != nil || enc == plain {
		t.Fatalf("EncryptAtRest failed: %v", err)
	}
	dec, err := crypto.DecryptAtRest(enc, secret)
	if err != nil || dec != plain {
		t.Fatalf("DecryptAtRest failed: %v, got %q", err, dec)
	}
	if _, err := crypto.DecryptAtRest(enc, "wrong-key"); err == nil {
		t.Fatalf("expected DecryptAtRest with wrong key to fail")
	}
}
