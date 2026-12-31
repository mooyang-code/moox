package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/retinfo"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

func TestCreateSpaceDoesNotOverwriteExistingSpace(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	wantTime := time.Date(2026, time.September, 7, 1, 2, 3, 456000000, time.UTC)
	store.now = func() time.Time { return wantTime }
	created, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Original", Description: "desc-a"})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetCreatedAt() != wantTime.UnixMilli() || created.GetUpdatedAt() != wantTime.UnixMilli() {
		t.Fatalf("CreateSpace timestamps = %d/%d", created.GetCreatedAt(), created.GetUpdatedAt())
	}
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Replacement", Description: "desc-b"}); err == nil {
		t.Fatal("duplicate CreateSpace unexpectedly succeeded")
	}
	space, err := store.GetSpace(ctx, "space")
	if err != nil {
		t.Fatal(err)
	}
	if space.GetName() != "Original" || space.GetDescription() != "desc-a" {
		t.Fatalf("existing Space was overwritten: %+v", space)
	}
	if space.GetCreatedAt() != wantTime.UnixMilli() || space.GetUpdatedAt() != wantTime.UnixMilli() {
		t.Fatalf("persisted timestamps = %d/%d", space.GetCreatedAt(), space.GetUpdatedAt())
	}
}

// 重复 space_id、新建重名、改名撞上其他空间都返回 CONFLICT，重名与 ID 已存在分开说明。
func TestSpaceUniqueViolationsAreConflicts(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	for _, item := range []*pb.Space{{SpaceId: "crypto", Name: "加密货币"}, {SpaceId: "stockcn", Name: "A股"}} {
		if _, err := store.CreateSpace(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	_, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "另一个名字"})
	if retinfo.Code(err) != pb.ErrorCode_CONFLICT || !strings.Contains(err.Error(), "空间 crypto 已存在") {
		t.Fatalf("重复 space_id = %v（%v），想要 CONFLICT 且说明 ID 已存在", retinfo.Code(err), err)
	}
	_, err = store.CreateSpace(ctx, &pb.Space{SpaceId: "stockhk", Name: "A股"})
	if retinfo.Code(err) != pb.ErrorCode_CONFLICT || !strings.Contains(err.Error(), "空间名称") {
		t.Fatalf("新建重名 = %v（%v），想要 CONFLICT 且说明重名", retinfo.Code(err), err)
	}
	_, err = store.UpdateSpace(ctx, &pb.Space{SpaceId: "stockcn", Name: "加密货币"})
	if retinfo.Code(err) != pb.ErrorCode_CONFLICT || !strings.Contains(err.Error(), "空间名称") {
		t.Fatalf("改名撞上其他空间 = %v（%v），想要 CONFLICT", retinfo.Code(err), err)
	}
	got, err := store.GetSpace(ctx, "stockcn")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetName() != "A股" {
		t.Fatalf("改名失败后名称 = %q，应保持 A股", got.GetName())
	}
}

// Collector 只采启用中的空间，靠 ListSpaces 的状态过滤；市场与时区随空间存取。
func TestListSpacesFiltersByStatusAndKeepsMarketTimezone(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	for _, item := range []*pb.Space{
		{SpaceId: "crypto", Name: "加密货币", Market: "crypto", Timezone: "UTC", Status: "active"},
		{SpaceId: "stockcn", Name: "A股", Market: "cn_a_share", Timezone: "Asia/Shanghai", Status: "disabled"},
	} {
		if _, err := store.CreateSpace(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	active, page, err := store.ListSpaces(ctx, "active", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].GetSpaceId() != "crypto" || page.GetTotal() != 1 {
		t.Fatalf("active spaces = %+v total=%d", active, page.GetTotal())
	}
	all, _, err := store.ListSpaces(ctx, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[1].GetMarket() != "cn_a_share" || all[1].GetTimezone() != "Asia/Shanghai" {
		t.Fatalf("all spaces = %+v", all)
	}
}

func TestDeleteSpaceCascadesRichMetadataGraph(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	_, err := store.db.ExecContext(ctx, `
		INSERT INTO t_spaces(c_space_id,c_name) VALUES ('target','Target'),('keep','Keep');
		INSERT INTO t_data_sources(c_space_id,c_data_source_id,c_name) VALUES ('target','source','Source');
		INSERT INTO t_subjects(c_space_id,c_subject_id,c_name) VALUES ('target','subject','Subject'),('keep','subject','Subject');
		INSERT INTO t_tags(c_space_id,c_tag_id,c_tag_name,c_mode) VALUES ('target','tag','Tag','manual');
		INSERT INTO t_subject_tags(c_space_id,c_tag_id,c_subject_id) VALUES ('target','tag','subject');
		INSERT INTO t_datasets(c_space_id,c_dataset_id,c_data_source_id,c_name,c_data_kind,c_freq)
			VALUES ('target','dataset','source','Dataset','time_series','1m');
		UPDATE t_datasets SET c_subject_tags_json = '["tag"]' WHERE c_space_id = 'target' AND c_dataset_id = 'dataset';
		INSERT INTO t_dataset_columns(c_space_id,c_dataset_id,c_column_name) VALUES ('target','dataset','value');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if rev, err := store.SubjectsRevision(ctx, "target"); err != nil || rev == 0 {
		t.Fatalf("target revision before delete = %d, err = %v", rev, err)
	}
	keepRevBefore, err := store.SubjectsRevision(ctx, "keep")
	if err != nil || keepRevBefore == 0 {
		t.Fatalf("keep revision before delete = %d, err = %v", keepRevBefore, err)
	}
	if err := store.DeleteSpace(ctx, "target"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{
		"t_spaces", "t_data_sources", "t_subjects", "t_tags", "t_subject_tags",
		"t_subject_tag_history", "t_datasets", "t_dataset_columns", "t_space_revisions",
	} {
		var count int
		if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE c_space_id = 'target'").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s retained %d target rows", table, count)
		}
	}
	var keep int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t_spaces WHERE c_space_id = 'keep'`).Scan(&keep); err != nil {
		t.Fatal(err)
	}
	if keep != 1 {
		t.Fatalf("unrelated space count = %d", keep)
	}
	if keepRevAfter, err := store.SubjectsRevision(ctx, "keep"); err != nil || keepRevAfter != keepRevBefore {
		t.Fatalf("keep revision changed after deleting target: %d -> %d (err=%v)", keepRevBefore, keepRevAfter, err)
	}
}

func TestUpdateSpaceRejectsMissingSpaceWithoutCreatingIt(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)

	if _, err := store.UpdateSpace(ctx, &pb.Space{SpaceId: "missing", Name: "Missing"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpdateSpace missing err = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.GetSpace(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing space was unexpectedly created: err=%v", err)
	}

	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto", Description: "desc-a"}); err != nil {
		t.Fatal(err)
	}
	updated, err := store.UpdateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto V2", Description: "desc-b", Status: "disabled"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetName() != "Crypto V2" || updated.GetDescription() != "desc-b" || updated.GetStatus() != "disabled" {
		t.Fatalf("updated space = %+v", updated)
	}
}
