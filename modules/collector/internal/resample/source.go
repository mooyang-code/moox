package resample

import (
	"context"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
)

// subjectSource 读取源数据集的元数据与标的清单。
type subjectSource interface {
	GetDataset(context.Context, string, string) (storagesource.DatasetInfo, error)
	ResolveSubjects(context.Context, string, []string) ([]domain.Subject, error)
}

func resolveSubjectIDs(ctx context.Context, source subjectSource, spaceID string, tagIDs []string) ([]string, error) {
	if len(tagIDs) == 0 {
		return nil, nil
	}
	subjects, err := source.ResolveSubjects(ctx, spaceID, tagIDs)
	if err != nil {
		return nil, fmt.Errorf("list resample source subjects: %w", err)
	}
	ids := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		if id := strings.TrimSpace(subject.SubjectID); id != "" {
			ids = append(ids, id)
		}
	}
	return uniqueSorted(ids), nil
}
