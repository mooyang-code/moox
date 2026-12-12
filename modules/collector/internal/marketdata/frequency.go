package marketdata

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
)

// ErrOffsetKlineDirectOnly 表示直采任务拒绝携带分钟偏移的频率。
var ErrOffsetKlineDirectOnly = errors.New("偏移 K 线只能由合成产出，请先建直采任务，再建合成任务")

// Frequency is a canonical bar length; exchange API codes stay inside the
// source adapters.
type Frequency = frequency.Frequency

const (
	FrequencyMinute = frequency.Minute1
	Frequency5Min   = frequency.Minute5
	Frequency15Min  = frequency.Minute15
	Frequency30Min  = frequency.Minute30
	FrequencyHour   = frequency.Hour1
	FrequencyDay    = frequency.Day1
	FrequencyWeek   = frequency.Week1
	FrequencyMonth  = frequency.Month1
)

// klineFrequencies are the bar lengths market K-line collection supports.
var klineFrequencies = map[Frequency]struct{}{
	FrequencyMinute: {}, Frequency5Min: {}, Frequency15Min: {}, Frequency30Min: {},
	FrequencyHour: {}, FrequencyDay: {}, FrequencyWeek: {}, FrequencyMonth: {},
}

// ParseFrequency returns the canonical K-line frequency for input, accepting
// the aliases packages/frequency knows (for example "1H" and "1M").
// Offset frequencies (containing "@") are rejected because direct collection only
// fetches exchange-aligned bars.
func ParseFrequency(input string) (Frequency, error) {
	if strings.Contains(input, "@") {
		return "", ErrOffsetKlineDirectOnly
	}
	parsed, err := frequency.Parse(input)
	if err != nil {
		return "", err
	}
	if _, ok := klineFrequencies[parsed]; !ok {
		return "", fmt.Errorf("unsupported K-line frequency %q", input)
	}
	return parsed, nil
}

// SupportsStream 判断该频率能否由 WS 推送按固定步长切周期（月线、周线等日历频率不行）。
func SupportsStream(f Frequency) bool {
	step := f.Duration()
	return step > 0 && step <= 24*time.Hour
}
