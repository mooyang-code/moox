package localdata

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/stretchr/testify/require"
)

type hookedStorage struct {
	*fakeStorage
	mu           sync.Mutex
	onReadWindow func(req storageio.ReadRequest)
}

func (h *hookedStorage) ReadWindow(ctx context.Context, req storageio.ReadRequest) (map[string]*storageio.Frame, error) {
	frames, err := h.fakeStorage.ReadWindow(ctx, req)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	hook := h.onReadWindow
	h.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	return frames, nil
}

// 复现并验证 1D-2：在线补历史（BackfillTask）与变更跟进（Follow）并发时必须按数据源锁串行。
// 若 BackfillTask 不持数据源锁：
//  1. Backfill 读到本地最早为 t5，从 Storage 读到 [t0, t5) 的旧值（含 t2=102）；
//  2. Storage 修正 t2=902（变更 seq+1）；
//  3. Follow 读到该变更，因本地最早尚未前移而截掉并推进同步位点；
//  4. Backfill 随后把旧值 t2=102 写进本地，此后 Follow 不再看到该变更，历史修正永久丢失。
func TestBackfillTaskSerializesWithFollowAndPreservesHistoryRevision(t *testing.T) {
	ctx := context.Background()
	st, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	base := newFakeStorage()
	// 初始 Storage 有 t0..t9，close = 100 + m（t2 旧值为 102）。
	base.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	hs := &hookedStorage{fakeStorage: base}

	data := New(Config{
		Store:    st,
		Storage:  hs,
		Now:      func() time.Time { return at(10) },
		Lookback: func(seriesstore.Source) int { return 5 },
	})
	set := domain.EngineTask{
		Set: domain.FactorTask{TaskID: "ftask_a", SpaceID: "crypto", SourceDatasetID: "spot", Freq: "1m"},
		Members: domain.AsMembers(
			domain.MustDefinition("ma", "ma", "output: ts_mean(close, 3)\n"),
		),
	}
	// Prepare 只拉最近 5 根 [t5, t10)，本地 Earliest=t5, Latest=t9。
	require.NoError(t, data.Prepare(ctx, set, []string{"BTC"}))
	src := sourceOf(set.Set)
	bounds, ok, err := st.Bounds(src, "BTC")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, at(5), bounds.Earliest)
	require.Equal(t, at(9), bounds.Latest)

	// 在 BackfillTask 读完 [t0, t5) 旧值后、写本地前卡住。
	backfillRead := make(chan struct{})
	releaseBackfill := make(chan struct{})
	var once sync.Once
	hs.mu.Lock()
	hs.onReadWindow = func(req storageio.ReadRequest) {
		if req.Start.Equal(at(0)) && req.End.Equal(at(5)) {
			once.Do(func() {
				close(backfillRead)
				<-releaseBackfill
			})
		}
	}
	hs.mu.Unlock()

	backfillErrCh := make(chan error, 1)
	go func() {
		_, err := data.BackfillTask(ctx, set, []string{"BTC"}, 10, nil)
		backfillErrCh <- err
	}()

	select {
	case <-backfillRead:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 BackfillTask 读取历史超时")
	}

	// 此时 Storage 修正 t2 的 close：102 -> 902（追加一条变更日志）。
	base.put("BTC", 900, 2)

	// 并发触发 Follow。
	followDone := make(chan error, 1)
	go func() {
		_, err := data.Follow(ctx)
		followDone <- err
	}()

	// 给 Follow 一点调度时间：未串行时它会立刻穿透并推进位点，串行时它会被数据源锁挡住。
	select {
	case err := <-followDone:
		t.Fatalf("BackfillTask 持有数据源锁期间 Follow 不应提前完成（err=%v）", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseBackfill)

	require.NoError(t, <-backfillErrCh)
	require.NoError(t, <-followDone)

	// 再跟进一次确保没有任何未消费的变更日志。
	_, err = data.Follow(ctx)
	require.NoError(t, err)

	// 校验本地存储 t2 的值必须是修正后的 902，绝不能丢失修正留在 102。
	got, err := st.ReadRange(ctx, src, []string{"BTC"}, at(2), at(3))
	require.NoError(t, err)
	cols := got["BTC"]
	require.NotNil(t, cols)
	require.Equal(t, 1, cols.Len())
	closeIdx := cols.FieldIndex("close")
	require.GreaterOrEqual(t, closeIdx, 0)
	require.Equal(t, 902.0, cols.Cols[closeIdx].F[0], "历史修正 t2=902 不能因并发补历史而丢失")
}

// 1D-2：BackfillTask 在线补历史后，若内存窗口已载入，必须重载有写入的标的，窗口立即看到补齐的历史根数。
func TestBackfillTaskReloadsLoadedWindow(t *testing.T) {
	ctx := context.Background()
	st, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	storage := newFakeStorage()
	// 先只在 Storage 放 t5..t9，让 Prepare 把本地和窗口拉到 5 根（窗口容量 Lookback=10）。
	storage.put("BTC", 100, 5, 6, 7, 8, 9)
	data := New(Config{
		Store:    st,
		Storage:  storage,
		Now:      func() time.Time { return at(10) },
		Lookback: func(seriesstore.Source) int { return 10 },
	})
	set := domain.EngineTask{
		Set:     domain.FactorTask{TaskID: "ftask_a", SpaceID: "crypto", SourceDatasetID: "spot", Freq: "1m"},
		Members: domain.AsMembers(domain.MustDefinition("ma", "ma", "output: ts_mean(close, 3)\n")),
	}
	require.NoError(t, data.Prepare(ctx, set, []string{"BTC"}))

	// 随后 Storage 补进了更早的历史 t0..t4，在线调用 BackfillTask 补到 10 根。
	storage.put("BTC", 100, 0, 1, 2, 3, 4)
	n, err := data.BackfillTask(ctx, set, []string{"BTC"}, 10, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	src := sourceOf(set.Set)
	sourceState := data.lookup(src)
	require.NotNil(t, sourceState)
	require.NotNil(t, sourceState.window)
	view := sourceState.window.Acquire([]string{"BTC"}, at(9).Unix())
	defer view.Release()
	series := view.Series("BTC")
	require.Len(t, series, 1)
	require.Equal(t, 10, series[0].N, "窗口重载后应包含补齐的 10 根历史")
	require.Equal(t, at(0).Unix(), series[0].Start)
}
