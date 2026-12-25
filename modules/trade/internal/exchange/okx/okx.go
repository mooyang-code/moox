package okx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
)

const defaultBaseURL = "https://openapi.okx.com"

// 编译期确认 OKX 适配器实现了会话按类型断言使用的各个可选能力：签名一旦漂移就编译失败，
// 不会在运行时悄悄退化成“不支持”。
var (
	_ execution.ExecutionAdapter   = (*Adapter)(nil)
	_ execution.ExchangeIdentity   = (*Adapter)(nil)
	_ execution.SymbolConfigurer   = (*Adapter)(nil)
	_ execution.AccountEventSource = (*Adapter)(nil)
	_ execution.LedgerSource       = (*Adapter)(nil)
	_ exchange.RateStatusSource    = (*Adapter)(nil)
)

type Adapter struct {
	config     exchange.AccountConfig
	credential exchange.Credential
	client     *httpclient.Client

	mu          sync.RWMutex
	instruments map[exchange.SymbolKey]exchange.Instrument
	acctLv      string
	prices      exchange.PriceBoard
}

func New(config exchange.AccountConfig, credential exchange.Credential) *Adapter {
	client := httpclient.New(defaultBaseURL)
	client.Classify = classifyRateLimit
	return NewWithClient(config, credential, client)
}

// NewWithClient 使用指定 HTTP 客户端构造 OKX 适配器（供测试注入本地桩服务端）。
func NewWithClient(config exchange.AccountConfig, credential exchange.Credential, client *httpclient.Client) *Adapter {
	return &Adapter{
		config: config, credential: credential,
		client:      client,
		instruments: make(map[exchange.SymbolKey]exchange.Instrument),
	}
}

// classifyRateLimit：OKX 的 HTTP 429 是按接口和用户的限频，不是 IP 封禁，只暂停这个账户下单。
func classifyRateLimit(status int, _ []byte) exchange.ErrorKind {
	if status == http.StatusTooManyRequests {
		return exchange.ErrorOrderRateLimited
	}
	return ""
}

func (a *Adapter) Exchange() exchange.Exchange { return exchange.ExchangeOKX }

func (a *Adapter) hasMarket(market exchange.MarketType) bool {
	return slices.Contains(a.config.Markets, market)
}

func (a *Adapter) currentAcctLv() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.acctLv
}

// ownMarket 校验标的键属于本适配器开通的市场：传错市场直接报错，不会悄悄按别的市场处理。
func (a *Adapter) ownMarket(key exchange.SymbolKey) error {
	if !key.Market.Valid() || !a.hasMarket(key.Market) {
		return &exchange.Error{Kind: exchange.ErrorRejected, Err: fmt.Errorf("标的键 %s 不属于本适配器开通的市场 %v", key, a.config.Markets)}
	}
	return nil
}

// resolveMarket 解析下单请求所属市场：单市场适配器允许调用方省略请求里的 Market，多市场适配器必须显式指定。
func (a *Adapter) resolveMarket(market exchange.MarketType) (exchange.MarketType, error) {
	if market == exchange.MarketTypeUnspecified {
		market = a.config.Market()
	}
	if !market.Valid() || !a.hasMarket(market) {
		return exchange.MarketTypeUnspecified, &exchange.Error{
			Kind: exchange.ErrorRejected,
			Err:  fmt.Errorf("市场 %q 不属于本适配器开通的市场 %v", market, a.config.Markets),
		}
	}
	return market, nil
}

// RateStatus 返回限流状态。OKX 没有权重响应头，只有暂停信息。
func (a *Adapter) RateStatus() exchange.RateStatus {
	status := a.client.Status()
	return exchange.RateStatus{
		PausedUntil: status.PausedUntil, PauseReason: status.PauseReason,
		OrdersPausedUntil: status.OrdersPausedUntil,
	}
}

type response struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (a *Adapter) request(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
	signed bool,
) (json.RawMessage, error) {
	return a.send(ctx, method, path, query, body, signed, false)
}

// orderRateLimitPause 是 OKX 限流（50011、50040）后该账户下单的暂停时长，OKX 限频窗口是 2 秒。
const orderRateLimitPause = 2 * time.Second

// orderExpiry 是下单请求的有效期：超过后 OKX 不再受理，保证未知结果窗口内不会迟到成交。
const orderExpiry = 5 * time.Second

// send 发请求；order 标记新下单，限流后只暂停这个账户下单。
func (a *Adapter) send(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
	signed bool,
	order bool,
) (json.RawMessage, error) {
	fullPath := path
	if len(query) > 0 {
		fullPath += "?" + query.Encode()
	}
	var rawBody []byte
	var err error
	if body != nil {
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, exchange.Rejected("encode request", err)
		}
	}
	headers := map[string]string{}
	if signed {
		timestamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		headers = map[string]string{
			"OK-ACCESS-KEY":        a.credential.APIKey,
			"OK-ACCESS-SIGN":       signature(a.credential.APISecret, timestamp, method, fullPath, string(rawBody)),
			"OK-ACCESS-TIMESTAMP":  timestamp,
			"OK-ACCESS-PASSPHRASE": a.credential.Passphrase,
			"Content-Type":         "application/json",
		}
	}
	if a.config.Environment == exchange.AccountEnvironmentTestnet {
		headers["x-simulated-trading"] = "1"
	}
	if order {
		headers["expTime"] = strconv.FormatInt(time.Now().Add(orderExpiry).UnixMilli(), 10)
	}
	raw, err := a.client.Do(ctx, &httpclient.Request{
		Method: method, Path: fullPath, Body: rawBody, Headers: headers, Order: order,
	})
	if err != nil {
		return raw, classify(err, raw)
	}
	var envelope response
	if err := json.Unmarshal(raw, &envelope); err != nil {
		if method != http.MethodGet {
			return nil, exchange.TransportUnknown("decode OKX mutation response", err)
		}
		return nil, exchange.Rejected("decode OKX response", err)
	}
	if envelope.Code != "0" {
		var details []struct {
			Code    string `json:"sCode"`
			Message string `json:"sMsg"`
		}
		if err := json.Unmarshal(envelope.Data, &details); err == nil &&
			len(details) != 0 && details[0].Code != "" && details[0].Code != "0" {
			return envelope.Data, a.rateLimited(classifyOKXCode(details[0].Code, details[0].Message), order)
		}
		return envelope.Data, a.rateLimited(classifyOKXCode(envelope.Code, envelope.Msg), order)
	}
	return envelope.Data, nil
}

// rateLimited 把 HTTP 200 里的限流码转成账户下单暂停：httpclient 看不到响应体里的错误码。
// 只有下单请求触发暂停，查询接口的限流不影响下单。
func (a *Adapter) rateLimited(err error, order bool) error {
	if order && exchange.IsKind(err, exchange.ErrorOrderRateLimited) {
		a.client.PauseOrders(orderRateLimitPause, exchange.ErrorOrderRateLimited)
	}
	return err
}

