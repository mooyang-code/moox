package klinecheck

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/stretchr/testify/require"
)

// traceInvoker 记下调用补采函数时上下文里的链路号。
type traceInvoker struct {
	next   Invoker
	traces []string
}

func (i *traceInvoker) Invoke(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error) {
	i.traces = append(i.traces, tracecontext.FromContext(ctx))
	return i.next.Invoke(ctx, spaceID, functionName, event)
}

// 每一块用块 ID 作链路号：盖过这一轮的号，日志、对补采函数的调用与发给函数的 request_id 都是块 ID。
func TestRunChunkUsesChunkIDAsTraceID(t *testing.T) {
	logs := tracetest.Observe(t)
	b, healing, _, base := newBackfillFixture(t)
	invoker := &traceInvoker{next: healing}
	b.Invoker = invoker
	round := tracecontext.Start(context.Background(), "tick-round-1")
	jobID, _, err := b.Submit(round, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour)}, store.BackfillSourceAuto)
	require.NoError(t, err)

	// 成功的一块：调用带块 ID，请求的 request_id 也是块 ID（函数那边按它设号）。
	chunk := claimOne(t, b, jobID)
	require.True(t, b.runChunk(round, "crypto", chunk, false, false, true))
	require.Equal(t, []string{chunk.ChunkID}, invoker.traces)
	require.Equal(t, chunk.ChunkID, healing.events[0]["request_id"])

	// 补采函数占满退回的一块：退回的日志带块 ID。
	retry, _, err := b.Submit(round, JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, store.BackfillSourceAuto)
	require.NoError(t, err)
	key := functionKey("crypto", "binance-spot", "ap-nanjing")
	for range DefaultMaxInFlight {
		require.True(t, b.acquireFunction(key, DefaultMaxInFlight))
	}
	requeued := claimOne(t, b, retry)
	require.False(t, b.runChunk(round, "crypto", requeued, false, false, true))
	var found bool
	for _, entry := range logs.FilterMessageSnippet("executor is not ready").All() {
		found = true
		require.Equal(t, []string{requeued.ChunkID}, tracetest.Values(entry, tracecontext.Field))
	}
	require.True(t, found, "退回的一块应写日志")
}
