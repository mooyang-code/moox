package digest

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

const (
	digestTopExposureLimit = 5
	digestMaxTitleRunes    = 100
	digestMaxBodyRunes     = 3400
	// 企业微信 markdown.content 上限为 4096 UTF-8 字节；title（<=100 runes 即 <=300 字节）+
	// body（<=3400 字节）+ WeComSender 包装标签（约 250 字节）合计严格小于 4096 字节。
	digestMaxBodyBytes = 3400
)

type digestSettlementGroup struct {
	environment     string
	settlementAsset string
	logicalIDs      []string
}

// BuildDigest 按设计文档 5.3 节生成某条日报计划的标题与 Markdown 正文：
// 包含总权益、1日/7日/30日收益率与剔除出入金后盈亏、当前距历史高点回撤、主要净敞口、待核对现金流条数，
// 对超过回撤或集中度阈值的项加警告标记；启用 RedactAmount 时正文绝不出现任何货币金额或持仓数量。
func (s *Service) BuildDigest(
	ctx context.Context,
	sched store.DigestScheduleRecord,
	now time.Time,
) (title string, markdownBody string, err error) {
	if s == nil || s.Store == nil || s.Performance == nil || s.Portfolio == nil {
		return "", "", ErrServiceConfig
	}
	spaceID := strings.TrimSpace(sched.SpaceID)
	loc, locErr := time.LoadLocation(strings.TrimSpace(sched.Timezone))
	if locErr != nil || loc == nil {
		loc = time.UTC
	}
	dateStr := now.In(loc).Format("2006-01-02")

	scopeLabel, groups, err := s.resolveDigestGroups(ctx, sched)
	if err != nil {
		return "", "", err
	}
	spaceLabel := spaceDisplayName(spaceID)
	title = truncateRunes(fmt.Sprintf("MooX 资产日报｜%s·%s（%s）", spaceLabel, scopeLabel, dateStr), digestMaxTitleRunes)

	// 正文不重复标题：各渠道渲染时会把标题放在最前面。
	var b strings.Builder
	fmt.Fprintf(&b, "- 统计时间：%s（%s）\n", now.In(loc).Format("2006-01-02 15:04"), loc.String())
	if sched.RedactAmount {
		b.WriteString("- 口径说明：已开启金额脱敏，仅展示收益率、回撤与占比\n")
	}

	if len(groups) == 0 {
		b.WriteString("\n当前范围内暂无组合账户。\n")
		return title, truncateDigestBody(b.String()), nil
	}

	for idx, group := range groups {
		if len(groups) > 1 {
			fmt.Fprintf(&b, "\n### 结算币：%s（%d 个组合）\n", group.settlementAsset, len(group.logicalIDs))
		} else {
			fmt.Fprintf(&b, "\n### 组合概况（%d 个组合）\n", len(group.logicalIDs))
		}

		perf, perfErr := s.Performance.EvaluateAccounts(
			ctx,
			spaceID,
			group.logicalIDs,
			group.environment,
			group.settlementAsset,
			0,
			0,
			false,
		)
		if perfErr != nil {
			return "", "", fmt.Errorf("计算日报绩效失败：%w", perfErr)
		}

		var exposure portfolioapp.CrossAccountExposureResult
		var expErr error
		switch sched.ScopeType {
		case store.DigestScopeLogicalAccount:
			exposure, expErr = s.Portfolio.QueryLogicalAccountExposure(ctx, spaceID, sched.ScopeID)
		case store.DigestScopeTag:
			exposure, expErr = s.Portfolio.QueryCrossAccountExposure(ctx, portfolioapp.CrossAccountExposureQuery{
				SpaceID: spaceID,
				TagID:   sched.ScopeID,
			})
		default:
			exposure, expErr = s.Portfolio.QueryCrossAccountExposure(ctx, portfolioapp.CrossAccountExposureQuery{
				SpaceID:         spaceID,
				Environment:     group.environment,
				SettlementAsset: group.settlementAsset,
			})
		}
		if expErr != nil {
			return "", "", fmt.Errorf("计算日报净敞口失败：%w", expErr)
		}

		// 1. 总权益（脱敏时绝不输出金额）与当前单位净值。总权益与下面净敞口占比的分母是同一个数，
		// 都来自唯一的组合权益函数，同一屏里不会出现两个口径的总权益。
		if !sched.RedactAmount {
			if exposure.TotalEquityIncomplete {
				b.WriteString("- 总权益：暂无（没有启用成员，或有成员还没同步出有效权益）\n")
			} else {
				fmt.Fprintf(&b, "- 总权益：%s %s\n", formatAmount(exposure.TotalEquity), group.settlementAsset)
			}
		}
		if perf.CurrentNAV != nil {
			fmt.Fprintf(&b, "- 当前单位净值：%s\n", performanceapp.RoundHalfUp(*perf.CurrentNAV, 4).String())
		} else {
			b.WriteString("- 当前单位净值：暂无\n")
		}

		// 2. 当日（1d）、7日（7d）、30日（30d）收益率与剔除出入金后盈亏。
		periodByKey := make(map[string]performanceapp.PeriodReturn, len(perf.PeriodReturns))
		for _, pr := range perf.PeriodReturns {
			periodByKey[pr.Period] = pr
		}
		for _, spec := range []struct {
			key   string
			label string
		}{
			{"1d", "1日收益"},
			{"7d", "7日收益"},
			{"30d", "30日收益"},
		} {
			pr, ok := periodByKey[spec.key]
			if !ok || pr.ReturnRate == nil {
				fmt.Fprintf(&b, "- %s：暂无\n", spec.label)
				continue
			}
			line := fmt.Sprintf("- %s：%s", spec.label, formatSignedPercentDecimal(*pr.ReturnRate))
			if !sched.RedactAmount && pr.NetPnL != nil {
				line += fmt.Sprintf("（剔除出入金盈亏 %s %s）", formatSignedAmount(*pr.NetPnL), group.settlementAsset)
			}
			b.WriteString(line + "\n")
		}

		// 3. 当前距历史高点回撤与阈值告警标记（尚无净值点时显示“暂无”，与总权益/收益率保持一致）。
		if perf.CurrentNAV == nil || perf.Metrics.TradingDays == 0 {
			b.WriteString("- 当前回撤：暂无\n")
		} else {
			ddAbs := math.Abs(perf.Metrics.CurrentDrawdown)
			ddLine := fmt.Sprintf("- 当前回撤：%s", formatPercentFloat(ddAbs))
			if perf.DrawdownExceedsThreshold {
				ddLine += fmt.Sprintf(" [警告：超过回撤阈值 %s]", formatPercentFloat(perf.DrawdownWarningThreshold))
			}
			b.WriteString(ddLine + "\n")
		}

		// 4. 待核对现金流条数（条数非金额，脱敏时照常提醒核对）：没有待核对的不占一行。
		if perf.PendingCashflowCount > 0 {
			fmt.Fprintf(&b, "- 待核对现金流：%d 笔（请前往出入金页面核对）\n", perf.PendingCashflowCount)
		}

		// 5. 主要净敞口（前 5 个标的）与集中度阈值标记。
		b.WriteString("\n**主要净敞口**\n")
		if len(exposure.Items) == 0 {
			b.WriteString("- 当前无非结算币风险敞口\n")
		} else {
			if exposure.TotalEquityIncomplete {
				b.WriteString("- 提示：部分组合权益尚未同步，占比与集中度阈值暂不计算\n")
			}
			limit := min(len(exposure.Items), digestTopExposureLimit)
			for _, item := range exposure.Items[:limit] {
				b.WriteString(formatExposureLine(item, group.settlementAsset, exposure.ConcentrationThreshold, sched.RedactAmount))
				b.WriteByte('\n')
			}
		}
		if idx < len(groups)-1 {
			b.WriteByte('\n')
		}
	}

	return title, truncateDigestBody(b.String()), nil
}

