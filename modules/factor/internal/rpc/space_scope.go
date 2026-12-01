package rpc

import (
	"context"
	"strings"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"

	"trpc.group/trpc-go/trpc-go/codec"
)

const spaceIDMetadata = "X-Space-Id"

// callerSpace 返回调用方（经 Console/网关携带）声明的空间。没有空间元数据的调用（内部服务、因子引擎）不受空间限制；
// 多个不同的空间值视为非法，按拒绝处理。
func callerSpace(ctx context.Context) (space string, scoped bool, err error) {
	for key, value := range codec.Message(ctx).ServerMetaData() {
		if !strings.EqualFold(key, spaceIDMetadata) {
			continue
		}
		candidate := strings.TrimSpace(string(value))
		if scoped && candidate != space {
			return "", true, domain.Invalidf("conflicting space ids in request metadata")
		}
		space, scoped = candidate, true
	}
	if scoped && space == "" {
		return "", true, domain.Invalidf("space id in request metadata is empty")
	}
	return space, scoped, nil
}

// checkTaskSpace 要求计算任务属于调用方声明的空间：Console 只校验了请求头里空间的权限，FactorMgr 的任务按全局 task_id 定位，
// 不校验归属会让一个空间的管理员读取、停用或删除其他空间的任务。
func (s *Service) checkTaskSpace(ctx context.Context, taskID string) error {
	space, scoped, err := callerSpace(ctx)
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

// checkJobSpace 通过 补算作业 → 计算任务 → 空间 校验归属。
func (s *Service) checkJobSpace(ctx context.Context, jobID string) error {
	if _, scoped, err := callerSpace(ctx); err != nil || !scoped {
		return err
	}
	job, err := s.recalc.Get(ctx, jobID)
	if err != nil {
		return err
	}
	return s.checkTaskSpace(ctx, job.TaskID)
}

// scopedUsages 是裁剪到调用方空间的引用，以及被裁掉的其他空间引用的计数。
type scopedUsages struct {
	Usages []domain.FactorUsage
	// OtherCount、OtherEnabled 是其他空间引用这个因子的成员数和其中启用着的成员数：管理台据此挡住删除和编辑。
	OtherCount, OtherEnabled uint32
}

// scopeUsages 把因子的引用关系裁剪到调用方空间：其他空间的任务 ID 与启停状态不对外暴露，只给数量。
// 因子定义本身是全局的，写入侧的“是否被引用”校验仍由 catalog 基于全量引用执行。
// taskSpaces 可选，用于在单次 ListFactors 请求内缓存 task_id -> space_id，避免重复查库。
func (s *Service) scopeUsages(ctx context.Context, usages []domain.FactorUsage, taskSpaces map[string]string) (scopedUsages, error) {
	space, scoped, err := callerSpace(ctx)
	if err != nil {
		return scopedUsages{}, err
	}
	if !scoped {
		return scopedUsages{Usages: usages}, nil
	}
	out := scopedUsages{Usages: make([]domain.FactorUsage, 0, len(usages))}
	for _, usage := range usages {
		taskSpace, cached := taskSpaces[usage.TaskID]
		if !cached {
			set, err := s.catalog.GetTaskMeta(ctx, usage.TaskID)
			if err != nil {
				return scopedUsages{}, err
			}
			taskSpace = set.SpaceID
			if taskSpaces != nil {
				taskSpaces[usage.TaskID] = taskSpace
			}
		}
		switch {
		case taskSpace == space:
			out.Usages = append(out.Usages, usage)
		case usage.Status == domain.MemberStatusEnabled:
			out.OtherCount++
			out.OtherEnabled++
		default:
			out.OtherCount++
		}
	}
	return out, nil
}