// privateStreamEndpoint 是私有推送地址，走默认的 443 端口：OKX 自 2026-10-31 起停用公网 8443 端口，
// 生产 ws.okx.com 和模拟盘 wspap.okx.com 都在内（更新日志 Upcoming Changes：WebSocket port 8443 discontinuation）。
func privateStreamEndpoint(
	environment exchange.AccountEnvironment,
) string {
	if environment == exchange.AccountEnvironmentTestnet {
		return "wss://wspap.okx.com/ws/v5/private"
	}
	return "wss://ws.okx.com/ws/v5/private"
}

func signature(secret, timestamp, method, path, body string) string {
	payload := timestamp + strings.ToUpper(method) + path + body
	return base64.StdEncoding.EncodeToString(exchange.HMACSHA256([]byte(secret), []byte(payload)))
}

func instTypeFor(market exchange.MarketType) string {
	switch market {
	case exchange.MarketTypeSwap:
		return "SWAP"
	case exchange.MarketTypeSpot:
		return "SPOT"
	default:
		return ""
	}
}

func marketFromInstType(raw string) (exchange.MarketType, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "SPOT":
		return exchange.MarketTypeSpot, true
	case "SWAP":
		return exchange.MarketTypeSwap, true
	default:
		return exchange.MarketTypeUnspecified, false
	}
}

type instrumentPayload struct {
	InstID    string `json:"instId"`
	InstType  string `json:"instType"`
	BaseCcy   string `json:"baseCcy"`
	QuoteCcy  string `json:"quoteCcy"`
	SettleCcy string `json:"settleCcy"`
	TickSz    string `json:"tickSz"`
	LotSz     string `json:"lotSz"`
	MinSz     string `json:"minSz"`
	CtVal     string `json:"ctVal"`
	CtValCcy  string `json:"ctValCcy"`
	CtType    string `json:"ctType"`
	State     string `json:"state"`
}

func (a *Adapter) LoadInstruments(ctx context.Context) ([]exchange.Instrument, error) {
	out := make([]exchange.Instrument, 0)
	loaded := make(map[exchange.SymbolKey]exchange.Instrument)
	for _, market := range a.config.Markets {
		instType := instTypeFor(market)
		if instType == "" {
			continue
		}
		items, err := a.loadMarketInstruments(ctx, market, instType)
		if err != nil {
			return nil, err
		}
		for _, instrument := range items {
			loaded[exchange.NewSymbolKey(market, instrument.ExchangeSymbol)] = instrument
			out = append(out, instrument)
		}
	}
	a.mu.Lock()
	for key, instrument := range loaded {
		// 内容不全的沿用上次完整的规则；没有就留着它：标的还在交易所，上面的持仓、挂单不能当成“不归 moox 管”跳过（见 unlisted）。
		if previous, ok := a.instruments[key]; ok && instrument.Malformed {
			loaded[key] = previous
		}
	}
	a.instruments = loaded
	a.mu.Unlock()
	return out, nil
}

func (a *Adapter) loadMarketInstruments(
	ctx context.Context,
	market exchange.MarketType,
	instType string,
) ([]exchange.Instrument, error) {
	data, err := a.request(ctx, http.MethodGet, "/api/v5/public/instruments", url.Values{
		"instType": []string{instType},
	}, nil, false)
	if err != nil {
		return nil, err
	}
	var payload []instrumentPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, exchange.Rejected("decode instruments", err)
	}
	out := make([]exchange.Instrument, 0, len(payload))
	malformed := 0
	for _, row := range payload {
		if row.InstType != instType {
			continue
		}
		if market == exchange.MarketTypeSwap && (row.CtType != "linear" || row.SettleCcy != "USDT") {
			continue
		}
		instrument, parseErr := parseInstrument(market, row)
		if parseErr != nil {
			// 一条不全的记录不能让整张表作废：标记出来，标的表据此沿用旧记录、不当成下架。
			instrument.Malformed = true
			malformed++
			err = parseErr
		}
		out = append(out, instrument)
	}
	if malformed > 0 && malformed == len(out) {
		return nil, err
	}
	return out, nil
}

// parseInstrument 解析一条标的；名称、价位、步长或合约面值缺失、无效时报错，同时返回已经解析出来的部分（合约面值可用时持仓仍能换算）。
func parseInstrument(market exchange.MarketType, row instrumentPayload) (exchange.Instrument, error) {
	baseAsset, quoteAsset := row.BaseCcy, row.QuoteCcy
	instrument := exchange.Instrument{
		Exchange: exchange.ExchangeOKX, MarketType: market, ExchangeSymbol: row.InstID,
		Status: row.State, ExchangeUpdatedAt: time.Now().UTC(),
	}
	if market == exchange.MarketTypeSwap {
		baseAsset, quoteAsset = row.CtValCcy, row.SettleCcy
		instrument.Linear = true
		instrument.SettlementAsset = row.SettleCcy
		instrument.ContractValueAsset = row.CtValCcy
		value, err := positiveDecimal(row.CtVal)
		if err != nil {
			return instrument, err
		}
		instrument.ContractValue = value
	} else {
		instrument.SettlementAsset = row.QuoteCcy
		instrument.ContractValue = shared.MustDecimal("1")
		instrument.ContractValueAsset = row.BaseCcy
	}
	instrument.BaseAsset, instrument.QuoteAsset = baseAsset, quoteAsset
	instrumentID, err := exchange.CanonicalInstrumentID(baseAsset, quoteAsset, market)
	if err != nil {
		return instrument, exchange.Rejected("canonical instrument ID", err)
	}
	instrument.InstrumentID = instrumentID
	for _, field := range []struct {
		raw    string
		target *shared.Decimal
	}{{row.TickSz, &instrument.PriceTick}, {row.LotSz, &instrument.ExchangeQuantityStep}, {row.MinSz, &instrument.MinExchangeQuantity}} {
		if *field.target, err = positiveDecimal(field.raw); err != nil {
			return instrument, err
		}
	}
	return instrument, nil
}

func positiveDecimal(raw string) (shared.Decimal, error) {
	value, err := decimal(raw)
	if err != nil {
		return shared.Zero(), err
	}
	if value.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), exchange.Rejected("OKX decimal must be positive", nil)
	}
	return value, nil
}