func (s *Service) resolveDigestGroups(
	ctx context.Context,
	sched store.DigestScheduleRecord,
) (string, []digestSettlementGroup, error) {
	ro := s.Store.ReadOnly()
	spaceID := strings.TrimSpace(sched.SpaceID)
	scopeID := strings.TrimSpace(sched.ScopeID)

	switch sched.ScopeType {
	case store.DigestScopeLogicalAccount:
		la, err := ro.GetLogicalAccount(ctx, spaceID, scopeID)
		if err != nil {
			return "", nil, err
		}
		name := strings.TrimSpace(la.Name)
		if name == "" {
			name = la.LogicalAccountID
		}
		return fmt.Sprintf("组合「%s」（%s）", name, envDisplayName(la.Environment)), []digestSettlementGroup{{
			environment:     la.Environment,
			settlementAsset: strings.ToUpper(strings.TrimSpace(la.SettlementAsset)),
			logicalIDs:      []string{la.LogicalAccountID},
		}}, nil

	case store.DigestScopeTag:
		tag, err := ro.GetPortfolioTag(ctx, spaceID, scopeID)
		if err != nil {
			return "", nil, err
		}
		memberIDs, err := ro.ListPortfolioTagMembers(ctx, spaceID, scopeID)
		if err != nil {
			return "", nil, err
		}
		if len(memberIDs) == 0 {
			return fmt.Sprintf("标签「%s」", tag.Name), nil, nil
		}
		first, err := ro.GetLogicalAccount(ctx, spaceID, memberIDs[0])
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("标签「%s」（%s）", tag.Name, envDisplayName(first.Environment)), []digestSettlementGroup{{
			environment:     first.Environment,
			settlementAsset: strings.ToUpper(strings.TrimSpace(first.SettlementAsset)),
			logicalIDs:      memberIDs,
		}}, nil

	case store.DigestScopeSpace:
		env := strings.ToUpper(scopeID)
		all, err := ro.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			return "", nil, err
		}
		byAsset := make(map[string][]string)
		for _, la := range all {
			if la.Environment != env {
				continue
			}
			asset := strings.ToUpper(strings.TrimSpace(la.SettlementAsset))
			byAsset[asset] = append(byAsset[asset], la.LogicalAccountID)
		}
		assets := make([]string, 0, len(byAsset))
		for a := range byAsset {
			assets = append(assets, a)
		}
		slices.Sort(assets)
		groups := make([]digestSettlementGroup, 0, len(assets))
		for _, asset := range assets {
			ids := byAsset[asset]
			slices.Sort(ids)
			groups = append(groups, digestSettlementGroup{
				environment:     env,
				settlementAsset: asset,
				logicalIDs:      ids,
			})
		}
		return fmt.Sprintf("空间全量（%s）", envDisplayName(env)), groups, nil

	default:
		return "", nil, fmt.Errorf("%w: 不支持的日报范围类型 %q", store.ErrInvalidRecord, sched.ScopeType)
	}
}

