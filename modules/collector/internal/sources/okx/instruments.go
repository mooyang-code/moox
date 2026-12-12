package okx

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets/crypto"
	cryptosubject "github.com/mooyang-code/moox/modules/collector/internal/sources/crypto"
	"trpc.group/trpc-go/trpc-go/log"
)

// instrument 是 /api/v5/public/instruments 的一项。现货有 baseCcy/quoteCcy；永续这两项为空，基础币取 ctValCcy、结算币取 settleCcy。
type instrument struct {
	InstType     string `json:"instType"`
	InstID       string `json:"instId"`
	BaseCcy      string `json:"baseCcy"`
	QuoteCcy     string `json:"quoteCcy"`
	SettleCcy    string `json:"settleCcy"`
	CtValCcy     string `json:"ctValCcy"`
	CtType       string `json:"ctType"`
	RuleType     string `json:"ruleType"`
	State        string `json:"state"`
	InstCategory string `json:"instCategory"`
	GroupID      string `json:"groupId"`
	ListTime     string `json:"listTime"`
	ContTdSwTime string `json:"contTdSwTime"`
}

// base、quote 是标的的基础币与计价币（永续取合约面值币种与结算币种）。
func (i instrument) base() string {
	if i.InstType == "SWAP" {
		return strings.ToUpper(strings.TrimSpace(i.CtValCcy))
	}
	return strings.ToUpper(strings.TrimSpace(i.BaseCcy))
}

func (i instrument) quote() string {
	if i.InstType == "SWAP" {
		return strings.ToUpper(strings.TrimSpace(i.SettleCcy))
	}
	return strings.ToUpper(strings.TrimSpace(i.QuoteCcy))
}

// inScope 判断是否在采集范围：现货只要 USDT 计价；永续只要 USDT 结算的线性普通合约（排除盘前合约）；排除测试与预上线的产品。
func (i instrument) inScope() bool {
	if i.State == "test" || i.State == "preopen" {
		return false
	}
	if i.InstType == "SWAP" {
		return i.quote() == "USDT" && i.CtType == "linear" && i.RuleType == "normal"
	}
	return i.quote() == "USDT"
}

// tradingStatus 把 OKX 的 live 换成统一的正常交易值；若 live 但上线时间（listTime）或连续交易开始时间（contTdSwTime）
// 晚于取快照时刻，返回 preopen（由标签同步的 keepTradable 剔除）；其余状态（suspend、rebase、post_only……）保留原值。
func (i instrument) tradingStatus(fetchedAt time.Time) string {
	if i.State == "live" {
		if timeAfter(i.ListTime, fetchedAt) || timeAfter(i.ContTdSwTime, fetchedAt) {
			return "preopen"
		}
		return marketdata.InstrumentTrading
	}
	return i.State
}

// timeAfter 判断 OKX 毫秒时间戳字符串是否晚于 at；为空、非正整数、无法解析或 at 为零值时返回 false。
func timeAfter(raw string, at time.Time) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || at.IsZero() {
		return false
	}
	ms, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || ms <= 0 {
		return false
	}
	return time.UnixMilli(ms).After(at)
}

