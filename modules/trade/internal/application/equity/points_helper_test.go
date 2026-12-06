package equity

import (
	"context"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// allLogicalEquityPoints 取 logical-1 的全部权益点（按桶时间升序）。
func allLogicalEquityPoints(tradeStore *store.Store) ([]store.EquityPointRecord, error) {
	return tradeStore.ListLogicalAccountEquityPoints(context.Background(), "space-1", "logical-1", 0, 0)
}