func (a *Adapter) GetReferencePrice(
	ctx context.Context,
	key exchange.SymbolKey,
) (exchange.ReferencePrice, error) {
	if err := a.ownMarket(key); err != nil {
		return exchange.ReferencePrice{}, err
	}
	symbol := key.Symbol
	if price, at, ok := a.prices.Get(ctx, key, a.allPrices); ok {
		return exchange.ReferencePrice{Price: price, UpdatedAt: at}, nil
	}
	data, err := a.request(
		ctx,
		http.MethodGet,
		"/api/v5/market/ticker",
		url.Values{"instId": []string{symbol}},
		nil,
		false,
	)
	if err != nil {
		return exchange.ReferencePrice{}, err
	}
	var rows []struct {
		Last string `json:"last"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return exchange.ReferencePrice{}, exchange.Rejected("decode reference price", err)
	}
	if len(rows) == 0 {
		// 成功响应但没有行：标的已不在交易所，和 51001 一样按“标的不存在”返回，估值据此识别。
		return exchange.ReferencePrice{}, &exchange.Error{
			Kind: exchange.ErrorRejected, Code: exchange.CodeOKXInstrumentNotFound,
			Err: fmt.Errorf("标的 %s 没有行情", symbol),
		}
	}
	if len(rows) != 1 {
		return exchange.ReferencePrice{}, exchange.Rejected("decode reference price", nil)
	}
	price, err := shared.ParseDecimal(rows[0].Last)
	if err != nil || price.Cmp(shared.Zero()) <= 0 {
		return exchange.ReferencePrice{}, exchange.Rejected("invalid reference price", err)
	}
	// 时效检查判断的是这次报价是否刚取到，用本地收到时间，不依赖交易所时钟。
	return exchange.ReferencePrice{Price: price, UpdatedAt: time.Now().UTC()}, nil
}

func (a *Adapter) allPrices(ctx context.Context) (map[exchange.SymbolKey]shared.Decimal, error) {
	prices := make(map[exchange.SymbolKey]shared.Decimal)
	for _, market := range a.config.Markets {
		instType := instTypeFor(market)
		if instType == "" {
			continue
		}
		data, err := a.request(ctx, http.MethodGet, "/api/v5/market/tickers", url.Values{"instType": []string{instType}}, nil, false)
		if err != nil {
			return nil, err
		}
		var rows []struct {
			InstID string `json:"instId"`
			Last   string `json:"last"`
		}
		if err := json.Unmarshal(data, &rows); err != nil {
			return nil, exchange.Rejected("decode all prices", err)
		}
		for _, row := range rows {
			if price, err := shared.ParseDecimal(row.Last); err == nil {
				prices[exchange.NewSymbolKey(market, row.InstID)] = price
			}
		}
	}
	return prices, nil
}

func (a *Adapter) GetQuote(ctx context.Context, key exchange.SymbolKey) (execution.MarketQuote, error) {
	if err := a.ownMarket(key); err != nil {
		return execution.MarketQuote{}, err
	}
	data, err := a.request(ctx, http.MethodGet, "/api/v5/market/ticker", url.Values{"instId": []string{key.Symbol}}, nil, false)
	if err != nil {
		return execution.MarketQuote{}, err
	}
	var rows []struct {
		Bid  string `json:"bidPx"`
		Ask  string `json:"askPx"`
		Last string `json:"last"`
	}
	if err := json.Unmarshal(data, &rows); err != nil || len(rows) != 1 {
		return execution.MarketQuote{}, exchange.Rejected("decode quote", err)
	}
	return execution.MarketQuote{Bid: exchange.ParseQuote(rows[0].Bid), Ask: exchange.ParseQuote(rows[0].Ask), Last: exchange.ParseQuote(rows[0].Last), SourceTime: time.Now().UTC()}, nil
}

func (a *Adapter) instrument(key exchange.SymbolKey) (exchange.Instrument, error) {
	a.mu.RLock()
	instrument, ok := a.instruments[key]
	a.mu.RUnlock()
	if !ok {
		return exchange.Instrument{}, &exchange.Error{
			Kind: exchange.ErrorNotReady,
			Err:  fmt.Errorf("OKX instrument %q is not loaded", key.Symbol),
		}
	}
	if instrument.ContractValue.Cmp(shared.Zero()) <= 0 {
		return exchange.Instrument{}, &exchange.Error{
			Kind: exchange.ErrorNotReady,
			Err:  fmt.Errorf("OKX 没有给出标的 %s 的合约面值，无法换算张数", key.Symbol),
		}
	}
	return instrument, nil
}

// unlisted 报告永续合约不在已加载的本地标的表里（USDC 本位、币本位等）。持仓、挂单、成交接口和私有流
// 会返回整个账户的永续，这些合约不归 moox 管，调用方跳过，不换算张数也不报错。
// 永续标的表还没加载时不算，照旧报“未加载”，免得把全部持仓当成没有。
func (a *Adapter) unlisted(market exchange.MarketType, symbol string) bool {
	if market != exchange.MarketTypeSwap {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if _, found := a.instruments[exchange.NewSymbolKey(market, symbol)]; found {
		return false
	}
	for key := range a.instruments {
		if key.Market == exchange.MarketTypeSwap {
			return true
		}
	}
	return false
}

func (a *Adapter) toExchangeQuantity(key exchange.SymbolKey, base shared.Decimal) (shared.Decimal, error) {
	if key.Market == exchange.MarketTypeSpot {
		return base, nil
	}
	instrument, err := a.instrument(key)
	if err != nil {
		return shared.Decimal{}, err
	}
	if instrument.Malformed {
		return shared.Decimal{}, exchange.Rejected("OKX 返回的标的 "+key.Symbol+" 内容不全，暂时不能下单", nil)
	}
	contracts := base.Div(instrument.ContractValue)
	if contracts.Cmp(instrument.MinExchangeQuantity) < 0 {
		return shared.Decimal{}, exchange.Rejected("quantity is below OKX minimum contracts", nil)
	}
	steps := contracts.Div(instrument.ExchangeQuantityStep)
	if strings.Contains(steps.String(), ".") || strings.Contains(steps.String(), "/") {
		return shared.Decimal{}, exchange.Rejected("quantity does not align with OKX lot size", nil)
	}
	if _, err := shared.ParseDecimal(contracts.String()); err != nil {
		return shared.Decimal{}, exchange.Rejected("contract quantity is not a finite decimal", err)
	}
	return contracts, nil
}

func (a *Adapter) toBaseQuantity(key exchange.SymbolKey, contracts shared.Decimal) (shared.Decimal, error) {
	if key.Market == exchange.MarketTypeSpot {
		return contracts, nil
	}
	instrument, err := a.instrument(key)
	if err != nil {
		return shared.Decimal{}, err
	}
	base := contracts.Mul(instrument.ContractValue)
	if _, err := shared.ParseDecimal(base.String()); err != nil {
		return shared.Decimal{}, exchange.Rejected("base quantity is not a finite decimal", err)
	}
	return base, nil
}

type balanceDetail struct {
	Ccy       string `json:"ccy"`
	AvailBal  string `json:"availBal"`
	FrozenBal string `json:"frozenBal"`
	CashBal   string `json:"cashBal"`
	Eq        string `json:"eq"`
	IsoEq     string `json:"isoEq"`
	AvailEq   string `json:"availEq"`
	Imr       string `json:"imr"`
	Mmr       string `json:"mmr"`
	MgnRatio  string `json:"mgnRatio"`
	Upl       string `json:"upl"`
}

type balanceEnvelope struct {
	UTime    string          `json:"uTime"`
	TotalEq  string          `json:"totalEq"`
	AdjEq    string          `json:"adjEq"`
	Imr      string          `json:"imr"`
	Mmr      string          `json:"mmr"`
	MgnRatio string          `json:"mgnRatio"`
	Details  []balanceDetail `json:"details"`
}

func (a *Adapter) GetAccountSnapshot(ctx context.Context) (exchange.AccountSnapshot, error) {
	if a.hasMarket(exchange.MarketTypeSwap) {
		if _, err := a.ensureAccountConfig(ctx); err != nil {
			return exchange.AccountSnapshot{}, err
		}
	}
	data, err := a.request(ctx, http.MethodGet, "/api/v5/account/balance", nil, nil, true)
	if err != nil {
		return exchange.AccountSnapshot{}, err
	}
	var payload []balanceEnvelope
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return exchange.AccountSnapshot{}, exchange.Rejected("decode account snapshot", err)
	}
	return a.balanceSnapshot(payload[0])
}

// useAccountLevelMargin 判断保证金风控字段是取自账户顶层还是结算币明细。
// 按 OKX v5 官方文档 GET /api/v5/account/balance 各账户模式（acctLv）适用性表：
//   - acctLv=3（跨币种保证金）、acctLv=4（组合保证金）：顶层返回 adjEq、imr、mmr、mgnRatio（USD 折算），
//     details[] 里的 imr/mmr/mgnRatio 恒为空串；
//   - acctLv=2（合约模式 / 单币种保证金）：顶层 adjEq、imr、mmr、mgnRatio 恒为空串，
//     单币种全仓保证金指标出现在 details[结算币] 的 eq/isoEq/imr/mmr/mgnRatio；
//   - acctLv 尚未获取（如私有流先到或纯现货账户）：按顶层是否返回了账户级保证金字段自动识别。
func useAccountLevelMargin(acctLv string, row balanceEnvelope) bool {
	switch acctLv {
	case "2":
		return false
	case "3", "4":
		return true
	default:
		return strings.TrimSpace(row.AdjEq) != "" ||
			strings.TrimSpace(row.Imr) != "" ||
			strings.TrimSpace(row.Mmr) != "" ||
			strings.TrimSpace(row.MgnRatio) != ""
	}
}

// balanceSnapshot 把 REST 余额和私有流 account 推送统一转成账户快照。
//   - 余额数量取 cashBal（不含未实现盈亏），未实现盈亏取结算币明细的 upl；
//   - 不在适配器里用单币种 details[结算币].cashBal 填充局部 snapshot.Equity，落库权益统一交由 ValueEquity 计算；
//   - 保证金率风控所需字段按 OKX 账户模式读取，绝不用未按抵押率打折的 totalEq 作为自算保证金率分子：
//   - 跨币种/组合保证金（acctLv=3/4）：ExchangeEquity 取顶层折算后有效保证金权益 adjEq，
//     UsedMargin/MaintenanceMargin/UniMMR 取顶层 imr/mmr/mgnRatio；
//   - 合约/单币种保证金（acctLv=2）：ExchangeEquity 取结算币全仓权益（details[结算币].eq - isoEq），
//     UsedMargin/MaintenanceMargin/UniMMR 取 details[结算币] 的 imr/mmr/mgnRatio。
//   - 私有流增量推送只带变化的币种，结算币明细缺失时不标记结算币相关字段为存在，避免合并时覆盖为 0。
func (a *Adapter) balanceSnapshot(row balanceEnvelope) (exchange.AccountSnapshot, error) {
	snapshot := exchange.AccountSnapshot{
		ExchangeUpdatedAt: millisString(row.UTime),
		Present:           exchange.AccountSnapshotPresence{Balances: true},
	}
	var settlementDetail balanceDetail
	settlementFound := false
	for _, detail := range row.Details {
		// 只用 cashBal：缺失按 0 处理，不退回含未实现盈亏的 eq（会和 upl 重复计入）。
		total, err := exchange.DecimalOrZero(detail.CashBal)
		if err != nil {
			return exchange.AccountSnapshot{}, err
		}
		availableRaw := detail.AvailEq
		if availableRaw == "" {
			availableRaw = detail.AvailBal
		}
		available, err := exchange.DecimalOrZero(availableRaw)
		if err != nil {
			return exchange.AccountSnapshot{}, err
		}
		locked, err := exchange.DecimalOrZero(detail.FrozenBal)
		if err != nil {
			return exchange.AccountSnapshot{}, err
		}
		snapshot.Balances = append(snapshot.Balances, exchange.AssetBalance{
			Wallet: exchange.WalletUnified,
			Asset:  detail.Ccy, Available: available, Locked: locked, Total: total,
		})
		if !strings.EqualFold(detail.Ccy, a.config.SettlementAsset) {
			continue
		}
		settlementDetail = detail
		settlementFound = true
		snapshot.AvailableFunds = available
		snapshot.UnrealizedPnL, err = exchange.DecimalOrZero(detail.Upl)
		if err != nil {
			return exchange.AccountSnapshot{}, err
		}
		snapshot.Present.AvailableFunds = true
		snapshot.Present.UnrealizedPnL = true
	}

	if useAccountLevelMargin(a.currentAcctLv(), row) {
		var err error
		if strings.TrimSpace(row.AdjEq) != "" {
			if snapshot.ExchangeEquity, err = exchange.DecimalOrZero(row.AdjEq); err != nil {
				return exchange.AccountSnapshot{}, err
			}
		}
		if snapshot.UsedMargin, err = exchange.DecimalOrZero(row.Imr); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		if snapshot.MaintenanceMargin, err = exchange.DecimalOrZero(row.Mmr); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		if snapshot.UniMMR, err = exchange.DecimalOrZero(row.MgnRatio); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		snapshot.Present.UsedMargin = true
		snapshot.Present.MaintenanceMargin = true
	} else if settlementFound {
		var err error
		if strings.TrimSpace(settlementDetail.Eq) != "" {
			eq, eqErr := exchange.DecimalOrZero(settlementDetail.Eq)
			if eqErr != nil {
				return exchange.AccountSnapshot{}, eqErr
			}
			isoEq, isoErr := exchange.DecimalOrZero(settlementDetail.IsoEq)
			if isoErr != nil {
				return exchange.AccountSnapshot{}, isoErr
			}
			snapshot.ExchangeEquity = eq.Sub(isoEq)
		}
		if snapshot.UsedMargin, err = exchange.DecimalOrZero(settlementDetail.Imr); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		if snapshot.MaintenanceMargin, err = exchange.DecimalOrZero(settlementDetail.Mmr); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		if snapshot.UniMMR, err = exchange.DecimalOrZero(settlementDetail.MgnRatio); err != nil {
			return exchange.AccountSnapshot{}, err
		}
		snapshot.Present.UsedMargin = true
		snapshot.Present.MaintenanceMargin = true
	}
	return snapshot, nil
}

func (a *Adapter) ensureAccountConfig(ctx context.Context) (string, error) {
	data, err := a.request(ctx, http.MethodGet, "/api/v5/account/config", nil, nil, true)
	if err != nil {
		return "", err
	}
	var payload []struct {
		AcctLv       string `json:"acctLv"`
		PositionMode string `json:"posMode"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return "", exchange.Rejected("decode OKX account configuration", err)
	}
	if payload[0].PositionMode != "net_mode" {
		return "", exchange.Rejected("OKX hedge position mode is unsupported", nil)
	}
	acctLv := strings.TrimSpace(payload[0].AcctLv)
	if acctLv != "" {
		a.mu.Lock()
		a.acctLv = acctLv
		a.mu.Unlock()
	}
	return acctLv, nil
}

