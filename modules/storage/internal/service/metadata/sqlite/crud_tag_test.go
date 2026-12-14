package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/storage/internal/retinfo"
	"github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

func testAutoTag(id string) *pb.Tag {
	return &pb.Tag{SpaceId: "space", TagId: id, TagName: id, Mode: metadata.TagModeAuto}
}

func TestUpsertTagDefaultsAndValidation(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)

	got, err := store.UpsertTag(ctx, testAutoTag("binance_spot"))
	if err != nil {
		t.Fatal(err)
	}
	if got.GetBuiltin() || len(got.GetAttributes()) != 0 {
		t.Fatalf("defaults not applied: %v", got)
	}

	cases := map[string]*pb.Tag{
		"bad id":        {SpaceId: "space", TagId: "Bad-ID", TagName: "x", Mode: metadata.TagModeManual},
		"bad mode":      {SpaceId: "space", TagId: "x1", TagName: "x1", Mode: "sync"},
		"missing name":  {SpaceId: "space", TagId: "x2", Mode: metadata.TagModeAuto},
		"missing space": {TagId: "x3", TagName: "x3", Mode: metadata.TagModeManual},
	}
	for name, item := range cases {
		if _, err := store.UpsertTag(ctx, item); !errors.Is(err, metadata.ErrTagInvalid) {
			t.Errorf("%s: err = %v, want ErrTagInvalid", name, err)
		}
	}
}

func TestCreateTagRejectsExistingTagWithoutReplacingIt(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	original := testAutoTag("unique_tag")
	original.TagName = "Original"
	if _, err := store.UpsertTag(ctx, original); err != nil {
		t.Fatal(err)
	}
	duplicate := testAutoTag("unique_tag")
	duplicate.TagName = "Replacement"
	duplicate.Builtin = true
	if _, err := store.CreateTag(ctx, duplicate); err == nil {
		t.Fatal("expected duplicate tag error")
	}
	got, err := store.GetTag(ctx, "space", "unique_tag")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetTagName() != "Original" || got.GetBuiltin() {
		t.Fatalf("existing tag was changed: %+v", got)
	}
}

