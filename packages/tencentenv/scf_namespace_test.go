package tencentenv

import "testing"

func TestPlanNamespace(t *testing.T) {
	if got := PlanNamespace(" Crypto "); got != "moox-crypto-plan" {
		t.Fatalf("PlanNamespace = %q", got)
	}
	cases := []struct {
		space, namespace string
		own              bool
	}{
		{"crypto", "moox-crypto-plan", true},
		{"crypto", "moox-crypto-plan-2", true},
		{"crypto", "moox-crypto-plan-12", true},
		{"crypto", "moox-crypto-plan-", false},
		{"crypto", "moox-crypto-plan-x", false},
		{"crypto", "moox-crypto-x-plan", false},
		{"crypto-x", "moox-crypto-plan", false},
		{"x", "moox-x-plan-plan", false},
		{"crypto", "default", false},
	}
	for _, c := range cases {
		if got := IsSpacePlanNamespace(c.space, c.namespace); got != c.own {
			t.Errorf("IsSpacePlanNamespace(%q, %q) = %v, want %v", c.space, c.namespace, got, c.own)
		}
	}
	for namespace, want := range map[string]bool{
		"moox-crypto-plan": true, "moox-crypto-plan-3": true, "moox-crypto-x-plan": true, "moox-stockcn-plan-2": true,
		"moox--plan": false, "moox-plan": false, "moox-crypto-ns2": false, "default": false, "moox-crypto-plan-": false,
	} {
		if got := IsPlanNamespace(namespace); got != want {
			t.Errorf("IsPlanNamespace(%q) = %v, want %v", namespace, got, want)
		}
	}
}