type positionPayload struct {
	InstType string `json:"instType"`
	InstID   string `json:"instId"`
	PosSide  string `json:"posSide"`
	Pos      string `json:"pos"`
	AvgPx    string `json:"avgPx"`
	MarkPx   string `json:"markPx"`
	Lever    string `json:"lever"`
	MgnMode  string `json:"mgnMode"`
	Margin   string `json:"margin"`
	IMR      string `json:"imr"`
	LiqPx    string `json:"liqPx"`
	Upl      string `json:"upl"`
	Realized string `json:"realizedPnl"`
	UTime    string `json:"uTime"`
}

func (a *Adapter) ListPositionSnapshots(ctx context.Context) ([]exchange.Position, error) {
	if !a.hasMarket(exchange.MarketTypeSwap) {
		return nil, nil
	}
	data, err := a.request(ctx, http.MethodGet, "/api/v5/account/positions", url.Values{
		"instType": []string{"SWAP"},
	}, nil, true)
	if err != nil {
		return nil, err
	}
	var payload []positionPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, exchange.Rejected("decode positions", err)
	}
	out := make([]exchange.Position, 0, len(payload))
	for _, row := range payload {
		if row.PosSide != "" && row.PosSide != "net" {
			return nil, exchange.Rejected("hedge position mode is unsupported", nil)
		}
		contracts, err := exchange.DecimalOrZero(row.Pos)
		if err != nil || contracts.IsZero() {
			continue
		}
		if row.MgnMode != "" && row.MgnMode != "cross" {
			// 逐仓持仓只标记、不解析其余字段（也不换算张数，标的可能不在本地标的表里）：
			// 调用方据此暂停组合，该持仓不入投影。
			out = append(out, exchange.Position{
				Market: exchange.MarketTypeSwap, TradingAccountID: a.config.TradingAccountID,
				ExchangeSymbol: row.InstID, PositionSide: exchange.PositionSideNet,
				SignedQuantity: contracts, MarginMode: exchange.MarginModeIsolated,
				ExchangeUpdatedAt: millisString(row.UTime),
			})
			continue
		}
		if a.unlisted(exchange.MarketTypeSwap, row.InstID) {
			continue
		}
		quantity, err := a.toBaseQuantity(exchange.NewSymbolKey(exchange.MarketTypeSwap, row.InstID), contracts)
		if err != nil {
			return nil, err
		}
		position := exchange.Position{
			Market:           exchange.MarketTypeSwap,
			TradingAccountID: a.config.TradingAccountID,
			ExchangeSymbol:   row.InstID, PositionSide: exchange.PositionSideNet,
			SignedQuantity: quantity, MarginMode: exchange.MarginModeCross,
			ExchangeUpdatedAt: millisString(row.UTime),
		}
		position.EntryPrice, err = exchange.DecimalOrZero(row.AvgPx)
		if err == nil {
			position.MarkPrice, err = exchange.DecimalOrZero(row.MarkPx)
		}
		if err == nil {
			position.Leverage, err = exchange.DecimalOrZero(row.Lever)
		}
		if err == nil {
			usedMargin := row.IMR
			if usedMargin == "" {
				usedMargin = row.Margin
			}
			position.UsedMargin, err = exchange.DecimalOrZero(usedMargin)
		}
		if err == nil {
			position.LiquidationPrice, err = exchange.DecimalOrZero(row.LiqPx)
		}
		if err == nil {
			position.UnrealizedPnL, err = exchange.DecimalOrZero(row.Upl)
		}
		if err == nil {
			position.RealizedPnL, err = exchange.DecimalOrZero(row.Realized)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, position)
	}
	return out, nil
}

