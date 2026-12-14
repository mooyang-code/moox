package report

import (
	"testing"

	dto "github.com/prometheus/client_model/go"
)

func requireMetricFamily(t *testing.T, families []*dto.MetricFamily, name string) {
	t.Helper()
	for _, family := range families {
		if family.GetName() == name {
			return
		}
	}
	t.Fatalf("metric family %q not found", name)
}

func requireNoLabels(t *testing.T, families []*dto.MetricFamily, forbidden ...string) {
	t.Helper()
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				for _, name := range forbidden {
					if label.GetName() == name {
						t.Fatalf("metric family %q contains forbidden label %q", family.GetName(), name)
					}
				}
			}
		}
	}
}
