package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

const minUnixMilli int64 = 1_000_000_000_000

// 空间、数据集写进空库再读回：created_at、updated_at 是 Unix 毫秒整数，创建返回值与读回值相同（查询索引按它认数据集）。
func TestMetadataTimestampsRoundTripAsMillis(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	// 带亚毫秒部分：截断到毫秒后写入 INTEGER 列，读回必须与创建时返回的毫秒数一致。
	createTime := time.Date(2026, time.November, 24, 8, 30, 15, 123456789, time.UTC)
	store.now = func() time.Time { return createTime }

	space, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Space"})
	if err != nil {
		t.Fatal(err)
	}
	if space.GetCreatedAt() != createTime.UnixMilli() || space.GetUpdatedAt() != createTime.UnixMilli() {
		t.Fatalf("CreateSpace 返回 %d/%d，期望 %d", space.GetCreatedAt(), space.GetUpdatedAt(), createTime.UnixMilli())
	}
	if space.GetCreatedAt() < minUnixMilli {
		t.Fatalf("CreateSpace 时间非毫秒量级：%d", space.GetCreatedAt())
	}
	gotSpace, err := store.GetSpace(ctx, "space")
	if err != nil {
		t.Fatal(err)
	}
	if gotSpace.GetCreatedAt() != space.GetCreatedAt() || gotSpace.GetUpdatedAt() != space.GetUpdatedAt() {
		t.Fatalf("GetSpace 读回 %d/%d，创建返回 %d/%d", gotSpace.GetCreatedAt(), gotSpace.GetUpdatedAt(), space.GetCreatedAt(), space.GetUpdatedAt())
	}
	listed, _, err := store.ListSpaces(ctx, "", nil)
	if err != nil || len(listed) != 1 || listed[0].GetCreatedAt() != space.GetCreatedAt() {
		t.Fatalf("ListSpaces = %v, %v", listed, err)
	}
	if _, err := store.UpsertDataSource(ctx, &pb.DataSource{SpaceId: "space", DataSourceId: "source", Name: "source"}); err != nil {
		t.Fatal(err)
	}

	created := createTestDataset(t, ctx, store, "dataset")
	if created.GetCreatedAt() != createTime.UnixMilli() || created.GetUpdatedAt() != createTime.UnixMilli() {
		t.Fatalf("CreateDataset 返回 %d/%d，期望 %d", created.GetCreatedAt(), created.GetUpdatedAt(), createTime.UnixMilli())
	}
	got, err := store.GetDataset(ctx, "space", "dataset")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCreatedAt() != created.GetCreatedAt() || got.GetUpdatedAt() != created.GetUpdatedAt() {
		t.Fatalf("GetDataset 读回 %d/%d，创建返回 %d/%d", got.GetCreatedAt(), got.GetUpdatedAt(), created.GetCreatedAt(), created.GetUpdatedAt())
	}

	updateTime := createTime.Add(90*time.Second + 654321*time.Nanosecond)
	store.now = func() time.Time { return updateTime }
	updated, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset", Name: "renamed"})
	if err != nil {
		t.Fatal(err)
	}
	got, err = store.GetDataset(ctx, "space", "dataset")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCreatedAt() != created.GetCreatedAt() || got.GetUpdatedAt() != updateTime.UnixMilli() || updated.GetUpdatedAt() != got.GetUpdatedAt() {
		t.Fatalf("更新后读回 %d/%d（返回 updated_at=%d），期望 created_at=%d updated_at=%d", got.GetCreatedAt(), got.GetUpdatedAt(), updated.GetUpdatedAt(), created.GetCreatedAt(), updateTime.UnixMilli())
	}
	if got.GetUpdatedAt() < minUnixMilli {
		t.Fatalf("UpdateDataset 时间非毫秒量级：%d", got.GetUpdatedAt())
	}
}