type orderPayload struct {
	InstType   string `json:"instType"`
	InstID     string `json:"instId"`
	OrdID      string `json:"ordId"`
	ClOrdID    string `json:"clOrdId"`
	Side       string `json:"side"`
	PosSide    string `json:"posSide"`
	OrdType    string `json:"ordType"`
	Sz         string `json:"sz"`
	AccFillSz  string `json:"accFillSz"`
	AvgPx      string `json:"avgPx"`
	Px         string `json:"px"`
	State      string `json:"state"`
	ReduceOnly string `json:"reduceOnly"`
	CTime      string `json:"cTime"`
	UTime      string `json:"uTime"`
	SCode      string `json:"sCode"`
	SMsg       string `json:"sMsg"`
}

// openOrdersPageSize 是 orders-pending 每页的上限。
const openOrdersPageSize = 100

func (a *Adapter) ListOpenOrders(ctx context.Context) ([]exchange.Order, error) {
	out := make([]exchange.Order, 0)
	for _, market := range a.config.Markets {
		instType := instTypeFor(market)
		if instType == "" {
			continue
		}
		var all []orderPayload
		after := ""
		for {
			query := url.Values{
				"instType": []string{instType},
				"limit":    []string{strconv.Itoa(openOrdersPageSize)},
			}
			if after != "" {
				query.Set("after", after)
			}
			data, err := a.request(ctx, http.MethodGet, "/api/v5/trade/orders-pending", query, nil, true)
			if err != nil {
				return nil, err
			}
			var page []orderPayload
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, exchange.Rejected("decode open orders", err)
			}
			all = append(all, page...)
			// 按订单号倒序分页，after 取本页最后一笔。
			if len(page) < openOrdersPageSize || page[len(page)-1].OrdID == "" || page[len(page)-1].OrdID == after {
				break
			}
			after = page[len(page)-1].OrdID
		}
		items, err := a.orders(market, all)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (a *Adapter) GetOrder(
	ctx context.Context,
	key exchange.SymbolKey,
	clientOrderID string,
) (exchange.Order, error) {
	if err := a.ownMarket(key); err != nil {
		return exchange.Order{}, err
	}
	symbolValue := key.Symbol
	data, err := a.request(ctx, http.MethodGet, "/api/v5/trade/order", url.Values{
		"instId":  []string{symbolValue},
		"clOrdId": []string{clientOrderID},
	}, nil, true)
	if err != nil {
		return exchange.Order{}, err
	}
	var payload []orderPayload
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return exchange.Order{}, &exchange.Error{
			Kind: exchange.ErrorOrderNotFound, Err: errors.New("OKX order not found"),
		}
	}
	return a.order(key.Market, payload[0])
}

func (a *Adapter) GetOrderByExchangeID(
	ctx context.Context,
	key exchange.SymbolKey,
	exchangeOrderID string,
) (exchange.Order, error) {
	if err := a.ownMarket(key); err != nil {
		return exchange.Order{}, err
	}
	symbol := key.Symbol
	data, err := a.request(ctx, http.MethodGet, "/api/v5/trade/order", url.Values{
		"instId": []string{symbol},
		"ordId":  []string{exchangeOrderID},
	}, nil, true)
	if err != nil {
		return exchange.Order{}, err
	}
	var payload []orderPayload
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return exchange.Order{}, &exchange.Error{
			Kind: exchange.ErrorOrderNotFound, Err: errors.New("OKX order not found"),
		}
	}
	return a.order(key.Market, payload[0])
}

