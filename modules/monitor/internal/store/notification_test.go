package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/monitor/schema"
	"gorm.io/gorm"
)

func openNotificationTestDB(t *testing.T) *Store {
	t.Helper()
	mgr, err := Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ApplySchema(schema.SQL()); err != nil {
		_ = mgr.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func TestNotificationChannelsAddListDelete(t *testing.T) {
	repos := openNotificationTestDB(t).Repositories()
	ctx := t.Context()
	first, err := repos.Notifications.Add(ctx, "wecom", "https://example.com/first", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Purpose != "all" {
		t.Fatalf("empty purpose must default to all, got %q", first.Purpose)
	}
	second, err := repos.Notifications.Add(ctx, "feishu", " https://example.com/second ", "", "digest")
	if err != nil {
		t.Fatal(err)
	}
	if second.Purpose != "digest" {
		t.Fatalf("expected digest purpose, got %q", second.Purpose)
	}
	third, err := repos.Notifications.Add(ctx, "webhook", "https://example.com/third", "", "alert")
	if err != nil {
		t.Fatal(err)
	}
	if first.ChannelID == "" || first.ChannelID == second.ChannelID {
		t.Fatalf("channels need distinct ids: %q %q", first.ChannelID, second.ChannelID)
	}
	if _, err := repos.Notifications.Add(ctx, "feishu", "https://example.com/first", "", "all"); !errors.Is(err, ErrNotificationChannelExists) {
		t.Fatalf("duplicate URL accepted: %v", err)
	}
	if _, err := repos.Notifications.Add(ctx, "sms", "https://example.com/fourth", "", "all"); err == nil {
		t.Fatal("unknown channel type accepted")
	}
	if _, err := repos.Notifications.Add(ctx, "wecom", "https://example.com/fourth", "", "unknown"); err == nil {
		t.Fatal("unknown purpose accepted")
	}

	// 按用途精确分流：ListForAlert 只含 all/alert，ListForDigest 只含 all/digest。
	alertOnly, err := repos.Notifications.ListForAlert(ctx)
	if err != nil || len(alertOnly) != 2 || alertOnly[0].ChannelID != first.ChannelID || alertOnly[1].ChannelID != third.ChannelID {
		t.Fatalf("alert channels = %+v err=%v", alertOnly, err)
	}
	digestOnly, err := repos.Notifications.ListForDigest(ctx)
	if err != nil || len(digestOnly) != 2 || digestOnly[0].ChannelID != first.ChannelID || digestOnly[1].ChannelID != second.ChannelID {
		t.Fatalf("digest channels = %+v err=%v", digestOnly, err)
	}

	// UpdatePurpose 修改用途并拒绝非法值。
	updated, err := repos.Notifications.UpdatePurpose(ctx, second.ChannelID, "alert")
	if err != nil || updated.Purpose != "alert" {
		t.Fatalf("update purpose failed: %+v err=%v", updated, err)
	}
	if _, err := repos.Notifications.UpdatePurpose(ctx, second.ChannelID, ""); err == nil {
		t.Fatal("empty purpose update must fail")
	}
	if _, err := repos.Notifications.UpdatePurpose(ctx, "missing", "digest"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing channel update = %v", err)
	}

	channels, err := repos.Notifications.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 3 || channels[0].ChannelID != first.ChannelID || channels[1].WebhookURL != "https://example.com/second" {
		t.Fatalf("channels = %+v", channels)
	}
	if err := repos.Notifications.Delete(ctx, first.ChannelID); err != nil {
		t.Fatal(err)
	}
	if err := repos.Notifications.Delete(ctx, first.ChannelID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("deleting a missing channel = %v", err)
	}
	channels, err = repos.Notifications.List(ctx)
	if err != nil || len(channels) != 2 || channels[0].ChannelID != second.ChannelID {
		t.Fatalf("channels after delete = %+v err=%v", channels, err)
	}
}

func TestNotificationChannelsImportIsIdempotentByWebhookURL(t *testing.T) {
	repos := openNotificationTestDB(t).Repositories()
	ctx := t.Context()

	created, updated, err := repos.Notifications.Import(ctx, nil)
	if err != nil || created != 0 || updated != 0 {
		t.Fatalf("空列表导入应无操作: created=%d updated=%d err=%v", created, updated, err)
	}

	first, err := repos.Notifications.Add(ctx, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/a", "old-secret", "alert")
	if err != nil {
		t.Fatal(err)
	}

	created, updated, err = repos.Notifications.Import(ctx, []NotificationChannelInput{
		{ChannelType: "feishu", WebhookURL: " https://open.feishu.cn/open-apis/bot/v2/hook/a ", Secret: "new-secret", Purpose: "digest"},
		{ChannelType: "webhook", WebhookURL: "https://alerts.example.com/hook", Secret: "s1", Purpose: "alert"},
	})
	if err != nil || created != 1 || updated != 1 {
		t.Fatalf("首次导入结果不对: created=%d updated=%d err=%v", created, updated, err)
	}

	channels, err := repos.Notifications.List(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatalf("channels = %+v err=%v", channels, err)
	}
	if channels[0].ChannelID != first.ChannelID || channels[0].Secret != "new-secret" || channels[0].Purpose != "digest" {
		t.Fatalf("覆盖已有渠道时应保留 channel_id 并更新密钥与用途: %+v", channels[0])
	}
	if channels[1].ChannelType != "webhook" || channels[1].Secret != "s1" || channels[1].Purpose != "alert" {
		t.Fatalf("新建渠道内容不对: %+v", channels[1])
	}

	// 再次导入并把密钥清空、用途留空（默认 all）：应幂等覆盖。
	created, updated, err = repos.Notifications.Import(ctx, []NotificationChannelInput{
		{ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/a", Secret: "", Purpose: "digest"},
		{ChannelType: "webhook", WebhookURL: "https://alerts.example.com/hook", Secret: "", Purpose: ""},
	})
	if err != nil || created != 0 || updated != 2 {
		t.Fatalf("重复导入应全部记为更新: created=%d updated=%d err=%v", created, updated, err)
	}
	channels, err = repos.Notifications.List(ctx)
	if err != nil || channels[0].Secret != "" || channels[0].Purpose != "digest" || channels[1].Secret != "" || channels[1].Purpose != "all" {
		t.Fatalf("清空密钥或更新用途未生效: %+v err=%v", channels, err)
	}

	// 批次中存在非法项、非法用途或重复 URL 时整体拒绝，不改库。
	if _, _, err := repos.Notifications.Import(ctx, []NotificationChannelInput{
		{ChannelType: "webhook", WebhookURL: "https://alerts.example.com/new", Purpose: "invalid"},
	}); err == nil {
		t.Fatal("非法用途的导入批次应被拒绝")
	}
	if _, _, err := repos.Notifications.Import(ctx, []NotificationChannelInput{
		{ChannelType: "webhook", WebhookURL: "https://alerts.example.com/new"},
		{ChannelType: "webhook", WebhookURL: "https://alerts.example.com/new"},
	}); err == nil {
		t.Fatal("重复 URL 的导入批次应被拒绝")
	}
	channels, err = repos.Notifications.List(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatalf("失败批次不应写入任何记录: %+v err=%v", channels, err)
	}
}