func formatExposureLine(
	item portfolioapp.AssetExposure,
	settlementAsset string,
	threshold float64,
	redactAmount bool,
) string {
	dir := "多"
	if item.SignedQuantity.IsNegative() {
		dir = "空"
	} else if item.SignedQuantity.IsZero() {
		dir = "平"
	}
	var parts []string
	if !redactAmount {
		if item.ValuationIncomplete {
			parts = append(parts, "估值不完整")
		} else {
			parts = append(parts, fmt.Sprintf("净敞口 %s %s", formatSignedAmount(item.NetNotional), settlementAsset))
		}
	}
	if item.EquityRatio != nil {
		parts = append(parts, fmt.Sprintf("占权益 %s", formatPercentDecimal(item.EquityRatio.Abs())))
	} else if item.ValuationIncomplete {
		if redactAmount {
			parts = append(parts, "占权益待补报价")
		}
	} else {
		parts = append(parts, "占权益暂无")
	}
	line := fmt.Sprintf("- %s（%s）：%s", item.Asset, dir, strings.Join(parts, "，"))
	if item.ExceedsThreshold {
		line += fmt.Sprintf(" [警告：超过集中度阈值 %s]", formatPercentFloat(threshold))
	}
	return line
}

func spaceDisplayName(spaceID string) string {
	switch strings.ToLower(strings.TrimSpace(spaceID)) {
	case "crypto":
		return "加密货币"
	case "stockcn":
		return "A股"
	case "stockhk":
		return "港股"
	case "stockus":
		return "美股"
	default:
		return spaceID
	}
}

