package bootstrap

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/stretchr/testify/require"
)

// 补采循环只看“模块暂停”和“空间手工暂停”：暂停时不跑，恢复追赶与运行阶段跑同样的一轮（只是节奏不同）。
func TestBackfillLoopFollowsLifecycleStagesAndManualPauses(t *testing.T) {
	var stageVal atomic.Value
	stageVal.Store(lifecycle.StagePaused)

	var mu sync.Mutex
	manual := map[string]bool{"stockcn": true}
	spaces := []string{"crypto", "stockcn"}
	var hits []string

	loop := newBackfillLoop(backfillLoopConfig{
		Spaces: func(context.Context) ([]string, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), spaces...), nil
		},
		ManualPaused: func(context.Context) (map[string]bool, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make(map[string]bool, len(manual))
			for k, v := range manual {
				out[k] = v
			}
			return out, nil
		},
		Stage: func() lifecycle.Stage {
			return stageVal.Load().(lifecycle.Stage)
		},
		Run: func(_ context.Context, spaceID string) {
			mu.Lock()
			hits = append(hits, spaceID)
			mu.Unlock()
		},
		SyncInterval:   20 * time.Millisecond,
		RunInterval:    25 * time.Millisecond,
		ResumeInterval: 15 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(ctx)
	}()

	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(hits)
	}

	// StagePaused：不跑任何补采。
	time.Sleep(60 * time.Millisecond)
	require.Zero(t, count())

	// StageResuming：跑整轮补采，跳过手工暂停的 stockcn。
	stageVal.Store(lifecycle.StageResuming)
	loop.Wake()
	require.Eventually(t, func() bool { return count() >= 2 }, time.Second, 10*time.Millisecond)
	mu.Lock()
	for _, s := range hits {
		require.Equal(t, "crypto", s, "手工暂停的 stockcn 在恢复追赶期不跑补采")
	}
	hits = nil
	mu.Unlock()

	// StageRunning：同样跑整轮，仍跳过手工暂停的 stockcn。
	stageVal.Store(lifecycle.StageRunning)
	loop.Wake()
	require.Eventually(t, func() bool { return count() >= 2 }, time.Second, 10*time.Millisecond)
	mu.Lock()
	for _, s := range hits {
		require.Equal(t, "crypto", s)
	}
	// 放开 stockcn 的手工暂停后，stockcn 也开始跑。
	manual["stockcn"] = false
	mu.Unlock()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range hits {
			if s == "stockcn" {
				return true
			}
		}
		return false
	}, time.Second, 10*time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("backfillLoop did not stop cleanly")
	}
}
