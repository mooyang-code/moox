package risk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// ErrReleaseRejected 表示解除请求与当前的触发记录对不上，或者现在不能解除。
var ErrReleaseRejected = errors.New("解除失败")

// Release 按记录 ID 人工解除一个组合的触发记录：ID 必须全部属于这个组合且未解除，否则整体拒绝。策略组合解除后
// 不会恢复自动执行（恢复走“恢复自动执行”）。解除限制开仓记录时清仓还在进行就拒绝。
func (s *Service) Release(ctx context.Context, spaceID, logicalAccountID string, eventIDs []string, note string) error {
	if s == nil || s.Store == nil {
		return errors.New("亏损风控服务未配置")
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return fmt.Errorf("%w: 解除说明不能为空", store.ErrInvalidRecord)
	}
	var ids []string
	for _, id := range eventIDs {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: 没有指定要解除的记录", store.ErrInvalidRecord)
	}
	now := s.now().UnixMilli()
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetLogicalAccount(spaceID, logicalAccountID); err != nil {
			return err
		}
		active, err := tx.ListRiskEvents(store.RiskEventQuery{SpaceID: spaceID, LogicalAccountID: logicalAccountID, ActiveOnly: true})
		if err != nil {
			return err
		}
		restricting := false
		for _, id := range ids {
			index := slices.IndexFunc(active, func(event store.RiskEventRecord) bool { return event.EventID == id })
			if index < 0 {
				return fmt.Errorf("%w：记录不存在、已经解除或不属于这个组合，请刷新后重试", ErrReleaseRejected)
			}
			restricting = restricting || active[index].Restricting()
		}
		if restricting {
			running, err := flattenRunning(tx, spaceID, logicalAccountID)
			if err != nil {
				return err
			}
			if running {
				return fmt.Errorf("%w：清仓还在进行中，等它结束后再解除限制", ErrReleaseRejected)
			}
		}
		_, err = tx.ReleaseRiskEvents(spaceID, logicalAccountID, ids, store.RiskReleaseUser, note, now)
		return err
	})
}

// flattenRunning 报告组合是否有清仓类动作（整组清仓、减仓、下架清仓）在进行。
func flattenRunning(tx *store.Tx, spaceID, logicalAccountID string) (bool, error) {
	for _, actionType := range []string{store.ActionFlatten, store.ActionReduce, store.ActionDelistFlatten} {
		actions, err := tx.RunningOperatorActionsOfType(spaceID, logicalAccountID, actionType)
		if err != nil {
			return false, err
		}
		if len(actions) > 0 {
			return true, nil
		}
	}
	return false, nil
}
