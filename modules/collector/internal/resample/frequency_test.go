package resample

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFixedFrequencyReturnsCanonicalFrequencies(t *testing.T) {
	tests := []struct {
		raw  string
		want FixedFrequency
	}{
		{raw: "1m", want: FixedFrequency{Storage: "1m", Duration: time.Minute}},
		{raw: "15m", want: FixedFrequency{Storage: "15m", Duration: 15 * time.Minute}},
		{raw: "240m", want: FixedFrequency{Storage: "4h", Duration: 4 * time.Hour}},
		{raw: "4H", want: FixedFrequency{Storage: "4h", Duration: 4 * time.Hour}},
		{raw: "1d", want: FixedFrequency{Storage: "1d", Duration: 24 * time.Hour}},
		{raw: "1h@15m", want: FixedFrequency{Storage: "1h@15m", Duration: time.Hour, Offset: 15 * time.Minute}},
		{raw: "1H@15m", want: FixedFrequency{Storage: "1h@15m", Duration: time.Hour, Offset: 15 * time.Minute}},
		{raw: "1h@0m", want: FixedFrequency{Storage: "1h", Duration: time.Hour, Offset: 0}},
		{raw: "4h@120m", want: FixedFrequency{Storage: "4h@2h", Duration: 4 * time.Hour, Offset: 2 * time.Hour}},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := ParseFixedFrequency(tt.raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseFixedFrequencyRejectsNonFixedOrOutOfRangePeriods(t *testing.T) {
	for _, raw := range []string{"", "0m", "-1m", "1.5h", "30s", "7m", "1M", "1mo", "1w", "30d", "999999999999999999999m", "1h@60m", "1h@75m", "1d@16h", "1w@1h", "30s@10s"} {
		t.Run(raw, func(t *testing.T) {
			_, err := ParseFixedFrequency(raw)
			require.Error(t, err)
		})
	}
}

func TestValidateResamplePairRequiresALargerTarget(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		target  string
		ok      bool
		wantErr string
	}{
		{name: "one minute to four hours", source: "1m", target: "4h", ok: true},
		{name: "one minute to one day", source: "1m", target: "1d", ok: true},
		{name: "5m to 1h@15m", source: "5m", target: "1h@15m", ok: true},
		{name: "15m to 1h@15m", source: "15m", target: "1h@15m", ok: true},
		{name: "chained 1h@15m to 4h@15m", source: "1h@15m", target: "4h@15m", ok: true},
		{name: "chained 1h@15m to 4h@75m", source: "1h@15m", target: "4h@75m", ok: true},
		{name: "same period", source: "1h", target: "1h", wantErr: "必须大于"},
		{name: "target shorter", source: "4h", target: "1h", wantErr: "必须大于"},
		{name: "30m to 1h@15m rejected", source: "30m", target: "1h@15m", wantErr: "偏移 15 分不是源周期 30m 的整数倍"},
		{name: "1h to 4h@15m rejected", source: "1h", target: "4h@15m", wantErr: "偏移 15 分不是源周期 1h 的整数倍"},
		{name: "1h@15m to 4h rejected", source: "1h@15m", target: "4h", wantErr: "整数倍"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, err := ParseFixedFrequency(tt.source)
			require.NoError(t, err)
			target, err := ParseFixedFrequency(tt.target)
			require.NoError(t, err)
			err = ValidateResamplePair(source, target)
			if tt.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