func (a *Adapter) PlaceOrder(
	ctx context.Context,
	request exchange.OrderRequest,
) (exchange.Order, error) {
	market, err := a.resolveMarket(request.Market)
	if err != nil {
		return exchange.Order{}, err
	}
	if err := exchange.ValidateOrderRequest(request, market, ValidClientOrderID); err != nil {
		return exchange.Order{}, err
	}
	quantity, err := a.toExchangeQuantity(exchange.NewSymbolKey(market, request.ExchangeSymbol), request.Quantity)
	if err != nil {
		return exchange.Order{}, err
	}
	body := map[string]string{
		"instId": request.ExchangeSymbol, "clOrdId": request.ClientOrderID,
		"tdMode": "cash", "side": strings.ToLower(string(request.Side)),
		"ordType": strings.ToLower(string(request.OrderType)),
		"sz":      quantity.String(),
	}
	if market == exchange.MarketTypeSpot &&
		request.OrderType == exchange.OrderTypeMarket &&
		request.Side == exchange.SideBuy {
		// Domain MARKET quantities are always base-asset quantities. OKX
		// otherwise interprets a SPOT MARKET buy sz as quote currency.
		body["tgtCcy"] = "base_ccy"
	}
	if request.OrderType == exchange.OrderTypeLimit {
		body["px"] = request.LimitPrice.String()
		body["ordType"] = mapOKXLimitType(request.EffectiveFillPolicy())
	}
	if market == exchange.MarketTypeSwap {
		body["tdMode"] = "cross"
		body["posSide"] = "net"
		if request.ReduceOnly {
			body["reduceOnly"] = "true"
		}
	}
	data, err := a.send(ctx, http.MethodPost, "/api/v5/trade/order", nil, body, true, true)
	if err != nil {
		return exchange.Order{}, err
	}
	var payload []orderPayload
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return exchange.Order{}, exchange.TransportUnknown("decode placed order", err)
	}
	if payload[0].SCode != "" && payload[0].SCode != "0" {
		return exchange.Order{}, a.rateLimited(classifyOKXCode(payload[0].SCode, payload[0].SMsg), true)
	}
	return exchange.Order{
		Market:          market,
		ExchangeOrderID: payload[0].OrdID,
		ClientOrderID:   request.ClientOrderID,
		ExchangeSymbol:  request.ExchangeSymbol,
		OrderType:       request.OrderType,
		TimeInForce:     request.NativeTimeInForce(),
		Side:            request.Side,
		PositionSide:    request.PositionSide,
		Quantity:        request.Quantity,
		ReduceOnly:      request.ReduceOnly,
		Status:          exchange.OrderStatusOpen,
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}, nil
}

func (a *Adapter) CancelOrder(
	ctx context.Context,
	req exchange.CancelOrderRequest,
) (exchange.Order, error) {
	if err := a.ownMarket(req.Symbol); err != nil {
		return exchange.Order{}, err
	}
	symbolValue := strings.TrimSpace(req.Symbol.Symbol)
	exchangeOrderID := strings.TrimSpace(req.ExchangeOrderID)
	clientOrderID := strings.TrimSpace(req.ClientOrderID)
	if symbolValue == "" || (exchangeOrderID == "" && clientOrderID == "") {
		return exchange.Order{}, exchange.Rejected("symbol and order id are required", nil)
	}
	body := map[string]string{
		"instId": symbolValue,
	}
	if exchangeOrderID != "" {
		body["ordId"] = exchangeOrderID
	} else {
		body["clOrdId"] = clientOrderID
	}
	data, err := a.request(ctx, http.MethodPost, "/api/v5/trade/cancel-order", nil, body, true)
	if err != nil {
		return exchange.Order{}, err
	}
	var payload []orderPayload
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) == 0 {
		return exchange.Order{}, exchange.TransportUnknown("decode canceled order", err)
	}
	if payload[0].SCode != "" && payload[0].SCode != "0" {
		return exchange.Order{}, a.rateLimited(classifyOKXCode(payload[0].SCode, payload[0].SMsg), false)
	}
	returnedExchangeID := payload[0].OrdID
	if returnedExchangeID == "" {
		returnedExchangeID = exchangeOrderID
	}
	// 按 ordId 撤单时保留交易所回执里的真实 clOrdId（外部无 clOrdId 挂单为空），不用本地合成的伪 ClientOrderID 覆写；
	// 仅在按 clOrdId 撤单且回执省略 clOrdId 时才回填请求里的 clientOrderID。
	returnedClientID := payload[0].ClOrdID
	if returnedClientID == "" && exchangeOrderID == "" {
		returnedClientID = clientOrderID
	}
	// 回执只说明撤单已受理；最终状态和可能抢先发生的成交由调用方撤单后的同步拿到，这里不再追查订单：
	// 追查失败会被当成撤单没发出而重发。
	return exchange.Order{
		Market:          req.Symbol.Market,
		ExchangeOrderID: returnedExchangeID,
		ClientOrderID:   returnedClientID,
		ExchangeSymbol:  symbolValue,
	}, nil
}

type fillPayload struct {
	BillID   string `json:"billId"`
	InstID   string `json:"instId"`
	TradeID  string `json:"tradeId"`
	OrdID    string `json:"ordId"`
	ClOrdID  string `json:"clOrdId"`
	Side     string `json:"side"`
	PosSide  string `json:"posSide"`
	FillSz   string `json:"fillSz"`
	FillPx   string `json:"fillPx"`
	Fee      string `json:"fee"`
	FeeCcy   string `json:"feeCcy"`
	FillPnl  string `json:"fillPnl"`
	ExecType string `json:"execType"`
	Ts       string `json:"ts"`
	FillTime string `json:"fillTime"`
}

func (a *Adapter) ListRecentFills(
	ctx context.Context,
	key exchange.SymbolKey,
	cursor string,
) ([]exchange.Fill, string, error) {
	if err := a.ownMarket(key); err != nil {
		return nil, "", err
	}
	symbolValue := key.Symbol
	if strings.TrimSpace(symbolValue) == "" {
		return nil, cursor, exchange.Rejected("symbol is required to list OKX fills", nil)
	}
	const pageSize = 100
	payload, err := a.fillPage(ctx, key, "before", cursor, pageSize)
	if err != nil {
		return nil, cursor, err
	}
	next := cursor
	if len(payload) != 0 && payload[0].BillID != "" {
		next = payload[0].BillID
	}
	rows := append([]fillPayload(nil), payload...)
	for len(payload) == pageSize {
		oldest := payload[len(payload)-1].BillID
		if oldest == "" ||
			(cursor != "" && compareBillID(oldest, cursor) <= 0) {
			break
		}
		nextPage, pageErr := a.fillPage(ctx, key, "after", oldest, pageSize)
		if pageErr != nil {
			return nil, cursor, pageErr
		}
		if len(nextPage) > 0 &&
			nextPage[len(nextPage)-1].BillID == oldest {
			return nil, cursor, exchange.Rejected("OKX Fill page did not advance", nil)
		}
		payload = nextPage
		rows = append(rows, payload...)
	}
	// Pagination follows bill IDs, but position reducers need execution order.
	// Record generation may lag execution, so reversing pages is insufficient.
	type billedFill struct {
		fill   exchange.Fill
		billID string
	}
	normalized := make([]billedFill, 0, len(rows))
	for index := len(rows) - 1; index >= 0; index-- {
		row := rows[index]
		if (cursor != "" && compareBillID(row.BillID, cursor) <= 0) || a.unlisted(key.Market, row.InstID) {
			continue
		}
		fill, err := a.fill(key.Market, row)
		if err != nil {
			return nil, cursor, err
		}
		normalized = append(normalized, billedFill{fill: fill, billID: row.BillID})
	}
	sort.SliceStable(normalized, func(i, j int) bool {
		if normalized[i].fill.TradedAt.Equal(normalized[j].fill.TradedAt) {
			return compareBillID(normalized[i].billID, normalized[j].billID) < 0
		}
		return normalized[i].fill.TradedAt.Before(normalized[j].fill.TradedAt)
	})
	out := make([]exchange.Fill, len(normalized))
	for i, row := range normalized {
		out[i] = row.fill
	}
	return out, next, nil
}

