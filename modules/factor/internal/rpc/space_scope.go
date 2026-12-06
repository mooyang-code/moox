package rpc

import (
	"context"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/packages/spacecontext"
)

// checkTaskSpace 防误操作：请求头声明了空间（X-Space-Id）时，计算任务必须属于这个空间，否则按参数错误拒绝。
// 任务按全局 task_id 定位，页面停在一个空间时不会读到、停用、删除或补算另一个空间的任务；没有空间头的内部调用不受限。
func (s *Service) checkTaskSpace(ctx context.Context, taskID string) error {
	space, scoped, err := spacecontext.CallerSpace(ctx)
	if err != nil {
		return err
	}
	if !scoped {
		return nil
	}
	set, err := s.catalog.GetTaskMeta(ctx, taskID)
	if err != nil {
		return err
	}
	if set.SpaceID != space {
		return domain.Invalidf("factor task %q does not belong to space %q", taskID, space)
	}
	return nil
}

// checkJobSpace 同样是防误操作：通过 补算作业 → 计算任务 → 空间 核对归属。
func (s *Service) checkJobSpace(ctx context.Context, jobID string) error {
	if _, scoped, err := spacecontext.CallerSpace(ctx); err != nil || !scoped {
		return err
	}
	job, err := s.recalc.Get(ctx, jobID)
	if err != nil {
		return err
	}
	return s.checkTaskSpace(ctx, job.TaskID)
}
