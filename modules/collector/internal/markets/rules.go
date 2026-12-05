package markets

import (
	"fmt"
	"sync"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

// SubjectRules 是一个市场的标的规则。主流程只调用这个接口，不判断市场名。
// 每个市场一个实现包（markets/crypto、markets/stockcn），在包初始化时用 Register 登记。
type SubjectRules interface {
	// DefaultInstrumentType 返回任务或标签没写品种时用哪个；写了 marketType 的按它认。
	DefaultInstrumentType(marketType string) marketdata.InstrumentType
	// ParseSubject 把标的 ID 拆成传给数据源的代码和交易所。
	ParseSubject(instrumentType marketdata.InstrumentType, subjectID string) (Subject, error)
	// SubjectAttributes 返回同步标的时写入的属性。
	SubjectAttributes(instrument marketdata.Instrument) map[string]string
}

// VenueSymbolRules 由同一市场有多家交易所、各家符号写法不同的市场实现（crypto：币安 BTCUSDT、OKX BTC-USDT-SWAP）。
// 实现了它的市场，传给数据源的代码一律按数据源换算（marketfetch 的符号换算只走这一个入口），ParseSubject 只用于校验标的。
type VenueSymbolRules interface {
	ProviderCode(provider string, instrumentType marketdata.InstrumentType, subjectID string) (string, error)
}

// Subject 是 ParseSubject 的结果。
type Subject struct {
	// Code 是传给数据源的代码：A 股 sh600000，crypto BTCUSDT。
	Code string
	// Exchange 是交易所（XSHG、XSHE、XBSE）；crypto 为空。
	Exchange string
}

var (
	rulesMu sync.RWMutex
	rules   = map[string]SubjectRules{}
)

// Register 登记一个市场的标的规则；同一个市场重复登记是编码错误。
func Register(marketID string, value SubjectRules) {
	id := normalizeID(marketID)
	rulesMu.Lock()
	defer rulesMu.Unlock()
	if _, exists := rules[id]; exists || id == "" || value == nil {
		panic(fmt.Sprintf("市场 %q 的标的规则重复登记或为空", marketID))
	}
	rules[id] = value
}

// RulesFor 返回市场的标的规则；没登记的市场返回 ErrUnknownMarket。
func RulesFor(marketID string) (SubjectRules, error) {
	rulesMu.RLock()
	defer rulesMu.RUnlock()
	value, ok := rules[normalizeID(marketID)]
	if !ok {
		return nil, fmt.Errorf("%w：%q 没有标的规则", ErrUnknownMarket, marketID)
	}
	return value, nil
}
