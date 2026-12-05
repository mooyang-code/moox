package marketfetch

import (
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
)

// DefaultInstrumentType 返回市场在任务或标签没写品种时用的品种（标的规则给出）；未登记的市场报错。
func DefaultInstrumentType(marketID, marketType string) (marketdata.InstrumentType, error) {
	rules, err := markets.RulesFor(marketID)
	if err != nil {
		return "", err
	}
	return rules.DefaultInstrumentType(marketType), nil
}

// ProviderSymbol 按计划市场的标的规则与数据源，把标的 ID 换成传给数据源的代码。
func ProviderSymbol(market PlanMarket, subjectID string) (string, error) {
	instrumentType := marketdata.InstrumentType(strings.ToLower(strings.TrimSpace(market.InstrumentType)))
	if instrumentType == "" {
		var err error
		if instrumentType, err = DefaultInstrumentType(market.MarketID, market.MarketType); err != nil {
			return "", err
		}
	}
	subject, err := parseSubject(market.MarketID, market.Provider, instrumentType, subjectID)
	if err != nil {
		return "", err
	}
	return subject.Code, nil
}

// parseSubject 调市场的标的规则，把标的 ID 换成传给数据源 provider 的代码和交易所；instrumentType 为空时用市场的默认品种。
// 各家写法不同的市场（markets.VenueSymbolRules，crypto）按 provider 换算，其余市场与数据源无关。
func parseSubject(marketID, provider string, instrumentType marketdata.InstrumentType, subjectID string) (markets.Subject, error) {
	rules, err := markets.RulesFor(marketID)
	if err != nil {
		return markets.Subject{}, err
	}
	if instrumentType == "" {
		instrumentType = rules.DefaultInstrumentType("")
	}
	if venue, ok := rules.(markets.VenueSymbolRules); ok {
		code, err := venue.ProviderCode(provider, instrumentType, subjectID)
		if err != nil {
			return markets.Subject{}, err
		}
		return markets.Subject{Code: code}, nil
	}
	return rules.ParseSubject(instrumentType, subjectID)
}
