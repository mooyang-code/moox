package bootstrap

import (
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/stretchr/testify/require"
)

// 常驻巡检零配置执行交易日历到期检查，覆盖全部交易时段市场（A/港/美股），归属 mooxsys。
func TestMonitorInspectionRunsCalendarExpiry(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Close() })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	repositories := manager.Repositories()

	run, err := buildMonitorInspection(&checks.Applier{Checks: repositories.Checks})
	require.NoError(t, err)
	require.NoError(t, run(t.Context()))

	for _, marketID := range []string{"stockcn", "stockhk", "stockus"} {
		calRow, err := repositories.Checks.Get(t.Context(), events.SystemSpaceID, checks.CalendarExpiryCheckID(marketID))
		require.NoError(t, err, marketID)
		require.Equal(t, domain.CheckStatusOK, calRow.Status, marketID)
	}
}
