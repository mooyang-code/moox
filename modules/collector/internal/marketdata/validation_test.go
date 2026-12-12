package marketdata

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateNormalizedKline(t *testing.T) {
	start := time.Date(2026, 8, 29, 1, 2, 0, 0, time.UTC)
	valid := NormalizedKline{
		SubjectID: "600000.XSHG", ProviderID: "test", ProviderSymbol: "sh600000",
		Frequency: "1m", BarStart: start, BarEnd: start.Add(time.Minute),
		Open: 10, High: 12, Low: 9, Close: 11, Volume: 100, Amount: 1100,
		ProviderTimestamp: start.Add(time.Minute), FetchedAt: start.Add(2 * time.Minute), RequestID: "req-1",
	}

	require.NoError(t, ValidateNormalizedKline(valid))

	tests := []struct {
		name   string
		mutate func(*NormalizedKline)
	}{
		{name: "nan open", mutate: func(k *NormalizedKline) { k.Open = math.NaN() }},
		{name: "infinite amount", mutate: func(k *NormalizedKline) { k.Amount = math.Inf(1) }},
		{name: "non positive close", mutate: func(k *NormalizedKline) { k.Close = 0 }},
		{name: "high below close", mutate: func(k *NormalizedKline) { k.High = 10.5 }},
		{name: "low above open", mutate: func(k *NormalizedKline) { k.Low = 10.5 }},
		{name: "negative volume", mutate: func(k *NormalizedKline) { k.Volume = -1 }},
		{name: "misaligned frequency", mutate: func(k *NormalizedKline) { k.Frequency = "5m" }},
		{name: "wrong bar end", mutate: func(k *NormalizedKline) { k.BarEnd = k.BarStart.Add(59 * time.Second) }},
		{name: "non UTC start", mutate: func(k *NormalizedKline) {
			k.BarStart = k.BarStart.In(time.FixedZone("CST", 8*60*60))
		}},
		{name: "missing provider symbol", mutate: func(k *NormalizedKline) { k.ProviderSymbol = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := valid
			tt.mutate(&got)
			assert.Error(t, ValidateNormalizedKline(got))
		})
	}
}

func TestParseFrequencyDistinguishesMinuteAndCalendarMonth(t *testing.T) {
	minute, err := ParseFrequency("1m")
	require.NoError(t, err)
	require.Equal(t, FrequencyMinute, minute)
	month, err := ParseFrequency("1mo")
	require.NoError(t, err)
	require.Equal(t, FrequencyMonth, month)
	start := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	require.Equal(t, time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC), month.BarEnd(start))
}

func TestParseFrequencyRejectsOffsetFrequenciesWithDirectHint(t *testing.T) {
	for _, raw := range []string{"1h@15m", "1H@15m", "1h@0m", "4h@2h"} {
		_, err := ParseFrequency(raw)
		require.ErrorIs(t, err, ErrOffsetKlineDirectOnly, raw)
		require.ErrorContains(t, err, "偏移 K 线只能由合成产出，请先建直采任务，再建合成任务")
	}
}

func TestValidateNormalizedKlineAcceptsCryptoHourBar(t *testing.T) {
	start := time.Date(2026, 8, 29, 1, 0, 0, 0, time.UTC)
	kline := NormalizedKline{
		SubjectID: "BTC-USDT-SPOT", ProviderID: "binance", ProviderSymbol: "BTCUSDT",
		Frequency: "1h", BarStart: start, BarEnd: start.Add(time.Hour),
		Open: 100, High: 110, Low: 90, Close: 105, Volume: 12, Amount: 1234,
		ProviderTimestamp: start.Add(time.Hour), FetchedAt: start.Add(2 * time.Hour), RequestID: "req-hour",
	}
	require.NoError(t, ValidateNormalizedKline(kline))
}

func TestValidateNormalizedKlineAcceptsSessionHalfHourHourBar(t *testing.T) {
	for _, start := range []time.Time{
		time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC), // A 股上午第一根 09:30-10:30
		time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC), // A 股上午第二根 10:30-11:30
		time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC),  // A 股下午第一根 13:00-14:00
		time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC),  // A 股下午第二根 14:00-15:00
	} {
		kline := NormalizedKline{
			SubjectID: "600519.XSHG", ProviderID: "tdx", ProviderSymbol: "sh600519",
			Frequency: "1h", BarStart: start, BarEnd: start.Add(time.Hour),
			Open: 1470, High: 1480, Low: 1465, Close: 1475, Volume: 1000, Amount: 1475000,
			ProviderTimestamp: start.Add(time.Hour), FetchedAt: start.Add(2 * time.Hour), RequestID: "req-cn-1h",
		}
		require.NoError(t, ValidateNormalizedKline(kline), start.Format(time.RFC3339))
	}
	for _, bad := range []time.Time{
		time.Date(2026, 12, 2, 1, 15, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 1, 5, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 1, 30, 1, 0, time.UTC),
	} {
		kline := NormalizedKline{
			SubjectID: "600519.XSHG", ProviderID: "tdx", ProviderSymbol: "sh600519",
			Frequency: "1h", BarStart: bad, BarEnd: bad.Add(time.Hour),
			Open: 1470, High: 1480, Low: 1465, Close: 1475, Volume: 1000, Amount: 1475000,
			ProviderTimestamp: bad.Add(time.Hour), FetchedAt: bad.Add(2 * time.Hour), RequestID: "req-bad-1h",
		}
		assert.Error(t, ValidateNormalizedKline(kline), bad.Format(time.RFC3339))
	}
}

func TestInstrumentSnapshotValidationRequiresCompleteSnapshot(t *testing.T) {
	now := time.Date(2026, 8, 29, 2, 0, 0, 0, time.UTC)
	valid := InstrumentSnapshot{
		SnapshotID: "snap-1", SourceProvider: "test", MarketID: "stockcn", FetchedAt: now,
		Complete: true, PageCount: 1, ExchangeCounts: map[string]int{"XSHG": 1},
		Instruments: []Instrument{{
			SubjectID: "600000.XSHG", ProviderSymbol: "sh600000", Exchange: "XSHG",
			Name: "Pudong Bank", Status: "active",
		}},
	}
	require.NoError(t, ValidateInstrumentSnapshot(valid))

	tests := []struct {
		name   string
		mutate func(*InstrumentSnapshot)
	}{
		{name: "incomplete", mutate: func(s *InstrumentSnapshot) { s.Complete = false }},
		{name: "empty", mutate: func(s *InstrumentSnapshot) { s.Instruments = nil; s.ExchangeCounts = nil }},
		{name: "no pages", mutate: func(s *InstrumentSnapshot) { s.PageCount = 0 }},
		{name: "wrong exchange count", mutate: func(s *InstrumentSnapshot) { s.ExchangeCounts["XSHG"] = 2 }},
		{name: "missing symbol", mutate: func(s *InstrumentSnapshot) { s.Instruments[0].ProviderSymbol = "" }},
		{name: "duplicate subject", mutate: func(s *InstrumentSnapshot) {
			s.Instruments = append(s.Instruments, s.Instruments[0])
			s.ExchangeCounts["XSHG"] = 2
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := valid
			got.ExchangeCounts = map[string]int{"XSHG": 1}
			got.Instruments = append([]Instrument(nil), valid.Instruments...)
			tt.mutate(&got)
			assert.Error(t, ValidateInstrumentSnapshot(got))
		})
	}
}
