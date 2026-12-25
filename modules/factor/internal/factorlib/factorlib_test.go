package factorlib

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/stretchr/testify/require"
)

// 仓库里的因子库与示例都必须能编译：factor_id、输出列与回看是对外契约。
func TestRepositoryLibrariesCompile(t *testing.T) {
	cases := map[string]map[string]int{
		"../../factors": {
			// 回看按窗口上限推导（参数可在范围内逐期调整）：ema 取 warmup 上限 50000，其余 120。
			"bias": 120, "bias_q": 239, "cci": 239, "min_max": 120, "quote_volume_mean": 120, "quote_volume_mean_q": 239,
			"volume_mean_q": 239, "zf_abs_mean": 240, "zf_mean_q": 239, "zf_std": 121, "zscore_abs_mean_q": 358,
			// 常用技术指标（common.yaml）：EMA、MACD、RSI 带指数衰减，回看按截断到起点权重低于 1e-9 的根数推导。
			"ma": 120, "ema": 50000, "macd": 362, "rsi": 2478, "roc": 121, "boll": 120, "atr": 121, "atr_pct": 121, "return_std": 121, "vwap": 120,
			// 资金费因子（funding.yaml）：按 n 上限 720 推导。
			"funding_avg": 720,
			// A 股日线因子（stockcn_daily.yaml）：读复权因子与财务列。
			"mom_adj": 251, "roe_ttm": 1,
			// 筹码类：回看按 window 上限 500 推导。
			"chip_profit_ratio": 500, "chip_avg_cost": 500, "chip_concentration": 500,
			// 估值类：股本与每股股利取最近 20 根里最后一个有值的。
			"total_mv": 20, "float_mv": 20, "pe_ttm": 20, "pb": 20, "ps_ttm": 20, "dv_ratio": 20,
			// 宏观类与市场资金类：M1-M2 剪刀差回看 30；大盘资金流均值按 window 上限 60 与 ts_last_valid(5) 推导为 64。
			"cn_m1_m2_spread": 30, "mkt_main_flow_ma": 64, "mkt_main_flow_ratio_ma": 64,
		},
		"../../../../examples/factors": {"bias": 120, "cci": 239, "ma_fast": 60, "ma_slow": 240, "channel": 120},
	}
	for dir, lookbacks := range cases {
		entries, err := LoadDir(dir)
		require.NoError(t, err, dir)
		require.Len(t, entries, len(lookbacks), dir)
		for _, entry := range entries {
			def, err := domain.NormalizeFactorDefinition(domain.FactorDef{FactorID: entry.FactorID, Name: entry.Name, Spec: entry.Spec})
			require.NoError(t, err, "%s/%s", dir, entry.FactorID)
			want, ok := lookbacks[entry.FactorID]
			require.True(t, ok, "%s 里有意外的因子 %s", dir, entry.FactorID)
			require.Equal(t, want, def.LookbackPeriods, "%s/%s 的回看", dir, entry.FactorID)
			// 固定参数的回看：参数取声明范围的各个端点组合时，最大值就是定义的最坏情况回看，且从不超过它。
			compiled := def.Compiled()
			require.NotNil(t, compiled)
			worst := 0
			for mask := 0; mask < 1<<len(compiled.Params); mask++ {
				values := map[string]float64{}
				for bit, param := range compiled.Params {
					values[param.Name] = param.Min
					if mask&(1<<bit) != 0 {
						values[param.Name] = param.Max
					}
				}
				worst = max(worst, compiled.LookbackWith(values))
			}
			require.Equal(t, def.LookbackPeriods, worst, "%s/%s 端点组合的最大回看", dir, entry.FactorID)
			require.LessOrEqual(t, compiled.LookbackWith(nil), def.LookbackPeriods, "%s/%s 默认参数的回看", dir, entry.FactorID)
		}
	}
}

func TestLoadRejectsBadLibraries(t *testing.T) {
	parse := func(name, body string) error {
		_, err := Parse(name, []byte(body))
		return err
	}
	require.ErrorContains(t, parse("unknown.yaml", "- factor_id: A\n  name: A\n  spec: x\n  params_json: '{}'\n"), "params_json")
	require.ErrorContains(t, parse("missing.yaml", "- factor_id: A\n  spec: x\n"), "缺少")
	require.ErrorContains(t, parse("dup.yaml", "- {factor_id: A, name: A, spec: x}\n- {factor_id: A, name: B, spec: y}\n"), "重复")
	require.ErrorContains(t, parse("multi.yaml", "- {factor_id: A, name: A, spec: x}\n---\n- {factor_id: B, name: B, spec: y}\n"), "一个 YAML 文档")
	require.ErrorContains(t, parse("empty.yaml", ""), "空文件")
	_, err := ParseFiles([]File{{Name: "a.yaml", Content: []byte("- {factor_id: A, name: A, spec: x}\n")}, {Name: "b.yaml", Content: []byte("- {factor_id: A, name: A2, spec: y}\n")}})
	require.ErrorContains(t, err, "同时出现在")

	split := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(split, "a.yaml"), []byte("- {factor_id: A, name: A, spec: x}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(split, "b.yaml"), []byte("- {factor_id: A, name: A2, spec: y}\n"), 0o600))
	_, err = LoadDir(split)
	require.ErrorContains(t, err, "同时出现在")
	_, err = LoadDir(t.TempDir())
	require.ErrorContains(t, err, "没有 *.yaml")
}
