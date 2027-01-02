package enginehub

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/store"
	"github.com/stretchr/testify/require"
)

func TestSnapshotOnlyEnabledTasksAndMembersWithSource(t *testing.T) {
	hub, db, _ := newTestHub(t)
	seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled, "cci": domain.MemberStatusDisabled})
	disabled := seedTask(t, db, "task_b", map[string]string{"bias": domain.MemberStatusEnabled})
	require.NoError(t, db.SetTaskStatus(context.Background(), disabled.TaskID, domain.TaskStatusEnabled, domain.TaskStatusDisabled))

	hash, notModified, sets, _, err := hub.Snapshot(context.Background(), "")

	require.NoError(t, err)
	require.False(t, notModified)
	require.NotEmpty(t, hash)
	require.Len(t, sets, 1)
	require.Equal(t, "task_a", sets[0].Task.TaskID)
	require.Len(t, sets[0].Members, 1)
	require.Equal(t, "bias", sets[0].Members[0].Factor.FactorID)
	require.NotEmpty(t, sets[0].Members[0].Factor.Spec)
	require.Equal(t, []string{"bias"}, sets[0].Members[0].Factor.Outputs)
	require.False(t, sets[0].ResultReady)
}

func TestSnapshotNotModifiedWhenHashMatches(t *testing.T) {
	hub, db, _ := newTestHub(t)
	seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled})
	hash, _, _, _, err := hub.Snapshot(context.Background(), "")
	require.NoError(t, err)

	again, notModified, sets, existing, err := hub.Snapshot(context.Background(), hash)

	require.NoError(t, err)
	require.True(t, notModified)
	require.Nil(t, sets)
	require.Nil(t, existing)
	require.Equal(t, hash, again)
}

func TestCatalogHashChanges(t *testing.T) {
	hub, db, _ := newTestHub(t)
	ctx := context.Background()
	seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled, "cci": domain.MemberStatusDisabled})
	base, _, _, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)

	hub.SetResultReady("task_a", true)
	ready, _, _, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.NotEqual(t, base, ready, "result readiness changes the hash")

	require.NoError(t, db.SetMemberStatus(ctx, "task_a", "cci", domain.MemberStatusDisabled, domain.MemberStatusEnabled))
	member, _, _, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.NotEqual(t, ready, member, "enabling a member changes the hash")

	require.NoError(t, db.SetMemberStatus(ctx, "task_a", "cci", domain.MemberStatusEnabled, domain.MemberStatusDisabled))
	edited := domain.MustDefinition("cci", "cci", "output: close * 2\n")
	require.NoError(t, db.UpdateFactor(ctx, edited))
	unchanged, _, _, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.Equal(t, ready, unchanged, "editing a disabled member does not change what the engine computes")

}

// 成员的固定参数进目录指纹：同一成员键换了参数，引擎必须重新同步。
func TestCatalogHashCoversMemberParams(t *testing.T) {
	member := domain.AsMembers(testFactor("bias"))[0]
	base := []domain.EngineTask{{Task: domain.FactorTask{TaskID: "task_a"}, Members: []domain.MemberDef{member}}}
	first, err := CatalogHash(base, []string{"task_a"})
	require.NoError(t, err)

	member.Params = map[string]float64{"window": 20}
	withParams, err := CatalogHash([]domain.EngineTask{{Task: domain.FactorTask{TaskID: "task_a"}, Members: []domain.MemberDef{member}}}, []string{"task_a"})
	require.NoError(t, err)
	require.NotEqual(t, first, withParams)

	member.Params = map[string]float64{"window": 50}
	other, err := CatalogHash([]domain.EngineTask{{Task: domain.FactorTask{TaskID: "task_a"}, Members: []domain.MemberDef{member}}}, []string{"task_a"})
	require.NoError(t, err)
	require.NotEqual(t, withParams, other)
}

func TestCatalogHashIgnoresTimestamps(t *testing.T) {
	sets := []domain.EngineTask{{Task: domain.FactorTask{TaskID: "task_a"}, Members: domain.AsMembers(testFactor("bias"))}}
	first, err := CatalogHash(sets, []string{"task_a"})
	require.NoError(t, err)
	sets[0].Task.UpdatedAt = sets[0].Task.UpdatedAt.Add(1)
	sets[0].Members[0].Factor.UpdatedAt = sets[0].Members[0].Factor.UpdatedAt.Add(1)

	second, err := CatalogHash(sets, []string{"task_a"})

	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestCatalogInSyncComparesHeartbeatHash(t *testing.T) {
	hub, db, _ := newTestHub(t)
	ctx := context.Background()
	seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled})
	hash, _, _, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)

	_, err = hub.Heartbeat(ctx, engineA, domain.EngineStatus{CatalogHash: hash})
	require.NoError(t, err)
	info, _, _, err := hub.Engine(ctx)
	require.NoError(t, err)
	require.True(t, info.CatalogInSync)

	hub.SetResultReady("task_a", true)
	info, _, _, err = hub.Engine(ctx)
	require.NoError(t, err)
	require.False(t, info.CatalogInSync)
}

