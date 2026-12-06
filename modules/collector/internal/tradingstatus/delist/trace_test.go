package delist

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/stretchr/testify/require"
)

// traceSource 记下每次 Fetch 时上下文里的链路号；第 1 次返回 notices，第 2 次之后取消 Run 的上下文。
type traceSource struct {
	notices []Notice
	cancel  context.CancelFunc
	traces  []string
}

func (s *traceSource) Name() string { return "trace" }
func (s *traceSource) Fetch(ctx context.Context) ([]Notice, error) {
	s.traces = append(s.traces, tracecontext.FromContext(ctx))
	if len(s.traces) == 1 {
		return s.notices, nil
	}
	s.cancel()
	return nil, nil
}

// 退市检测每一轮一个链路号：同一轮里取数、登记的通知与日志同号，相邻两轮不同。
func TestDetectorRunStartsTracePerRound(t *testing.T) {
	logs := tracetest.Observe(t)
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	notice := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "FOO-USDT-SWAP", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	source := &traceSource{notices: []Notice{notice}, cancel: cancel}
	detector := &Detector{Sources: []Source{source}, Registrar: registrar, Interval: time.Millisecond}

	require.ErrorIs(t, detector.Run(ctx), context.Canceled)
	require.Len(t, source.traces, 2)
	first, second := source.traces[0], source.traces[1]
	require.True(t, tracecontext.Valid(first) && tracecontext.Valid(second))
	require.NotEqual(t, first, second, "相邻两轮的号不同")

	pending, err := db.Resample().PendingEvents(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	message, err := registry.UnmarshalMessage(pending[0].Payload)
	require.NoError(t, err)
	require.Equal(t, first, message.GetTraceId(), "发件表里的退市通知带登记那一轮的号")

	var found bool
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "发现标的即将下架") {
			found = true
			require.Equal(t, []string{first}, tracetest.Values(entry, tracecontext.Field), "这一轮的日志带这一轮的号，且只有一个")
		}
	}
	require.True(t, found)
}