// fillsRequestInterval 是 fills-history 相邻两次请求的最小间隔：该接口限 10 次/2 秒（按用户），同步按标的逐个查、
// 一个标的还可能翻页。不记上次请求时间，每次请求前都先等一个间隔，每个标的多花 220 毫秒。测试里改小。
var fillsRequestInterval = 220 * time.Millisecond

func (a *Adapter) fillPage(
	ctx context.Context,
	key exchange.SymbolKey,
	direction string,
	cursor string,
	limit int,
) ([]fillPayload, error) {
	timer := time.NewTimer(fillsRequestInterval)
	select {
	case <-ctx.Done():
		timer.Stop()
		return nil, ctx.Err()
	case <-timer.C:
	}
	query := url.Values{
		"instType": []string{instTypeFor(key.Market)},
		"instId":   []string{key.Symbol},
		"limit":    []string{strconv.Itoa(limit)},
	}
	if cursor != "" {
		query.Set(direction, cursor)
	}
	data, err := a.request(ctx, http.MethodGet, "/api/v5/trade/fills-history", query, nil, true)
	if err != nil {
		return nil, err
	}
	var payload []fillPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, exchange.Rejected("decode fills", err)
	}
	return payload, nil
}

func compareBillID(left string, right string) int {
	leftID, leftOK := new(big.Int).SetString(left, 10)
	rightID, rightOK := new(big.Int).SetString(right, 10)
	if !leftOK || !rightOK {
		return strings.Compare(left, right)
	}
	return leftID.Cmp(rightID)
}

func (a *Adapter) SetLeverage(
	ctx context.Context,
	key exchange.SymbolKey,
	leverage shared.Decimal,
) error {
	if err := a.ownMarket(key); err != nil {
		return err
	}
	symbolValue := key.Symbol
	if key.Market != exchange.MarketTypeSwap ||
		strings.TrimSpace(symbolValue) == "" ||
		leverage.Cmp(shared.Zero()) <= 0 ||
		strings.ContainsAny(leverage.String(), "./") {
		return exchange.Rejected("positive integer SWAP leverage is required", nil)
	}
	_, err := a.request(ctx, http.MethodPost, "/api/v5/account/set-leverage", nil, map[string]string{
		"instId": symbolValue, "lever": leverage.String(), "mgnMode": "cross", "posSide": "net",
	}, true)
	return err
}

func (a *Adapter) SetMarginMode(
	_ context.Context,
	key exchange.SymbolKey,
	mode exchange.MarginMode,
) error {
	if err := a.ownMarket(key); err != nil {
		return err
	}
	if key.Market != exchange.MarketTypeSwap || mode != exchange.MarginModeCross ||
		strings.TrimSpace(key.Symbol) == "" {
		return exchange.Rejected("only CROSS SWAP margin mode is supported", nil)
	}
	// OKX 的全仓由每笔订单的 tdMode=cross 和设杠杆时的 mgnMode=cross 决定，没有单独切换保证金模式的接口。
	return nil
}

func (a *Adapter) orders(market exchange.MarketType, payload []orderPayload) ([]exchange.Order, error) {
	out := make([]exchange.Order, 0, len(payload))
	for _, row := range payload {
		if a.unlisted(market, row.InstID) {
			continue
		}
		order, err := a.order(market, row)
		if err != nil {
			return nil, err
		}
		out = append(out, order)
	}
	return out, nil
}

func (a *Adapter) order(market exchange.MarketType, row orderPayload) (exchange.Order, error) {
	key := exchange.NewSymbolKey(market, row.InstID)
	contracts, err := exchange.DecimalOrZero(row.Sz)
	if err != nil {
		return exchange.Order{}, err
	}
	quantity, err := a.toBaseQuantity(key, contracts)
	if err != nil {
		return exchange.Order{}, err
	}
	filledContracts, err := exchange.DecimalOrZero(row.AccFillSz)
	if err != nil {
		return exchange.Order{}, err
	}
	filled, err := a.toBaseQuantity(key, filledContracts)
	if err != nil {
		return exchange.Order{}, err
	}
	average, err := exchange.DecimalOrZero(row.AvgPx)
	if err != nil {
		return exchange.Order{}, err
	}
	price, err := exchange.DecimalOrZero(row.Px)
	if err != nil {
		return exchange.Order{}, err
	}
	positionSide := exchange.PositionSideUnspecified
	if market == exchange.MarketTypeSwap {
		if row.PosSide != "" && row.PosSide != "net" {
			return exchange.Order{}, exchange.Rejected("hedge order is unsupported", nil)
		}
		positionSide = exchange.PositionSideNet
	}
	orderType, tif := parseOKXOrderType(row.OrdType)
	var limitPrice *shared.Decimal
	if orderType == exchange.OrderTypeLimit && price.Cmp(shared.Zero()) > 0 {
		limitPrice = &price
	}
	return exchange.Order{
		Market:          market,
		ExchangeOrderID: row.OrdID, ClientOrderID: row.ClOrdID,
		ExchangeSymbol: row.InstID, OrderType: orderType, TimeInForce: tif,
		Side: exchange.Side(strings.ToUpper(row.Side)), PositionSide: positionSide,
		Quantity: quantity, LimitPrice: limitPrice,
		FilledQuantity: filled, AveragePrice: average,
		ReduceOnly: row.ReduceOnly == "true",
		Status:     mapStatus(row.State, filled),
		CreatedAt:  millisString(row.CTime), UpdatedAt: millisString(row.UTime),
	}, nil
}

