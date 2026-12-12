package alerttext

import (
	"testing"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/require"
)

func TestServiceNamesComeOnlyFromComponentCatalog(t *testing.T) {
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)
	for _, component := range catalog.Components {
		require.Equal(t, component.Name, Service(component.ID))
	}
	for _, id := range []string{"moox-collector", "web_host", "random-factor-service"} {
		require.Equal(t, id, Service(id))
	}
}

func TestFrequencyFormatsPlainAndOffsetBars(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"30s", "30秒"},
		{"1m", "1分钟"},
		{"15m", "15分钟"},
		{"1h", "1小时"},
		{"1H", "1小时"},
		{"4h", "4小时"},
		{"1d", "1天"},
		{"1w", "1周"},
		{"1mo", "1个月"},
		{"1M", "1个月"},
		{"1h@0m", "1小时"},
		{"1h@15m", "1h（偏移 15 分）"},
		{"1H@15m", "1h（偏移 15 分）"},
		{"4h@2h", "4h（偏移 120 分）"},
		{"4h@90m", "4h（偏移 90 分）"},
		{"custom", "custom"},
		{"", ""},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, Frequency(tc.raw), "raw=%q", tc.raw)
	}
}
