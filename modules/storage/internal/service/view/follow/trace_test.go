package follow

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

// traceReader 记下跟随器每次读到变更的那次读取的链路号（WaitApplied 扫描用的读取不带等待，不记）。
type traceReader struct {
	store *pebble.Store
	mu    sync.Mutex
	reads []string
}

func (r *traceReader) ReadDatasetChanges(ctx context.Context, req *pb.ReadDatasetChangesReq, _ ...client.Option) (*pb.ReadDatasetChangesRsp, error) {
	rsp, err := r.store.ReadDatasetChanges(ctx, req)
	if err == nil && req.GetWaitMs() > 0 && len(rsp.GetChanges()) > 0 {
		r.mu.Lock()
		r.reads = append(r.reads, tracecontext.FromContext(ctx))
		r.mu.Unlock()
	}
	return rsp, err
}

// traceTarget 记下应用的行、发布的标记与当时上下文里的链路号；跟随进度存在内存里。
type traceTarget struct {
	mu     sync.Mutex
	saved  viewindex.FollowState
	events []string
	traces []string
}

func (t *traceTarget) record(ctx context.Context, event string) {
	t.events = append(t.events, event)
	t.traces = append(t.traces, tracecontext.FromContext(ctx))
}

func (t *traceTarget) LoadState(context.Context) (viewindex.FollowState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.saved, nil
}

func (t *traceTarget) ApplyRows(ctx context.Context, changes []*pb.DatasetChange, cursor viewindex.ChangeCursor) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, change := range changes {
		t.record(ctx, fmt.Sprintf("rows:%d", change.GetSequence()))
	}
	t.saved.Cursor = cursor
	return true, nil
}

func (t *traceTarget) PublishMarker(ctx context.Context, change *pb.DatasetChange) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.record(ctx, fmt.Sprintf("marker:%d", change.GetSequence()))
	return nil
}

func (t *traceTarget) SaveState(_ context.Context, state viewindex.FollowState) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.saved.Cursor = state.Cursor
	return nil
}

func (t *traceTarget) Rebuild(context.Context) (viewindex.FollowState, error) {
	return viewindex.FollowState{}, fmt.Errorf("这个测试不该重建")
}

func (t *traceTarget) snapshot() ([]string, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.events...), append([]string(nil), t.traces...)
}

// 跟随器每一步一个链路号：同一步里读变更、应用行、发布完成标记与日志同号，相邻两步不同。
func TestFollowerStartsTracePerStep(t *testing.T) {
	logs := tracetest.Observe(t)
	store := openStore(t, filepath.Join(t.TempDir(), "db"))
	writeRow(t, store, "d", "A", testBase)
	writeMarker(t, store, "d", testBase)
	target := &traceTarget{saved: viewindex.FollowState{Cursor: viewindex.ChangeCursor{StoreID: headOf(t, store).StoreID}}}
	reader := &traceReader{store: store}
	m, err := NewManager(context.Background(), Options{Reader: reader, Wait: 100 * time.Millisecond, PersistInterval: time.Hour})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	m.Ensure(Key{SpaceID: "s", DatasetID: "d"}, target)
	waitApplied(t, m, "d")
	writeMarker(t, store, "d", testBase.Add(5*time.Minute))
	waitApplied(t, m, "d")

	events, traces := target.snapshot()
	require.Equal(t, []string{"rows:1", "marker:2", "marker:3"}, events)
	first, second := traces[0], traces[2]
	require.True(t, tracecontext.Valid(first) && tracecontext.Valid(second))
	require.Equal(t, first, traces[1], "同一步里应用的行与发布的标记同号")
	require.NotEqual(t, first, second, "相邻两步的号不同")
	reader.mu.Lock()
	require.Equal(t, []string{first, second}, reader.reads, "读到变更的那次读取与应用、发布同号")
	reader.mu.Unlock()

	var found bool
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "开始跟随变更日志") {
			found = true
			require.Equal(t, []string{first}, tracetest.Values(entry, tracecontext.Field), "这一步的日志带这一步的号，且只有一个")
		}
	}
	require.True(t, found)
}