func (a *Adapter) fill(market exchange.MarketType, row fillPayload) (exchange.Fill, error) {
	fillMillis, err := strconv.ParseInt(row.FillTime, 10, 64)
	if err != nil || fillMillis <= 0 {
		return exchange.Fill{}, exchange.Rejected("fill execution time is required", err)
	}
	// An incomplete fee must be recovered from REST, not guessed in an immutable fill.
	if strings.TrimSpace(row.Fee) == "" || strings.TrimSpace(row.FeeCcy) == "" {
		return exchange.Fill{}, exchange.Rejected("fill fee amount and currency are required", nil)
	}
	contracts, err := exchange.DecimalOrZero(row.FillSz)
	if err != nil {
		return exchange.Fill{}, err
	}
	quantity, err := a.toBaseQuantity(exchange.NewSymbolKey(market, row.InstID), contracts)
	if err != nil {
		return exchange.Fill{}, err
	}
	price, err := exchange.DecimalOrZero(row.FillPx)
	if err != nil {
		return exchange.Fill{}, err
	}
	fee, err := exchange.DecimalOrZero(row.Fee)
	if err != nil {
		return exchange.Fill{}, err
	}
	pnl, err := exchange.DecimalOrZero(row.FillPnl)
	if err != nil {
		return exchange.Fill{}, err
	}
	positionSide := exchange.PositionSideUnspecified
	if market == exchange.MarketTypeSwap {
		if row.PosSide != "" && row.PosSide != "net" {
			return exchange.Fill{}, exchange.Rejected("hedge fill is unsupported", nil)
		}
		positionSide = exchange.PositionSideNet
	}
	return exchange.Fill{
		Market:          market,
		ExchangeTradeID: row.TradeID, ExchangeOrderID: row.OrdID,
		ClientOrderID: row.ClOrdID, ExchangeSymbol: row.InstID,
		Side: exchange.Side(strings.ToUpper(row.Side)), PositionSide: positionSide,
		Quantity: quantity, Price: price, Fee: fee.Neg(), FeeAsset: row.FeeCcy,
		RealizedPnL: pnl, SettlementAsset: a.config.SettlementAsset,
		LiquidityRole: liquidityRole(row.ExecType), TradedAt: time.UnixMilli(fillMillis).UTC(),
	}, nil
}

// ValidClientOrderID exposes the clOrdId boundary contract to order producers.
func ValidClientOrderID(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') &&
			(char < 'A' || char > 'Z') &&
			(char < 'a' || char > 'z') {
			return false
		}
	}
	return true
}

func mapOKXLimitType(policy exchange.FillPolicy) string {
	switch policy {
	case exchange.FillPolicyIOC:
		return "ioc"
	case exchange.FillPolicyFOK:
		return "fok"
	default:
		return "limit"
	}
}

func parseOKXOrderType(raw string) (exchange.OrderType, exchange.TimeInForce) {
	switch raw {
	case "market":
		return exchange.OrderTypeMarket, exchange.TimeInForceUnspecified
	case "ioc":
		return exchange.OrderTypeLimit, exchange.TimeInForceIOC
	case "fok":
		return exchange.OrderTypeLimit, exchange.TimeInForceFOK
	default:
		return exchange.OrderTypeLimit, exchange.TimeInForceGTC
	}
}

func mapStatus(raw string, filled shared.Decimal) exchange.OrderStatus {
	switch raw {
	case "live":
		return exchange.OrderStatusOpen
	case "partially_filled":
		return exchange.OrderStatusPartiallyFilled
	case "filled":
		return exchange.OrderStatusFilled
	case "canceled":
		if filled.Cmp(shared.Zero()) > 0 {
			return exchange.OrderStatusPartiallyCanceled
		}
		return exchange.OrderStatusCanceled
	case "mmp_canceled":
		return exchange.OrderStatusCanceled
	default:
		return exchange.OrderStatusSubmitUnknown
	}
}

// classify 把请求错误转成统一错误。OKX 的业务错误码在响应体里：鉴权类错误（密钥、签名、时间戳）常常带 HTTP 401 返回，
// 如果只看状态码，401 一律是“鉴权失败”，时间戳过期（50102）这类“结果未知”的码就被当成密钥被拒绝。
// 所以响应体里能解析出 OKX 错误码时，按错误码分类并保留码；限流类（HTTP 429 等）仍以状态码分类为准；
// 5xx 且错误码没有明确含义时保持“结果未知”。
func classify(err error, raw []byte) error {
	if err == nil {
		return nil
	}
	var typed *exchange.Error
	if !errors.As(err, &typed) {
		return &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
	}
	code, message, found := okxErrorBody(raw)
	if !found {
		return typed
	}
	switch typed.Kind {
	case exchange.ErrorRateLimited, exchange.ErrorOrderRateLimited, exchange.ErrorBanned, exchange.ErrorThrottled, exchange.ErrorNotSent:
		typed.Code = code
		return typed
	}
	coded := classifyOKXCode(code, message).(*exchange.Error)
	// 5xx、超时等结果不明的响应：响应体里的错误码（含鉴权类）不能把它变成确定结论，只保留码。
	if (coded.Kind == exchange.ErrorRejected || coded.Kind == exchange.ErrorAuthentication) && typed.Kind == exchange.ErrorTransportUnknown {
		typed.Code = code
		return typed
	}
	coded.HTTPStatus = typed.HTTPStatus
	return coded
}

// okxErrorBody 从非 2xx 响应体里取 OKX 的错误码和说明；不是 OKX 的 JSON 信封时返回 false。
func okxErrorBody(raw []byte) (code, message string, found bool) {
	var envelope struct {
		Code string `json:"code"`
		Msg  string `json:"msg"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Code == "" || envelope.Code == "0" {
		return "", "", false
	}
	return envelope.Code, envelope.Msg, true
}

func classifyOKXCode(code, message string) error {
	kind := exchange.ErrorRejected
	switch code {
	case "50011", "50040", "50061":
		kind = exchange.ErrorOrderRateLimited
	// 鉴权类：API 冻结、环境不符、请求头缺失或错误、签名错误（50014 是“参数不能为空”，不是鉴权）。
	// 50110（IP 不在密钥的白名单里）未在官方文档里逐字核对，按鉴权类处理。
	case "50100", "50101", "50103", "50104", "50105", "50106", "50110", "50111", "50112", "50113", "50114":
		kind = exchange.ErrorAuthentication
	case "51008":
		kind = exchange.ErrorInsufficientBalance
	case "51400", "51401", "51603":
		kind = exchange.ErrorOrderNotFound
	// 结果未知，走查询恢复：服务暂不可用、超时（50004 官方说明不代表成功或失败）、系统繁忙/错误、下单超时，
	// 以及时间戳过期（交易所没有受理，但本地无法确认，与币安 -1021 一致）。50000 是请求体为空，属于拒单。
	// 51016 是客户端订单号重复：原单可能已被受理，走查询认领，不能当拒单。
	case "50001", "50004", "50013", "50026", "51149", "50102", "51016":
		kind = exchange.ErrorTransportUnknown
	}
	if code == "50102" {
		// 时间戳过期：提示检查本机时钟。
		telemetry.Note(telemetry.AttentionClockSkew, "OKX：本机时钟与交易所相差过大，请检查 NTP", time.Now())
	}
	return &exchange.Error{Kind: kind, Code: code, Err: errors.New(message)}
}

func liquidityRole(value string) string {
	switch strings.ToUpper(value) {
	case "M", "MAKER":
		return "MAKER"
	case "T", "TAKER":
		return "TAKER"
	default:
		return ""
	}
}

func decimal(raw string) (shared.Decimal, error) {
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Decimal{}, exchange.Rejected("invalid OKX decimal", err)
	}
	return value, nil
}

func millisString(raw string) time.Time {
	value, _ := strconv.ParseInt(raw, 10, 64)
	if value <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}
