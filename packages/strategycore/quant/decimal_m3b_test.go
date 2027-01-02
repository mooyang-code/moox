package quant

import (
	"math"
	"testing"
)

func TestDecimalCeilTo(t *testing.T) {
	cases := []struct {
		raw    string
		places int
		want   string
	}{
		{"0", 0, "0"},
		{"0", 2, "0"},
		{"7", 0, "7"},
		{"7.000000000000000001", 0, "8"},
		{"0.001", 0, "1"},
		{"1.00", 0, "1"},
		{"1.0001", 2, "1.01"},
		{"0.5047", 2, "0.51"},
		{"1.03", 2, "1.03"},
		{"-1.9", 0, "-1"},
		{"-1.234", 2, "-1.23"},
	}
	for _, tc := range cases {
		got := Must(tc.raw).CeilTo(tc.places).String()
		if got != tc.want {
			t.Fatalf("Must(%q).CeilTo(%d) = %q, want %q", tc.raw, tc.places, got, tc.want)
		}
	}
}

func TestFromFloat64ExactShortestDecimalAndZeroAllocs(t *testing.T) {
	cases := []struct {
		val  float64
		want string
	}{
		{0, "0"},
		{math.Copysign(0, -1), "0"},
		{0.07, "0.07"},
		{0.1, "0.1"},
		{0.25, "0.25"},
		{12.3, "12.3"},
		{376.2, "376.2"},
		{-485.44, "-485.44"},
		{1e-18, "0.000000000000000001"},
		{1e-20, "0"},
	}
	for _, tc := range cases {
		got, err := FromFloat64(tc.val)
		if err != nil {
			t.Fatalf("FromFloat64(%v) unexpected error: %v", tc.val, err)
		}
		if got.String() != tc.want {
			t.Fatalf("FromFloat64(%v) = %q, want %q", tc.val, got.String(), tc.want)
		}
	}

	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e18, -1e18, 1e30} {
		if _, err := FromFloat64(bad); err == nil {
			t.Fatalf("FromFloat64(%v) expected error, got nil", bad)
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		d, err := FromFloat64(0.07)
		if err != nil || d.IsZero() {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("FromFloat64 expected 0 allocs/op, got %.2f", allocs)
	}
}