// fetchInstruments 取一个产品类型（SPOT、SWAP）的全部产品。
func fetchInstruments(ctx context.Context, client JSONGetter, domain, instType string) ([]instrument, error) {
	var items []instrument
	if err := get(ctx, client, domain, pathInstruments, url.Values{"instType": {instType}}, &items); err != nil {
		return nil, fmt.Errorf("读取 OKX %s 产品列表: %w", instType, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: OKX %s 产品列表为空", marketdata.ErrProtocol, instType)
	}
	return items, nil
}

func instTypeOf(instrument marketdata.InstrumentType) string {
	if instrument == marketdata.InstrumentSwap {
		return "SWAP"
	}
	return "SPOT"
}

func (a *MarketDataAdapter) FetchInstrumentSnapshot(ctx context.Context, req marketdata.InstrumentRequest) (marketdata.InstrumentSnapshot, error) {
	if err := validateRoute(req.MarketID, req.ExchangeID); err != nil {
		return marketdata.InstrumentSnapshot{}, err
	}
	if a.cfgErr != nil {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("%w: %v", marketdata.ErrInvalidRequest, a.cfgErr)
	}
	fetchedAt := req.SnapshotAt.UTC()
	if req.SnapshotAt.IsZero() {
		fetchedAt = a.now().UTC()
	}
	items, err := fetchInstruments(ctx, a.client, a.domain(), instTypeOf(a.instrument))
	if err != nil {
		return marketdata.InstrumentSnapshot{}, err
	}
	instruments, err := snapshotInstruments(ctx, items, a.instrument, fetchedAt)
	if err != nil {
		return marketdata.InstrumentSnapshot{}, err
	}
	snapshot := marketdata.InstrumentSnapshot{
		SnapshotID: fetchedAt.Format(time.RFC3339Nano), SourceProvider: providerID, MarketID: "crypto", FetchedAt: fetchedAt,
		Complete: true, PageCount: 1, ExchangeCounts: map[string]int{providerID: len(instruments)}, Instruments: instruments,
	}
	if err := marketdata.ValidateInstrumentSnapshot(snapshot); err != nil {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	return snapshot, nil
}

// snapshotInstruments 把范围内的产品换成标的。同一标的出现多次时与币安同样处理：优先留正常交易的那条，都是或都不是就两条都丢。
// 交易所代码与按标的算出的不一致（采集时订阅、取数用的是后者）的跳过并记日志。
func snapshotInstruments(ctx context.Context, items []instrument, kind marketdata.InstrumentType, fetchedAt time.Time) ([]marketdata.Instrument, error) {
	instruments := make([]marketdata.Instrument, 0, len(items))
	index := map[string]int{}
	duplicated := map[string]bool{}
	skipped := 0
	for _, item := range items {
		if !item.inScope() {
			continue
		}
		subjectID, err := cryptosubject.SubjectID(item.base(), item.quote())
		if err == nil {
			var code string
			if code, err = (crypto.Rules{}).ProviderCode(providerID, kind, subjectID); err == nil && !strings.EqualFold(code, item.InstID) {
				err = fmt.Errorf("交易所代码 %s 与按标的算出的 %s 不一致", item.InstID, code)
			}
		}
		if err != nil {
			skipped++
			log.WarnContextf(ctx, "okx instrument skipped inst_id=%s err=%v", item.InstID, err)
			continue
		}
		entry := marketdata.Instrument{
			SubjectID: subjectID, ProviderSymbol: strings.ToUpper(item.InstID), Exchange: providerID, Name: item.base() + "/" + item.quote(),
			Status: item.State, BaseAsset: item.base(), QuoteAsset: item.quote(), TradingStatus: item.tradingStatus(fetchedAt),
		}
		if at, ok := index[subjectID]; ok {
			existing := instruments[at].TradingStatus == marketdata.InstrumentTrading
			incoming := entry.TradingStatus == marketdata.InstrumentTrading
			switch {
			case incoming && !existing:
				instruments[at] = entry
				delete(duplicated, subjectID)
			case existing && !incoming:
			default:
				duplicated[subjectID] = true
			}
			continue
		}
		index[subjectID] = len(instruments)
		instruments = append(instruments, entry)
	}
	if len(duplicated) > 0 {
		instruments = slices.DeleteFunc(instruments, func(item marketdata.Instrument) bool { return duplicated[item.SubjectID] })
	}
	if skipped > 0 || len(duplicated) > 0 {
		log.WarnContextf(ctx, "okx instrument list skipped=%d duplicated=%d", skipped, len(duplicated))
	}
	if len(instruments) == 0 {
		return nil, fmt.Errorf("%w: OKX %s 标的列表为空", marketdata.ErrProtocol, kind)
	}
	return instruments, nil
}

// OKX 产品的 instCategory：1 加密货币、3 股票、4 商品、5 外汇、6 债券。
var instCategories = map[string]string{"3": "stocks", "4": "commodities", "5": "forex", "6": "bonds"}

// stablecoinGroups 是只含稳定币交易对的现货手续费分组（groupId 是手续费分组，不是资产分类）：12-05 实测 11 组是
// USDC-USDT、PYUSD-USDT 等零费率对，17 组是 RLUSD-USDT、USDG-USDT、USDT-USD。放在普通费率组里的稳定币（如 USD1、USDS）认不出来。
var stablecoinGroups = map[string]bool{"11": true, "17": true}

// ProductCategories 读 OKX 现货、永续两份产品列表里的分类，供标签同步按 sync.exclude_categories 剔除。
type ProductCategories struct {
	Client JSONGetter
	// Domain 为空时读 okx.yaml（测试可直接给）。
	Domain string
}

// BaseCategories 返回基础币（大写）→ 分类：instCategory 3～6 记 stocks、commodities、forex、bonds，凡是 instCategory 非空且不是 1
// （加密货币）的都再记一个 non_crypto（含以后新增的类别；字段为空不记）；现货稳定币分组里的记 stablecoin。只看采集范围内的产品
// （USDT 现货、USDT 线性永续），同一基础币的分类取并集。接口失败或列表为空时报错，本轮同步失败、成员不变。
func (p *ProductCategories) BaseCategories(ctx context.Context) (map[string][]string, error) {
	if p == nil || p.Client == nil {
		return nil, errors.New("OKX 产品分类没有配置 HTTP 客户端")
	}
	spotDomain, swapDomain := p.Domain, p.Domain
	if p.Domain == "" {
		cfg, err := LoadConfig()
		if err != nil {
			return nil, err
		}
		spotDomain, swapDomain = cfg.SpotDomain, cfg.SwapDomain
	}
	out := map[string][]string{}
	add := func(base, category string) {
		if !slices.Contains(out[base], category) {
			out[base] = append(out[base], category)
		}
	}
	for _, list := range []struct{ instType, domain string }{{"SPOT", spotDomain}, {"SWAP", swapDomain}} {
		items, err := fetchInstruments(ctx, p.Client, list.domain, list.instType)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			base := item.base()
			if !item.inScope() || base == "" {
				continue
			}
			if category := strings.TrimSpace(item.InstCategory); category != "" && category != "1" {
				if name, ok := instCategories[category]; ok {
					add(base, name)
				}
				add(base, "non_crypto")
			}
			if item.InstType == "SPOT" && stablecoinGroups[strings.TrimSpace(item.GroupID)] {
				add(base, "stablecoin")
			}
		}
	}
	return out, nil
}