// 源数据集在历史补齐中：任务的 SourceSeeding 为真并进目录指纹；补齐结束后恢复，指纹随之变化。
func TestSnapshotMarksSourceSeedingAndHashesIt(t *testing.T) {
	hub, db, _ := newTestHub(t)
	ctx := context.Background()
	task := seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled})
	base, _, sets, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.False(t, sets[0].SourceSeeding)

	hub.SetHistorySeeds([]store.SeedKey{
		{SpaceID: task.SpaceID, DatasetID: task.SourceDatasetID, Freq: task.Freq},
		{SpaceID: "other", DatasetID: "other", Freq: "1m"},
	})
	seeding, notModified, sets, _, err := hub.Snapshot(ctx, base)
	require.NoError(t, err)
	require.False(t, notModified)
	require.True(t, sets[0].SourceSeeding)
	require.NotEqual(t, base, seeding, "补齐状态进目录指纹")

	// 别的数据集在补齐不影响本任务。
	hub.SetHistorySeeds([]store.SeedKey{{SpaceID: task.SpaceID, DatasetID: "unrelated", Freq: task.Freq}})
	released, _, sets, _, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.False(t, sets[0].SourceSeeding)
	require.Equal(t, base, released)
}

// 已放行（更早历史后台补）：按同一源各启用任务的最大回看判断。放行根数装得下就先算；
// 只要有一个长回看任务装不下，整个源（含短回看任务）继续等；长回看任务停用后短任务恢复计算。
func TestSnapshotReleasedSourceUsesMaxLookback(t *testing.T) {
	hub, db, _ := newTestHub(t)
	ctx := context.Background()
	short := seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled})
	long := short
	long.TaskID, long.Name, long.ResultDatasetID = "task_long", "长回看任务", "dataset_factor_long"
	require.NoError(t, db.CreateTask(ctx, long))
	require.NoError(t, db.CreateFactor(ctx, domain.MustDefinition("slow", "slow", "output: ts_mean(close, 2000)\n")))
	_, err := db.AddMember(ctx, long.TaskID, "slow", "slow", domain.MemberKindFixed, nil, domain.MemberStatusEnabled)
	require.NoError(t, err)

	seeding := func(released int) map[string]bool {
		hub.SetHistorySeeds([]store.SeedKey{{SpaceID: short.SpaceID, DatasetID: short.SourceDatasetID, Freq: short.Freq, ReleasedBars: released}})
		_, _, sets, _, err := hub.Snapshot(ctx, "")
		require.NoError(t, err)
		out := map[string]bool{}
		for _, set := range sets {
			out[set.Task.TaskID] = set.SourceSeeding
		}
		return out
	}

	require.Equal(t, map[string]bool{"task_a": true, "task_long": true}, seeding(0), "未放行")
	require.Equal(t, map[string]bool{"task_a": true, "task_long": true}, seeding(1000), "长回看装不下，整个源等")
	require.Equal(t, map[string]bool{"task_a": false, "task_long": false}, seeding(2000), "装得下就放行")

	require.NoError(t, db.SetTaskStatus(ctx, long.TaskID, domain.TaskStatusEnabled, domain.TaskStatusDisabled))
	require.Equal(t, map[string]bool{"task_a": false}, seeding(200), "只剩短回看任务")
}

// Snapshot 返回全量现存任务 ID（含停用任务），且删除已停用的任务会改变目录指纹，确保引擎感知删除并清理本地状态。
func TestSnapshotTracksDisabledAndDeletedTasks(t *testing.T) {
	hub, db, _ := newTestHub(t)
	ctx := context.Background()
	seedTask(t, db, "task_a", map[string]string{"bias": domain.MemberStatusEnabled})
	seedTask(t, db, "task_b", map[string]string{"bias": domain.MemberStatusDisabled})
	require.NoError(t, db.SetTaskStatus(ctx, "task_b", domain.TaskStatusEnabled, domain.TaskStatusDisabled))

	hashWithDisabled, notModified, sets, existing, err := hub.Snapshot(ctx, "")
	require.NoError(t, err)
	require.False(t, notModified)
	require.Len(t, sets, 1)
	require.Equal(t, "task_a", sets[0].Task.TaskID)
	require.Equal(t, []string{"task_a", "task_b"}, existing)

	// 删除已停用的 task_b 后：启用任务集合未变，但 existing_task_ids 与 catalog_hash 都必须变化。
	require.NoError(t, db.RemoveMember(ctx, "task_b", "bias"))
	require.NoError(t, db.DeleteTask(ctx, "task_b"))

	hashAfterDelete, notModified, sets, existing, err := hub.Snapshot(ctx, hashWithDisabled)
	require.NoError(t, err)
	require.False(t, notModified, "删除已停用任务必须使旧 catalog_hash 失效")
	require.NotEqual(t, hashWithDisabled, hashAfterDelete)
	require.Len(t, sets, 1)
	require.Equal(t, []string{"task_a"}, existing)
}