func TestCreateTagReportsDuplicateNameSeparatelyFromDuplicateID(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	first := testAutoTag("first_tag")
	first.TagName = "Shared name"
	if _, err := store.CreateTag(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := testAutoTag("second_tag")
	second.TagName = "Shared name"
	if _, err := store.CreateTag(ctx, second); err == nil || !strings.Contains(err.Error(), "tag name") {
		t.Fatalf("err = %v, want duplicate tag name", err)
	}
}

// UpsertTag 新建或修改时名称撞上同空间的其他标签，返回 CONFLICT 而不是内部错误。
func TestUpsertTagDuplicateNameIsConflict(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	for _, id := range []string{"first_tag", "second_tag"} {
		if _, err := store.UpsertTag(ctx, testAutoTag(id)); err != nil {
			t.Fatal(err)
		}
	}
	renamed := testAutoTag("second_tag")
	renamed.TagName = "first_tag"
	if _, err := store.UpsertTag(ctx, renamed); retinfo.Code(err) != pb.ErrorCode_CONFLICT || !strings.Contains(err.Error(), "标签名称") {
		t.Fatalf("改名撞上其他标签 = %v（%v），想要 CONFLICT", retinfo.Code(err), err)
	}
	created := testAutoTag("third_tag")
	created.TagName = "first_tag"
	if _, err := store.UpsertTag(ctx, created); retinfo.Code(err) != pb.ErrorCode_CONFLICT {
		t.Fatalf("新建重名标签 = %v（%v），想要 CONFLICT", retinfo.Code(err), err)
	}
}

func TestUpsertTagKeepsBuiltinFlag(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	item := testAutoTag("binance_spot")
	item.Builtin = true
	if _, err := store.UpsertTag(ctx, item); err != nil {
		t.Fatal(err)
	}
	item = testAutoTag("binance_spot")
	item.TagName = "现货"
	got, err := store.UpsertTag(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetBuiltin() || got.GetTagName() != "现货" {
		t.Fatalf("builtin flag must survive edits: %v", got)
	}
}

func TestDeleteTagProtection(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)

	builtin := testAutoTag("builtin_tag")
	builtin.Builtin = true
	if _, err := store.UpsertTag(ctx, builtin); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTag(ctx, "space", "builtin_tag"); !errors.Is(err, metadata.ErrTagBuiltin) {
		t.Fatalf("err = %v, want ErrTagBuiltin", err)
	}

	if _, err := store.UpsertTag(ctx, testAutoTag("used_tag")); err != nil {
		t.Fatal(err)
	}
	dataset := createTestDataset(t, ctx, store, "dataset_used")
	dataset.SubjectTags = []string{"used_tag"}
	if _, err := store.UpdateDataset(ctx, dataset); err != nil {
		t.Fatal(err)
	}
	err := store.DeleteTag(ctx, "space", "used_tag")
	var refErr *metadata.TagReferencedError
	if !errors.As(err, &refErr) || len(refErr.References) != 1 || refErr.References[0].GetDatasetId() != "dataset_used" {
		t.Fatalf("err = %v, want TagReferencedError(dataset_used)", err)
	}

	if _, err := store.UpsertTag(ctx, testAutoTag("free_tag")); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTag(ctx, "space", "free_tag"); err != nil {
		t.Fatal(err)
	}
}

// 标签的业务含义只在 attributes 里：Storage 原样保存、可以改，不做取值校验。
func TestTagAttributesRoundTripAndAreMutable(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	item := testAutoTag("binance_spot")
	item.Attributes = map[string]string{"market_type": "spot", "sync.cron": "13 * * * *"}
	if _, err := store.CreateTag(ctx, item); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetTag(ctx, "space", "binance_spot")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetAttributes()["market_type"] != "spot" || got.GetAttributes()["sync.cron"] != "13 * * * *" {
		t.Fatalf("attributes = %v", got.GetAttributes())
	}
	item = testAutoTag("binance_spot")
	item.Attributes = map[string]string{"market_type": "swap"}
	got, err = store.UpsertTag(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetAttributes()["market_type"] != "swap" || len(got.GetAttributes()) != 1 {
		t.Fatalf("改属性应整体替换：%v", got.GetAttributes())
	}
}

func TestListTagsReportsHasMore(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	for _, id := range []string{"tag_a", "tag_b", "tag_c"} {
		if _, err := store.UpsertTag(ctx, testAutoTag(id)); err != nil {
			t.Fatal(err)
		}
	}
	items, page, err := store.ListTags(ctx, "", &pb.Page{Page: 1, Size: 2})
	if err != nil || len(items) != 2 || !page.GetHasMore() {
		t.Fatalf("first page: items=%d page=%v err=%v", len(items), page, err)
	}
	items, page, err = store.ListTags(ctx, "", &pb.Page{Page: 2, Size: 2})
	if err != nil || len(items) != 1 || page.GetHasMore() {
		t.Fatalf("last page: items=%d page=%v err=%v", len(items), page, err)
	}
}

// 不同空间允许创建相同的 tag_id 与 tag_name，同一空间内重复 tag_id 仍被拒绝。
func TestSameTagIDAllowedAcrossSpaces(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	for _, space := range []*pb.Space{
		{SpaceId: "space_a", Name: "空间A"},
		{SpaceId: "space_b", Name: "空间B"},
	} {
		if _, err := store.CreateSpace(ctx, space); err != nil {
			t.Fatal(err)
		}
	}
	tagA, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "space_a", TagId: "watchlist", TagName: "自选", Mode: metadata.TagModeManual})
	if err != nil {
		t.Fatalf("space_a create tag: %v", err)
	}
	tagB, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "space_b", TagId: "watchlist", TagName: "自选", Mode: metadata.TagModeAuto})
	if err != nil {
		t.Fatalf("space_b create same tag_id: %v", err)
	}
	if tagA.GetMode() != metadata.TagModeManual || tagB.GetMode() != metadata.TagModeAuto {
		t.Fatalf("tags interfered across spaces: a=%+v b=%+v", tagA, tagB)
	}
	if _, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "space_a", TagId: "watchlist", TagName: "重复", Mode: metadata.TagModeManual}); err == nil {
		t.Fatal("same space duplicate tag_id unexpectedly succeeded")
	}
}
