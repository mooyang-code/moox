package marketfetch

import (
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

const (
	// OKXRubikSettleDelay 是 OKX Rubik 合约统计接口（持仓量与多空比）收盘后的定稿稳定延迟：
	// 实测 open-interest-history 在收盘后 40～180 秒内仍存在更新与副本新旧版本混读，
	// 收盘后 4 分钟（240 秒）起与长历史回补逐位一致。实时拉取按此延迟起取，OKX 适配器同时对早于该时刻的读取返 ErrNoClosedBar。
	OKXRubikSettleDelay = 4 * time.Minute
	// OKXRubikDefaultLatenessSeconds 是 OKX 永续选了持仓量/多空比且未显式配置 allowed_lateness_seconds 时的默认允许迟到时间（秒）：
	// 240s 定稿等待 + 240s 采集写入余量 = 480s（8 分钟），默认可稳定覆盖全市场 ~300 个 OKX 永续合约（1.8 req/s ≈ 167s）。
	OKXRubikDefaultLatenessSeconds = 480
	// OKXRubikMinLatenessSeconds 是 OKX 永续选了持仓量/多空比时允许显式配置的最小 allowed_lateness_seconds（秒）：
	// 240s 定稿等待 + 30s 最低采集与写入余量 = 270s，低于此值每期必定在定稿前过期。
	OKXRubikMinLatenessSeconds = 270
)

var oiFieldFrequencies = []string{"5m", "15m", "30m", "1h", "1d"}

// HasOIFields 判断输出字段列表是否显式选中了任一永续持仓量/多空比附加字段。
func HasOIFields(fields []string) bool {
	for _, field := range []string{
		domain.FieldOpenInterest,
		domain.FieldOIValue,
		domain.FieldLSAccountRatio,
		domain.FieldTopLSAccountRatio,
		domain.FieldTopLSPositionRatio,
	} {
		if domain.HasOutputField(fields, field) {
			return true
		}
	}
	return false
}

// OIFieldSpecs 是加密永续未平仓合约量与多空比附加字段的统一规格定义：
//   - open_interest：未平仓合约总量（基础币计价，如 BTC）；
//   - oi_value：未平仓合约名义价值（USD/USDT 计价）；
//   - ls_account_ratio：全市场合约多空账户人数比；
//   - top_ls_account_ratio：大户多空账户人数比（币安按保证金前 20%，OKX 按持仓价值前 5%）；
//   - top_ls_position_ratio：大户多空持仓量比。
//
// 适用 5m、15m、30m、1h、1d（与交易所公开统计接口支持周期及现有合约附加字段对齐）；
// fill=prev：五列均为每根 K 线收盘时刻的状态快照而非单根事件冲量，缺行时沿用上一根而非补 0。
func OIFieldSpecs() []marketdata.FieldSpec {
	freqs := append([]string(nil), oiFieldFrequencies...)
	return []marketdata.FieldSpec{
		{ID: domain.FieldOpenInterest, Name: "持仓量（币）", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
		{ID: domain.FieldOIValue, Name: "持仓价值（USD）", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
		{ID: domain.FieldLSAccountRatio, Name: "全市场多空人数比", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
		{ID: domain.FieldTopLSAccountRatio, Name: "大户多空人数比", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
		{ID: domain.FieldTopLSPositionRatio, Name: "大户多空持仓比", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
	}
}

// SupportsOIFrequency 报告频率是否属于持仓量/多空比字段的适用频率。
func SupportsOIFrequency(raw string) bool {
	want, err := marketdata.ParseFrequency(raw)
	if err != nil {
		return false
	}
	for _, candidate := range oiFieldFrequencies {
		if parsed, parseErr := marketdata.ParseFrequency(candidate); parseErr == nil && parsed == want {
			return true
		}
	}
	return false
}
