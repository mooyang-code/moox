package domain

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/stretchr/testify/require"
)

func TestParseFrequencySupportsCryptoPeriods(t *testing.T) {
	for value, want := range map[string]frequency.Bar{
		"1m":      {Base: frequency.Minute1},
		"5m":      {Base: frequency.Minute5},
		"15m":     {Base: frequency.Minute15},
		"30m":     {Base: frequency.Minute30},
		"1h":      {Base: frequency.Hour1},
		"4h":      {Base: frequency.Hour4},
		"1d":      {Base: frequency.Day1},
		"45m":     {Base: frequency.Frequency("45m")},
		"2h":      {Base: frequency.Frequency("2h")},
		"12h":     {Base: frequency.Frequency("12h")},
		"1h@15m":  {Base: frequency.Hour1, Offset: 15 * time.Minute},
		"4h@2h":   {Base: frequency.Hour4, Offset: 2 * time.Hour},
		"4h@90m":  {Base: frequency.Hour4, Offset: 90 * time.Minute},
		"15m@5m":  {Base: frequency.Minute15, Offset: 5 * time.Minute},
		"12h@30m": {Base: frequency.Frequency("12h"), Offset: 30 * time.Minute},
	} {
		got, err := ParseFrequency(value)
		require.NoError(t, err, value)
		require.Equal(t, want, got, value)
	}
}

func TestParseFrequencyRejectsUnsupportedPeriods(t *testing.T) {
	for _, value := range []string{
		"", "0m", "7m", "5h", "60m", "1H", "1M", "1w", "30s", "1s", " 1m ",
		"1h@0m", "1H@15m", "4h@120m", "1h@60m", "1h@75m", "1d@1h", "1d@16h", "1w@1h", "30s@10s", "1h@05m",
	} {
		_, err := ParseFrequency(value)
		require.Error(t, err, value)
	}
}
