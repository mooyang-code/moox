package fetchplan

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestStreamMetricsObserveFundingFixes(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewStreamMetrics(reg)

	m.ObserveFundingFixes("crypto", "binance-swap", 3)
	m.ObserveFundingFixes("crypto", "binance-swap", 2)
	m.ObserveFundingFixes("crypto", "binance-swap", 0)
	m.ObserveFundingFixes("crypto", "okx-swap", 1)

	require.Equal(t, 5.0, testutil.ToFloat64(m.fundingFixes.WithLabelValues("crypto", "binance-swap")))
	require.Equal(t, 1.0, testutil.ToFloat64(m.fundingFixes.WithLabelValues("crypto", "okx-swap")))
	require.NotPanics(t, func() { (*StreamMetrics)(nil).ObserveFundingFixes("crypto", "binance-swap", 1) })
}