func envDisplayName(env string) string {
	switch strings.ToUpper(strings.TrimSpace(env)) {
	case "PAPER":
		return "模拟盘"
	case "TESTNET":
		return "测试网"
	case "PRODUCTION":
		return "实盘"
	default:
		return env
	}
}

func formatAmount(d shared.Decimal) string {
	return formatDecimalFixed(performanceapp.RoundHalfUp(d, 2), 2)
}

func formatSignedAmount(d shared.Decimal) string {
	rounded := performanceapp.RoundHalfUp(d, 2)
	s := formatDecimalFixed(rounded.Abs(), 2)
	if rounded.IsNegative() {
		return "-" + s
	}
	if rounded.IsZero() {
		return "0.00"
	}
	return "+" + s
}

func formatPercentDecimal(d shared.Decimal) string {
	pct := performanceapp.RoundHalfUp(d.Mul(shared.MustDecimal("100")), 2)
	return formatDecimalFixed(pct, 2) + "%"
}

func formatSignedPercentDecimal(d shared.Decimal) string {
	pct := performanceapp.RoundHalfUp(d.Mul(shared.MustDecimal("100")), 2)
	s := formatDecimalFixed(pct.Abs(), 2)
	if pct.IsNegative() {
		return "-" + s + "%"
	}
	if pct.IsZero() {
		return "0.00%"
	}
	return "+" + s + "%"
}

func formatPercentFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0.00%"
	}
	return fmt.Sprintf("%.2f%%", v*100)
}

func formatDecimalFixed(d shared.Decimal, scale int) string {
	raw := d.String()
	neg := false
	if strings.HasPrefix(raw, "-") {
		neg = true
		raw = raw[1:]
	}
	intPart, fracPart, hasDot := strings.Cut(raw, ".")
	if !hasDot {
		fracPart = ""
	}
	if len(fracPart) < scale {
		fracPart += strings.Repeat("0", scale-len(fracPart))
	} else if len(fracPart) > scale {
		fracPart = fracPart[:scale]
	}
	formatted := addThousandsSep(intPart)
	if scale > 0 {
		formatted += "." + fracPart
	}
	if neg {
		return "-" + formatted
	}
	return formatted
}

func addThousandsSep(digits string) string {
	n := len(digits)
	if n <= 3 {
		return digits
	}
	var b strings.Builder
	rem := n % 3
	if rem > 0 {
		b.WriteString(digits[:rem])
		if rem < n {
			b.WriteByte(',')
		}
	}
	for i := rem; i < n; i += 3 {
		b.WriteString(digits[i : i+3])
		if i+3 < n {
			b.WriteByte(',')
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	const ellipsis = "…"
	limit := maxRunes - utf8.RuneCountInString(ellipsis)
	if limit <= 0 {
		return string([]rune(s)[:maxRunes])
	}
	return string([]rune(s)[:limit]) + ellipsis
}

func truncateDigestBody(body string) string {
	if len(body) <= digestMaxBodyBytes && utf8.RuneCountInString(body) <= digestMaxBodyRunes {
		return body
	}
	const suffix = "\n…（内容过长已截断）"
	maxBytes := digestMaxBodyBytes - len(suffix)
	maxRunes := digestMaxBodyRunes - utf8.RuneCountInString(suffix)
	if maxBytes <= 0 || maxRunes <= 0 {
		return suffix
	}
	var b strings.Builder
	b.Grow(maxBytes + len(suffix))
	runeCount := 0
	for _, r := range body {
		rLen := utf8.RuneLen(r)
		if rLen < 0 {
			continue
		}
		if b.Len()+rLen > maxBytes || runeCount+1 > maxRunes {
			break
		}
		b.WriteRune(r)
		runeCount++
	}
	b.WriteString(suffix)
	return b.String()
}
