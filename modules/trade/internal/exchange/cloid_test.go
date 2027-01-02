package exchange

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestDeriveCloidFormatAndDeterminism(t *testing.T) {
	id := "moox-ord-2026-0001"
	cloid := DeriveCloid(id)
	if len(cloid) != CloidLength {
		t.Fatalf("len(DeriveCloid(%q)) = %d, want %d (%q)", id, len(cloid), CloidLength, cloid)
	}
	if !strings.HasPrefix(cloid, "0x") {
		t.Fatalf("cloid %q missing 0x prefix", cloid)
	}
	if !ValidCloid(cloid) {
		t.Fatalf("ValidCloid(%q) = false, want true", cloid)
	}
	sum := sha256.Sum256([]byte(id))
	want := "0x" + hex.EncodeToString(sum[:16])
	if cloid != want {
		t.Fatalf("DeriveCloid(%q) = %q, want %q", id, cloid, want)
	}
	if DeriveCloid("  "+id+"  ") != cloid {
		t.Fatalf("DeriveCloid should trim surrounding whitespace")
	}
	if DeriveCloid("another-order-id") == cloid {
		t.Fatalf("distinct clientOrderIDs produced identical cloid")
	}
	if DeriveCloid("   ") != "" {
		t.Fatalf("blank clientOrderID must return empty cloid")
	}
}

func TestResolveCloidIdempotent(t *testing.T) {
	id := "moox-ord-2026-0001"
	cloid := DeriveCloid(id)
	if got := ResolveCloid(id); got != cloid {
		t.Fatalf("ResolveCloid(raw) = %q, want %q", got, cloid)
	}
	if got := ResolveCloid("  " + strings.ToUpper(cloid) + "  "); got != cloid {
		t.Fatalf("ResolveCloid(already cloid) = %q, want %q (must not double-hash)", got, cloid)
	}
	if got := ResolveCloid("   "); got != "" {
		t.Fatalf("ResolveCloid(blank) = %q, want empty", got)
	}
}

func TestNormalizeAndValidCloid(t *testing.T) {
	valid := DeriveCloid("order-abc")
	upper := "0X" + strings.ToUpper(valid[2:])
	got, ok := NormalizeCloid("  " + upper + "  ")
	if !ok || got != valid {
		t.Fatalf("NormalizeCloid(%q) = (%q, %v), want (%q, true)", upper, got, ok, valid)
	}
	if ValidCloid(upper) {
		t.Fatalf("ValidCloid must require lowercase canonical format")
	}

	for _, bad := range []string{
		"",
		"0x",
		"0x1234",
		valid[2:],            // missing 0x
		valid + "0",          // 35 chars
		valid[:len(valid)-1], // 33 chars
		"0x" + strings.Repeat("g", 32),
	} {
		if _, ok := NormalizeCloid(bad); ok {
			t.Errorf("NormalizeCloid(%q) = true, want false", bad)
		}
		if ValidCloid(bad) {
			t.Errorf("ValidCloid(%q) = true, want false", bad)
		}
	}
}
