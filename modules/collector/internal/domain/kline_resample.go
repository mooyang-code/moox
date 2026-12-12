package domain

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
)

// MaxResampleBackfillBuckets 是单个历史合成作业最多覆盖的目标桶数。
const MaxResampleBackfillBuckets = 10080

// CanonicalJSON persists the normalized public collect-params contract.
func (p *CollectParams) CanonicalJSON() (string, error) {
	if p == nil {
		return "", fmt.Errorf("collect params are required")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal collect params: %w", err)
	}
	return string(raw), nil
}

// ResampleFrequencyDuration returns the base bar length of a frequency that can be
// resampled: a fixed whole-minute bar from 1m to 1d (with optional minute offset for intraday bars).
// Weeks and months are calendar-aligned, and epoch_utc buckets cannot represent them.
func ResampleFrequencyDuration(raw string) (time.Duration, error) {
	parsed, err := frequency.ParseBar(raw)
	if err != nil {
		return 0, err
	}
	period := parsed.Base.Duration()
	if period < time.Minute || period > 24*time.Hour {
		return 0, fmt.Errorf("frequency %q cannot be resampled; use 1m to 1d", raw)
	}
	return period, nil
}
