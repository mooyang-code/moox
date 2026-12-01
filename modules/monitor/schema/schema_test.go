package schema

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMonitorSchemaCreatesTablesAndIndexes(t *testing.T) {
	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer mgr.Close()
	if err := mgr.ApplySchema(SQL()); err != nil {
		t.Fatalf("apply schema: %v", err)
	}

	_, err = store.WithDatabase(mgr, func(db *gorm.DB) struct{} {
		for _, table := range []string{
			"t_monitor_checks",
			"t_monitor_notification_channels",
			"t_monitor_alert_events",
			"t_monitor_host_agents",
			"t_monitor_host_samples",
			"t_monitor_metric_services", "t_monitor_metric_series", "t_monitor_metric_ingest_messages",
			"t_monitor_subject_first_seen",
		} {
			if !db.Migrator().HasTable(table) {
				t.Fatalf("table %s does not exist", table)
			}
		}

		for _, index := range []string{
			"idx_t_monitor_checks_alert",
			"idx_t_monitor_alert_events_check",
			"uk_monitor_metric_services_key", "uk_monitor_metric_series_key", "uk_monitor_metric_ingest_message",
		} {
			var count int64
			if err := db.Raw(`SELECT COUNT(1) FROM sqlite_master WHERE type = 'index' AND name = ?`, index).Scan(&count).Error; err != nil {
				t.Fatalf("query index %s: %v", index, err)
			}
			if count != 1 {
				t.Fatalf("index %s count = %d", index, count)
			}
		}
		return struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMonitorSchemaMillisTimestampsAndRangeQueries(t *testing.T) {
	const minUnixMilli int64 = 1_000_000_000_000

	sqlText := SQL()
	require.NotContains(t, strings.ToUpper(sqlText), "DATETIME")
	require.NotContains(t, strings.ToUpper(sqlText), "CURRENT_TIMESTAMP")

	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	require.NoError(t, mgr.ApplySchema(sqlText))

	// 验证表默认值与 mtime 触发器都产出 Unix 毫秒整数，可空时间列保持 NULL。
	_, err = store.WithDatabase(mgr, func(db *gorm.DB) struct{} {
		require.NoError(t, db.Exec(`
			INSERT INTO t_monitor_notification_channels (c_channel_id, c_channel_type, c_webhook_url)
			VALUES ('ch-default', 'wecom', 'https://example.test/hook')
		`).Error)
		var ctime, mtime int64
		require.NoError(t, db.Raw(`SELECT c_ctime, c_mtime FROM t_monitor_notification_channels WHERE c_channel_id = 'ch-default'`).Row().Scan(&ctime, &mtime))
		require.GreaterOrEqual(t, ctime, minUnixMilli)
		require.GreaterOrEqual(t, mtime, minUnixMilli)

		require.NoError(t, db.Exec(`
			INSERT INTO t_monitor_checks (c_space_id, c_check_id, c_name, c_severity, c_status, c_checked_at)
			VALUES ('crypto', 'chk-null', '检查', 'critical', 'ok', 1700000000000)
		`).Error)
		var failedAt, triggeredAt, notifiedAt *int64
		var chkCtime, chkMtime int64
		require.NoError(t, db.Raw(`
			SELECT c_failed_at, c_triggered_at, c_notified_at, c_ctime, c_mtime
			FROM t_monitor_checks WHERE c_space_id = 'crypto' AND c_check_id = 'chk-null'
		`).Row().Scan(&failedAt, &triggeredAt, &notifiedAt, &chkCtime, &chkMtime))
		require.Nil(t, failedAt)
		require.Nil(t, triggeredAt)
		require.Nil(t, notifiedAt)
		require.GreaterOrEqual(t, chkCtime, minUnixMilli)
		require.GreaterOrEqual(t, chkMtime, minUnixMilli)

		// 验证 trg_t_monitor_checks_mtime 触发器将 c_mtime 更新为 Unix 毫秒整数。
		require.NoError(t, db.Exec(`UPDATE t_monitor_checks SET c_mtime = 1700000000000 WHERE c_space_id = 'crypto' AND c_check_id = 'chk-null'`).Error)
		require.NoError(t, db.Exec(`UPDATE t_monitor_checks SET c_reason = 'updated' WHERE c_space_id = 'crypto' AND c_check_id = 'chk-null'`).Error)
		var updatedMtime int64
		require.NoError(t, db.Raw(`SELECT c_mtime FROM t_monitor_checks WHERE c_space_id = 'crypto' AND c_check_id = 'chk-null'`).Scan(&updatedMtime).Error)
		require.GreaterOrEqual(t, updatedMtime, minUnixMilli)
		require.Greater(t, updatedMtime, int64(1700000000000))

		// 验证 trg_monitor_metric_services_mtime 与 trg_monitor_metric_series_mtime 触发器。
		require.NoError(t, db.Exec(`
			INSERT INTO t_monitor_metric_services (c_service_name, c_instance_id, c_boot_id, c_last_seen_at, c_mtime)
			VALUES ('collector', 'collector@h1', 'b1', 1700000000000, 1700000000000)
		`).Error)
		require.NoError(t, db.Exec(`UPDATE t_monitor_metric_services SET c_version = 'v2' WHERE c_service_name = 'collector'`).Error)
		var svcMtime int64
		require.NoError(t, db.Raw(`SELECT c_mtime FROM t_monitor_metric_services WHERE c_service_name = 'collector'`).Scan(&svcMtime).Error)
		require.Greater(t, svcMtime, int64(1700000000000))

		require.NoError(t, db.Exec(`
			INSERT INTO t_monitor_metric_series (c_series_id, c_service_name, c_instance_id, c_metric_name, c_metric_type, c_last_seen_at, c_value, c_observed_at, c_mtime)
			VALUES ('s1', 'collector', 'collector@h1', 'm1', 'gauge', 1700000000000, 1, 1700000000000, 1700000000000)
		`).Error)
		require.NoError(t, db.Exec(`UPDATE t_monitor_metric_series SET c_value = 2 WHERE c_series_id = 's1'`).Error)
		var seriesMtime int64
		require.NoError(t, db.Raw(`SELECT c_mtime FROM t_monitor_metric_series WHERE c_series_id = 's1'`).Scan(&seriesMtime).Error)
		require.Greater(t, seriesMtime, int64(1700000000000))
		return struct{}{}
	})
	require.NoError(t, err)

	// 验证 Repository 创建/更新产出的时间列为毫秒量级，并支持按时间范围查询。
	repos := mgr.Repositories()
	ch, err := repos.Notifications.Add(t.Context(), "feishu", "https://example.test/feishu", "", "all")
	require.NoError(t, err)
	require.GreaterOrEqual(t, ch.CreatedAt, minUnixMilli)
	require.GreaterOrEqual(t, ch.UpdatedAt, minUnixMilli)

	updatedCh, err := repos.Notifications.UpdatePurpose(t.Context(), ch.ChannelID, "digest")
	require.NoError(t, err)
	require.Equal(t, "digest", updatedCh.Purpose)
	require.GreaterOrEqual(t, updatedCh.UpdatedAt, minUnixMilli)

	_, updatedCount, err := repos.Notifications.Import(t.Context(), []store.NotificationChannelInput{{
		ChannelType: "feishu",
		WebhookURL:  "https://example.test/feishu",
		Secret:      "updated-secret",
	}})
	require.NoError(t, err)
	require.Equal(t, 1, updatedCount)
	channels, err := repos.Notifications.List(t.Context())
	require.NoError(t, err)
	for _, item := range channels {
		require.GreaterOrEqual(t, item.CreatedAt, minUnixMilli)
		require.GreaterOrEqual(t, item.UpdatedAt, minUnixMilli)
	}

	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	events := []domain.AlertEvent{
		{EventID: "ev-1", SpaceID: "crypto", CheckID: "chk-1", Title: "early", Severity: domain.SeverityWarning, EventType: domain.AlertEventTriggered, CreatedAt: base.Add(-10 * time.Minute).UnixMilli()},
		{EventID: "ev-2", SpaceID: "crypto", CheckID: "chk-1", Title: "in-range", Severity: domain.SeverityCritical, EventType: domain.AlertEventTriggered, CreatedAt: base.UnixMilli()},
		{EventID: "ev-3", SpaceID: "crypto", CheckID: "chk-1", Title: "later", Severity: domain.SeverityCritical, EventType: domain.AlertEventResolved, CreatedAt: base.Add(15 * time.Minute).UnixMilli()},
	}
	require.NoError(t, repos.Checks.SaveRound(t.Context(), nil, nil, events))
	sinceEvents, err := repos.Alerts.ListEventsSince(t.Context(), nil, base, 10)
	require.NoError(t, err)
	require.Len(t, sinceEvents, 2)
	require.Equal(t, "ev-2", sinceEvents[0].EventID)
	require.Equal(t, "ev-3", sinceEvents[1].EventID)
	require.GreaterOrEqual(t, sinceEvents[0].CreatedAt, minUnixMilli)

	logs := []domain.LogRecord{
		{RecordKey: "inst|b1|1", HostID: "h1", Component: "collector", InstanceID: "inst", Level: "error", Message: "m1", LoggedAt: base.Add(-time.Hour).UnixMilli()},
		{RecordKey: "inst|b1|2", HostID: "h1", Component: "collector", InstanceID: "inst", Level: "error", Message: "m2", LoggedAt: base.Add(5 * time.Minute).UnixMilli()},
		{RecordKey: "inst|b1|3", HostID: "h1", Component: "collector", InstanceID: "inst", Level: "error", Message: "m3", LoggedAt: base.Add(2 * time.Hour).UnixMilli()},
	}
	_, err = repos.Logs.InsertBatch(t.Context(), logs)
	require.NoError(t, err)
	gotLogs, err := repos.Logs.Query(t.Context(), store.LogRecordFilter{
		Start: base,
		End:   base.Add(30 * time.Minute),
		Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, gotLogs, 1)
	require.Equal(t, "inst|b1|2", gotLogs[0].RecordKey)
	require.GreaterOrEqual(t, gotLogs[0].LoggedAt, minUnixMilli)
	require.GreaterOrEqual(t, gotLogs[0].CreatedAt, minUnixMilli)
}