// 空间的创建时间与更新时间都是 Unix 毫秒：创建按写入方的时钟写入、读回一致，更新后由 mtime 触发器刷新。
func TestCreateAndUpdateSpaceTimestampsAsMillis(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	// 创建时刻取两秒前：创建用写入方的时钟，更新由触发器取 SQLite 的时钟，同一毫秒内两边可能差 1 毫秒。
	created := time.Now().Add(-2 * time.Second).Truncate(time.Millisecond)
	store.now = func() time.Time { return created }
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Space"}); err != nil {
		t.Fatal(err)
	}
	space, err := store.GetSpace(ctx, "space")
	if err != nil {
		t.Fatal(err)
	}
	if space.GetCreatedAt() < minUnixMilli || space.GetCreatedAt() != created.UnixMilli() || space.GetUpdatedAt() != created.UnixMilli() {
		t.Fatalf("CreateSpace 后读回 %d/%d，期望都是 %d", space.GetCreatedAt(), space.GetUpdatedAt(), created.UnixMilli())
	}
	updated, err := store.UpdateSpace(ctx, &pb.Space{SpaceId: "space", Name: "SpaceRenamed"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetUpdatedAt() < minUnixMilli || updated.GetUpdatedAt() <= space.GetUpdatedAt() || updated.GetCreatedAt() != space.GetCreatedAt() {
		t.Fatalf("UpdateSpace 读回 %d/%d，期望创建时间不变、更新时间晚于 %d", updated.GetCreatedAt(), updated.GetUpdatedAt(), space.GetUpdatedAt())
	}
}

// 数据来源的 created_at、updated_at 按库列回填：写入、单查、列表三处都不是 0 且为毫秒量级。
func TestDataSourceReadsTimestampsFromColumns(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	before := time.Now().Add(-2 * time.Second).UnixMilli()
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Space"}); err != nil {
		t.Fatal(err)
	}
	upserted, err := store.UpsertDataSource(ctx, &pb.DataSource{SpaceId: "space", DataSourceId: "source", Name: "source"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetDataSource(ctx, "space", "source")
	if err != nil {
		t.Fatal(err)
	}
	listed, _, err := store.ListDataSources(ctx, "space", "", nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListDataSources = %v, %v", listed, err)
	}
	for name, item := range map[string]*pb.DataSource{"UpsertDataSource": upserted, "GetDataSource": got, "ListDataSources": listed[0]} {
		if item.GetCreatedAt() < minUnixMilli || item.GetCreatedAt() < before || item.GetUpdatedAt() < before {
			t.Fatalf("%s 读回 %d/%d，应不早于 %d", name, item.GetCreatedAt(), item.GetUpdatedAt(), before)
		}
	}
}

// 验证时间列整数范围查询及 t_subject_tags.c_inactive_at 0/毫秒切换。
func TestMetadataTimestampsRangeQueryAndInactiveAt(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	t1 := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)
	t3 := t1.Add(20 * time.Minute)

	store.now = func() time.Time { return t1 }
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "s1", Name: "Space 1"}); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return t2 }
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "s2", Name: "Space 2"}); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return t3 }
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "s3", Name: "Space 3"}); err != nil {
		t.Fatal(err)
	}

	// 按 Unix 毫秒时间范围查询 t_spaces.c_ctime，精确命中 [t1+1m, t3-1m] 内的 s2。
	rows, err := store.db.QueryContext(ctx,
		`SELECT c_space_id, c_ctime FROM t_spaces WHERE c_ctime >= ? AND c_ctime <= ? ORDER BY c_ctime`,
		t1.Add(time.Minute).UnixMilli(), t3.Add(-time.Minute).UnixMilli(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var matched []string
	for rows.Next() {
		var id string
		var ctime int64
		if err := rows.Scan(&id, &ctime); err != nil {
			t.Fatal(err)
		}
		if ctime < minUnixMilli {
			t.Fatalf("space %s c_ctime = %d, want >= %d", id, ctime, minUnixMilli)
		}
		matched = append(matched, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || matched[0] != "s2" {
		t.Fatalf("range query matched %v, want [s2]", matched)
	}

	// 验证 t_subject_tags.c_inactive_at：在册为 0，停用后为毫秒整数，重新激活归 0，且支持范围查询。
	if _, err := store.UpsertTag(ctx, &pb.Tag{SpaceId: "s1", TagId: "manual", TagName: "Manual", Mode: metadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B"} {
		if _, err := store.UpsertSubject(ctx, &pb.Subject{SpaceId: "s1", SubjectId: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.AddTagMembers(ctx, "s1", "manual", []string{"A", "B"}); err != nil {
		t.Fatal(err)
	}
	members, _, err := store.ListTagMembers(ctx, metadata.TagMemberQuery{SpaceID: "s1", TagID: "manual"})
	if err != nil || len(members) != 2 {
		t.Fatalf("initial members = %v, %v", members, err)
	}
	if members[0].GetInactiveAt() != 0 || members[1].GetInactiveAt() != 0 {
		t.Fatalf("active members inactive_at should be 0: %v", members)
	}

	store.now = func() time.Time { return t2 }
	if _, err := store.SetTagMemberStatus(ctx, "s1", "manual", []string{"A"}, metadata.TagMemberInactive); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return t3 }
	if _, err := store.SetTagMemberStatus(ctx, "s1", "manual", []string{"B"}, metadata.TagMemberInactive); err != nil {
		t.Fatal(err)
	}

	var rangeInactive int
	if err := store.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM t_subject_tags WHERE c_space_id = 's1' AND c_tag_id = 'manual' AND c_inactive_at BETWEEN ? AND ?`,
		t2.Add(-time.Second).UnixMilli(), t2.Add(time.Second).UnixMilli(),
	).Scan(&rangeInactive); err != nil {
		t.Fatal(err)
	}
	if rangeInactive != 1 {
		t.Fatalf("c_inactive_at range count = %d, want 1", rangeInactive)
	}

	if _, err := store.ApplyTagSnapshot(ctx, "s1", "manual", []*pb.TagSnapshotItem{{SubjectId: "A"}}); err != nil {
		t.Fatal(err)
	}
	members, _, err = store.ListTagMembers(ctx, metadata.TagMemberQuery{SpaceID: "s1", TagID: "manual"})
	if err != nil || len(members) != 2 {
		t.Fatalf("after reactivate members = %v, %v", members, err)
	}
	if members[0].GetInactiveAt() != 0 || members[1].GetInactiveAt() != t3.UnixMilli() {
		t.Fatalf("unexpected inactive_at: A=%d (want 0), B=%d (want %d)", members[0].GetInactiveAt(), members[1].GetInactiveAt(), t3.UnixMilli())
	}
}

func TestSetTimestampField(t *testing.T) {
	want := time.Date(2026, time.November, 24, 8, 30, 15, 0, time.UTC).UnixMilli()

	dataset := &pb.Dataset{}
	if err := setTimestampField(dataset, "created_at", want); err != nil || dataset.GetCreatedAt() != want {
		t.Fatalf("int64 字段回填 = %d, %v", dataset.GetCreatedAt(), err)
	}
	// 0 值不回填。
	dataset.CreatedAt = 7
	if err := setTimestampField(dataset, "created_at", 0); err != nil || dataset.GetCreatedAt() != 7 {
		t.Fatalf("0 值回填 = %d, %v", dataset.GetCreatedAt(), err)
	}
	// 非 int64 字段或不存在的字段都报错，不静默跳过。
	for name, call := range map[string]func() error{
		"string 字段": func() error { return setTimestampField(dataset, "name", want) },
		"uint32 字段": func() error { return setTimestampField(dataset, "maintenance_priority", want) },
		"不存在的字段":    func() error { return setTimestampField(dataset, "missing_at", want) },
	} {
		if err := call(); err == nil {
			t.Fatalf("%s 应报错，得到 %v", name, err)
		}
	}
}
