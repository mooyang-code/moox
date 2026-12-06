package report

import "testing"

func TestHealthStatusClassification(t *testing.T) {
	t.Parallel()
	if HealthStatusSeverity("healthy") != "" || HealthStatusSeverity("disabled") != "" || HealthStatusSeverity("down") != "critical" || HealthStatusSeverity("degraded") != "warning" {
		t.Fatal("unexpected HealthStatusSeverity mapping")
	}
	if !(HealthStatusRank("down") > HealthStatusRank("degraded") && HealthStatusRank("degraded") > HealthStatusRank("unknown") && HealthStatusRank("unknown") > HealthStatusRank("healthy")) {
		t.Fatal("unexpected HealthStatusRank ordering")
	}
}
