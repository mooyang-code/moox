package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"gorm.io/gorm"
)

type OrderRecord struct {
	SpaceID          string
	OrderID          string
	TradingAccountID string
	ClientOrderID    string
	ExchangeCloid    string
	ExchangeOrderID  string
	Exchange         string
	MarketType       string
	InstrumentID     string
	ExchangeSymbol   string
	OrderType        string
	TimeInForce      string
	Side             string
	PositionSide     string
	Quantity         string
	LimitPrice       *string
	ReferencePrice   string
	ReferencePriceAt int64
	ReduceOnly       bool
	OwnerType        string
	OwnerID          string
	LogicalAccountID string
	InstanceID       string
	PositionBefore   string
	State            string
	// Attempt 是伪市价单的第几次尝试，从 0 开始。
	Attempt                   int
	FilledQuantity            string
	AveragePrice              string
	ReservedAsset             string
	ReservedQuantity          string
	RemainingReservedQuantity string
	PaperExecutionPrice       *string
	FirstMatchPending         bool
	RejectCode                string
	RejectReason              string
	ExchangeUpdatedAt         int64
	Version                   uint64
	SubmittedAt               int64
	FinishedAt                int64
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

type orderRow struct {
	SpaceID                   string  `gorm:"column:c_space_id"`
	OrderID                   string  `gorm:"column:c_order_id"`
	TradingAccountID          string  `gorm:"column:c_trading_account_id"`
	ClientOrderID             string  `gorm:"column:c_client_order_id"`
	ExchangeCloid             string  `gorm:"column:c_exchange_cloid"`
	ExchangeOrderID           string  `gorm:"column:c_exchange_order_id"`
	Exchange                  string  `gorm:"column:c_exchange"`
	MarketType                string  `gorm:"column:c_market_type"`
	InstrumentID              string  `gorm:"column:c_instrument_id"`
	ExchangeSymbol            string  `gorm:"column:c_exchange_symbol"`
	OrderType                 string  `gorm:"column:c_order_type"`
	TimeInForce               string  `gorm:"column:c_time_in_force"`
	Side                      string  `gorm:"column:c_side"`
	PositionSide              string  `gorm:"column:c_position_side"`
	Quantity                  string  `gorm:"column:c_quantity"`
	LimitPrice                *string `gorm:"column:c_limit_price"`
	ReferencePrice            string  `gorm:"column:c_reference_price"`
	ReferencePriceAt          int64   `gorm:"column:c_reference_price_at"`
	ReduceOnly                bool    `gorm:"column:c_reduce_only"`
	OwnerType                 string  `gorm:"column:c_owner_type"`
	OwnerID                   string  `gorm:"column:c_owner_id"`
	LogicalAccountID          *string `gorm:"column:c_logical_account_id"`
	InstanceID                *string `gorm:"column:c_instance_id"`
	PositionBefore            string  `gorm:"column:c_position_before"`
	State                     string  `gorm:"column:c_state"`
	Attempt                   int     `gorm:"column:c_attempt"`
	FilledQuantity            string  `gorm:"column:c_filled_quantity"`
	AveragePrice              string  `gorm:"column:c_average_price"`
	ReservedAsset             string  `gorm:"column:c_reserved_asset"`
	ReservedQuantity          string  `gorm:"column:c_reserved_quantity"`
	RemainingReservedQuantity string  `gorm:"column:c_remaining_reserved_quantity"`
	PaperExecutionPrice       *string `gorm:"column:c_paper_execution_price"`
	FirstMatchPending         bool    `gorm:"column:c_first_match_pending"`
	RejectCode                string  `gorm:"column:c_reject_code"`
	RejectReason              string  `gorm:"column:c_reject_reason"`
	ExchangeUpdatedAt         int64   `gorm:"column:c_exchange_updated_at"`
	Version                   uint64  `gorm:"column:c_version"`
	SubmittedAt               int64   `gorm:"column:c_submitted_at"`
	FinishedAt                int64   `gorm:"column:c_finished_at"`
	CreatedAt                 int64   `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt                 int64   `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (tx *Tx) CreateOrder(record OrderRecord) error {
	if record.SpaceID == "" || record.OrderID == "" || record.TradingAccountID == "" ||
		record.ClientOrderID == "" || record.ExchangeSymbol == "" ||
		record.OrderType == "" || record.Side == "" ||
		record.Quantity == "" || record.ReferencePrice == "" || record.OwnerType == "" ||
		record.State == "" {
		return fmt.Errorf("%w: incomplete order", ErrInvalidRecord)
	}
	if err := validateOrderOwnership(tx, record); err != nil {
		return err
	}
	identity, err := tx.accountIdentity(record.SpaceID, record.TradingAccountID)
	if err != nil {
		return err
	}
	if err := validateOrDeriveIdentity(&record.Exchange, identity.Exchange, "order Exchange"); err != nil {
		return err
	}
	if err := identity.resolveMarket(&record.MarketType, "order"); err != nil {
		return err
	}
	var instrument InstrumentRecord
	if set, err := tx.instrumentSet(instrumentScope{record.Exchange, identity.Environment, record.MarketType}); err != nil {
		return err
	} else if found, lookupErr := set.symbol(record.ExchangeSymbol); lookupErr == nil {
		instrument = found
	}
	if instrument.InstrumentID == "" {
		instrument.InstrumentID = record.InstrumentID
		if instrument.InstrumentID == "" {
			instrument.InstrumentID = record.ExchangeSymbol
		}
	}
	if record.InstrumentID != "" && record.InstrumentID != instrument.InstrumentID {
		return fmt.Errorf("%w: order instrument ID does not match exchange identity", ErrConflict)
	}
	record.InstrumentID = instrument.InstrumentID
	if err := canonicalizeOrder(&record); err != nil {
		return err
	}
	if record.ExchangeCloid != "" {
		normalized, ok := exchange.NormalizeCloid(record.ExchangeCloid)
		if !ok {
			return fmt.Errorf("%w: invalid exchange cloid", ErrInvalidRecord)
		}
		record.ExchangeCloid = normalized
	}
	if record.Version == 0 {
		record.Version = 1
	}
	createdAtMS := time.Now().UTC().UnixMilli()
	if !record.CreatedAt.IsZero() {
		createdAtMS = record.CreatedAt.UTC().UnixMilli()
	}
	updatedAtMS := createdAtMS
	if !record.UpdatedAt.IsZero() {
		updatedAtMS = record.UpdatedAt.UTC().UnixMilli()
	}
	return writeError(tx.db.Exec(execInsertOrder,
		record.SpaceID, record.OrderID, record.TradingAccountID, record.ClientOrderID, record.ExchangeCloid,
		record.ExchangeOrderID, record.Exchange, record.MarketType, record.InstrumentID, record.ExchangeSymbol,
		record.OrderType, record.TimeInForce, record.Side, record.PositionSide,
		record.Quantity, record.LimitPrice, record.ReferencePrice, record.ReferencePriceAt,
		record.ReduceOnly, record.OwnerType, record.OwnerID,
		nullableString(record.LogicalAccountID), nullableString(record.InstanceID), record.PositionBefore, record.State,
		record.Attempt, record.FilledQuantity, record.AveragePrice,
		record.ReservedAsset, record.ReservedQuantity,
		record.RemainingReservedQuantity, record.PaperExecutionPrice, record.FirstMatchPending,
		record.RejectCode, record.RejectReason, record.ExchangeUpdatedAt, record.Version, record.SubmittedAt, record.FinishedAt,
		createdAtMS, updatedAtMS,
	).Error)
}

func validateOrderOwnership(tx *Tx, record OrderRecord) error {
	var instanceID *string
	if record.InstanceID != "" {
		value := record.InstanceID
		instanceID = &value
	}
	owner := orderdomain.OrderOwner{
		Type:             orderdomain.OwnerType(record.OwnerType),
		OwnerID:          record.OwnerID,
		LogicalAccountID: record.LogicalAccountID,
		InstanceID:       instanceID,
	}
	if err := owner.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	if record.LogicalAccountID == "" {
		return nil
	}
	if _, err := tx.GetLogicalAccount(record.SpaceID, record.LogicalAccountID); err != nil {
		return err
	}
	// 目标单只能由组合当前目标行所属的实例落库：没有目标行、或目标行已换成别的实例的会话，都不落。
	// 订单上只有策略实例（InstanceID）和目标号（OwnerID），会话与目标号的比较在提交前（下单服务的 checkTargetAuthorization）。
	if owner.Type == orderdomain.OwnerTarget {
		current, err := tx.GetCurrentTarget(record.SpaceID, record.LogicalAccountID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err != nil || current.InstanceID != record.InstanceID {
			return fmt.Errorf("%w: TARGET instance is not the current target's instance", ErrConflict)
		}
	}
	var membership int64
	if err := tx.db.Raw(
		queryCountLogicalMember,
		record.SpaceID, record.LogicalAccountID, record.TradingAccountID,
	).Scan(&membership).Error; err != nil {
		return err
	}
	if membership != 1 {
		return fmt.Errorf("%w: order account is not a logical account member", ErrInvalidRecord)
	}
	return nil
}

func (s *Store) GetOrder(
	ctx context.Context,
	spaceID string,
	orderID string,
) (OrderRecord, error) {
	var row orderRow
	err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where("c_space_id = ? AND c_order_id = ?", spaceID, orderID).
		Take(&row).Error
	return orderRecordFromRow(row), err
}

// GetOrderByClientID 按客户端订单号查单：同一个账户里现货和合约的订单号可以相同，所以要带市场。
func (s *Store) GetOrderByClientID(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	market exchange.MarketType,
	clientOrderID string,
) (OrderRecord, error) {
	var row orderRow
	err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where(
			"c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_client_order_id = ?",
			spaceID,
			tradingAccountID,
			market,
			clientOrderID,
		).
		Take(&row).Error
	return orderRecordFromRow(row), err
}

// GetOrderByExchangeCloid 按 Hyperliquid 128-bit cloid 反向查回本地订单（忽略大小写，走 ux_t_trade_orders_exchange_cloid 部分唯一索引）。
// 用于重启恢复及 ErrorTransportUnknown 后按 cloid 对账。
func (s *Store) GetOrderByExchangeCloid(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	exchangeCloid string,
) (OrderRecord, error) {
	normalized, ok := exchange.NormalizeCloid(exchangeCloid)
	if !ok {
		return OrderRecord{}, fmt.Errorf("%w: invalid exchange cloid", ErrInvalidRecord)
	}
	var row orderRow
	err := s.db.WithContext(ctx).Raw(queryOrderByExchangeCloid, spaceID, tradingAccountID, normalized).Take(&row).Error
	return orderRecordFromRow(row), err
}

// GetOrderByExchangeCloid 在事务内按 Hyperliquid cloid 反向查回订单。
func (tx *Tx) GetOrderByExchangeCloid(
	spaceID string,
	tradingAccountID string,
	exchangeCloid string,
) (OrderRecord, error) {
	normalized, ok := exchange.NormalizeCloid(exchangeCloid)
	if !ok {
		return OrderRecord{}, fmt.Errorf("%w: invalid exchange cloid", ErrInvalidRecord)
	}
	var row orderRow
	err := tx.db.Raw(queryOrderByExchangeCloid, spaceID, tradingAccountID, normalized).Take(&row).Error
	return orderRecordFromRow(row), err
}

func (s *Store) GetOrderByExchangeID(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
	exchangeOrderID string,
) (OrderRecord, error) {
	var row orderRow
	err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where(
			"c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_exchange_order_id = ?",
			spaceID,
			tradingAccountID,
			key.Market,
			key.Symbol,
			exchangeOrderID,
		).
		Take(&row).Error
	return orderRecordFromRow(row), err
}

func (s *Store) ListOrdersForAccount(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	terminalSince int64,
) ([]OrderRecord, error) {
	base := func() *gorm.DB {
		return s.db.WithContext(ctx).Table("t_trade_orders").
			Where("c_space_id = ? AND c_trading_account_id = ?", spaceID, tradingAccountID)
	}
	var rows []orderRow
	if terminalSince <= 0 {
		if err := base().Find(&rows).Error; err != nil {
			return nil, err
		}
		return sortedOrderRecords(rows), nil
	}
	// 未结束的和窗口内结束的分两次查，各走一个索引；写成一条 OR 会扫该账户全部历史订单。
	if err := base().Where("c_state IN ?", activeOrderStates).Find(&rows).Error; err != nil {
		return nil, err
	}
	var finished []orderRow
	if err := base().Where("c_finished_at >= ? AND c_state NOT IN ?", terminalSince, activeOrderStates).
		Find(&finished).Error; err != nil {
		return nil, err
	}
	// 两次读不在同一事务里：中间刚结束的订单会两边都读到，保留终态那份。
	seen := make(map[string]struct{}, len(finished))
	for _, row := range finished {
		seen[row.OrderID] = struct{}{}
	}
	for _, row := range rows {
		if _, done := seen[row.OrderID]; !done {
			finished = append(finished, row)
		}
	}
	return sortedOrderRecords(finished), nil
}

// sortedOrderRecords 按订单号排序。排序放在 Go 里做：SQL 里写 ORDER BY c_order_id 会让 SQLite
// 改走主键索引扫描整个空间的订单，而不是用账户和状态索引。
func sortedOrderRecords(rows []orderRow) []OrderRecord {
	records := make([]OrderRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, orderRecordFromRow(row))
	}
	sort.Slice(records, func(i, j int) bool { return records[i].OrderID < records[j].OrderID })
	return records
}

// activeOrderStates 是未结束订单的全部状态。查未结束订单一律写成 c_state IN，
// NOT IN 用不上状态索引，会随历史订单数线性变慢。
var activeOrderStates = []string{
	"PENDING", "SUBMITTING", "SUBMIT_UNKNOWN", "OPEN", "PARTIALLY_FILLED", "CANCELING", "CANCEL_UNKNOWN",
}

// activeOrderStatesJSON 是 activeOrderStates 的 JSON 数组，给 json_each(?) 用。
var activeOrderStatesJSON = func() string {
	raw, _ := json.Marshal(activeOrderStates)
	return string(raw)
}()

// ListActiveOrdersForAccount 只读未结束的订单。状态写成 IN 才能用上 idx_trade_orders_account_state。
func (s *Store) ListActiveOrdersForAccount(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
) ([]OrderRecord, error) {
	var rows []orderRow
	if err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where("c_space_id = ? AND c_trading_account_id = ? AND c_state IN ?", spaceID, tradingAccountID, activeOrderStates).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return sortedOrderRecords(rows), nil
}

// BatchListActiveOrdersForAccounts 批量读取多个执行账户的未结束订单，按账户 ID 分组返回。
func (s *Store) BatchListActiveOrdersForAccounts(
	ctx context.Context,
	spaceID string,
	tradingAccountIDs []string,
) (map[string][]OrderRecord, error) {
	result := make(map[string][]OrderRecord, len(tradingAccountIDs))
	if len(tradingAccountIDs) == 0 {
		return result, nil
	}
	var rows []orderRow
	if err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where("c_space_id = ? AND c_trading_account_id IN ? AND c_state IN ?", spaceID, tradingAccountIDs, activeOrderStates).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	grouped := make(map[string][]orderRow, len(tradingAccountIDs))
	for _, row := range rows {
		grouped[row.TradingAccountID] = append(grouped[row.TradingAccountID], row)
	}
	for accountID, group := range grouped {
		result[accountID] = sortedOrderRecords(group)
	}
	return result, nil
}

// RejectedTargetAccounts 返回本目标在该标的上被交易所拒绝过的执行账户及拒单原因。
// c_submitted_at 为 0 的是本地校验失败，持仓或资金刷新后可以恢复，不计入；
// 零成交结束的 EXPIRED 单同样计入，否则市价单被交易所过期后会循环重下；
// 伪市价单（限价 + IOC）零成交过期是正常的，由尝试次数控制重试，不计入。side 非空时只看这个方向的单。
func (s *Store) RejectedTargetAccounts(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	targetID string,
	instrumentID string,
	side string,
) (map[string]string, error) {
	var rows []struct {
		TradingAccountID string `gorm:"column:c_trading_account_id"`
		RejectReason     string `gorm:"column:c_reject_reason"`
	}
	if err := s.db.WithContext(ctx).Raw(sqlRejectedTargetAccounts, spaceID, logicalAccountID, targetID, instrumentID, side, side).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	rejected := make(map[string]string, len(rows))
	for _, row := range rows {
		reason := row.RejectReason
		if reason == "" {
			reason = "交易所未受理订单"
		}
		rejected[row.TradingAccountID] = reason
	}
	return rejected, nil
}

// sqlRejectedTargetAccounts 取同一目标、同一标的被交易所拒绝或零成交过期的子单。c_submitted_at 前面的 + 让查询走
// idx_trade_orders_logical_owner_state，不走 idx_trade_orders_target_hourly（见 sqlTargetChildOrders）。
const sqlRejectedTargetAccounts = `
	SELECT c_trading_account_id, c_reject_reason
	FROM t_trade_orders
	WHERE c_space_id = ? AND c_logical_account_id = ? AND c_owner_type = 'TARGET' AND c_owner_id = ?
		AND c_instrument_id = ? AND +c_submitted_at > 0
		AND (c_state = 'REJECTED' OR (c_state = 'EXPIRED' AND c_filled_quantity = '0'
			AND NOT (c_order_type = 'LIMIT' AND c_time_in_force = 'IOC')))
		AND (? = '' OR c_side = ?)`

// RecentFilledOrdersForLane 返回这个账户在这个标的上 since（毫秒）之后结束且有成交的订单，
// 不分来源，最近的在前。用于判断持仓是否反映了已成交的目标子单。
func (s *Store) RecentFilledOrdersForLane(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
	since int64,
) ([]OrderRecord, error) {
	var rows []orderRow
	if err := s.db.WithContext(ctx).Table("t_trade_orders").
		Where(`c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
			AND c_finished_at > ? AND c_filled_quantity <> '0'`,
			spaceID, tradingAccountID, key.Market, key.Symbol, since).
		// 同一毫秒结束的订单按写入顺序：订单号是随机的，不能用来排先后。
		Order("c_finished_at DESC, rowid DESC").
		Limit(50).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]OrderRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, orderRecordFromRow(row))
	}
	return records, nil
}

// TargetChildOrder 是同一目标、同一执行账户、同一标的已发出的一笔子单摘要。
type TargetChildOrder struct {
	TradingAccountID string `gorm:"column:c_trading_account_id"`
	Side             string `gorm:"column:c_side"`
	OrderType        string `gorm:"column:c_order_type"`
	TimeInForce      string `gorm:"column:c_time_in_force"`
	State            string `gorm:"column:c_state"`
	Quantity         string `gorm:"column:c_quantity"`
	FilledQuantity   string `gorm:"column:c_filled_quantity"`
	Attempt          int    `gorm:"column:c_attempt"`
	// ExchangeOrderID 为空表示交易所从没确认收到这笔单（例如查无此单退回待提交、随后丢弃）。
	ExchangeOrderID string `gorm:"column:c_exchange_order_id"`
	RejectCode      string `gorm:"column:c_reject_code"`
	RejectReason    string `gorm:"column:c_reject_reason"`
}

// sqlTargetChildOrders 取同一目标、同一标的提交过的子单。c_submitted_at 前面的 + 让 SQLite 不拿它挑索引：
// 否则规划器会选 idx_trade_orders_target_hourly（只按组合和提交时间），扫遍组合里所有目标的子单；
// 走 idx_trade_orders_logical_owner_state 只扫这一份目标的子单。
const sqlTargetChildOrders = `
	SELECT c_trading_account_id, c_side, c_order_type, c_time_in_force, c_state, c_quantity, c_filled_quantity, c_attempt,
		c_exchange_order_id, c_reject_code, c_reject_reason
	FROM t_trade_orders
	WHERE c_space_id = ? AND c_logical_account_id = ? AND c_owner_type = 'TARGET' AND c_owner_id = ?
		AND c_instrument_id = ? AND +c_submitted_at > 0
	ORDER BY +c_submitted_at, c_order_id`

// TargetChildOrders 返回同一目标、同一标的已发出的子单（提交过的，所有执行账户），按提交先后排序。
// 伪市价单的尝试次数按（目标，标的）统计，反向熔断和拆单随机化的种子按执行账户统计，都从这里算。
func (s *Store) TargetChildOrders(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	targetID string,
	instrumentID string,
) ([]TargetChildOrder, error) {
	var orders []TargetChildOrder
	if err := s.db.WithContext(ctx).Raw(sqlTargetChildOrders, spaceID, logicalAccountID, targetID, instrumentID).
		Scan(&orders).Error; err != nil {
		return nil, err
	}
	return orders, nil
}

// sqlTargetEndedRestingInstruments 取一份目标里不能再挂单的标的：挂过单、挂单已经结束（被撤、过期、被拒）的，以及已经吃过单的
// （市价、IOC，不论成交多少）——建仓吃单成交一部分之后持仓不再是 0，剩下的不能因此当成加仓去挂单。挂单全部成交的不算，后面的片可以接着挂。
// 从没发出去的单（查无此单退回待提交后丢弃，没有交易所单号）不算。c_submitted_at 前面的 + 让查询走
// idx_trade_orders_logical_owner_state，不走 idx_trade_orders_target_hourly（见 sqlTargetChildOrders）。
const sqlTargetEndedRestingInstruments = `
	SELECT DISTINCT c_instrument_id
	FROM t_trade_orders
	WHERE c_space_id = ? AND c_logical_account_id = ? AND c_owner_type = 'TARGET' AND c_owner_id = ?
		AND (c_state IN ('CANCELED', 'PARTIALLY_CANCELED', 'EXPIRED', 'REJECTED')
			OR (c_state = 'FILLED' AND NOT (c_order_type = 'LIMIT' AND c_time_in_force = 'GTC')))
		AND +c_submitted_at > 0 AND c_exchange_order_id <> ''`

// TargetEndedRestingInstruments 返回这份目标里挂单已经结束的标的（内部标的 ID）：执行器不再在这些标的上挂单，改吃单，
// 否则挂单到期撤掉后下一轮又挂上，撤了重挂一直循环。
func (s *Store) TargetEndedRestingInstruments(ctx context.Context, spaceID, logicalAccountID, targetID string) (map[string]struct{}, error) {
	var instrumentIDs []string
	if err := s.db.WithContext(ctx).Raw(sqlTargetEndedRestingInstruments, spaceID, logicalAccountID, targetID).
		Scan(&instrumentIDs).Error; err != nil {
		return nil, err
	}
	result := make(map[string]struct{}, len(instrumentIDs))
	for _, instrumentID := range instrumentIDs {
		result[instrumentID] = struct{}{}
	}
	return result, nil
}

// SubmittedTargetOrder 是单币每小时上限汇总用的订单摘要。
type SubmittedTargetOrder struct {
	InstrumentID   string `gorm:"column:c_instrument_id"`
	State          string `gorm:"column:c_state"`
	Quantity       string `gorm:"column:c_quantity"`
	FilledQuantity string `gorm:"column:c_filled_quantity"`
	ReferencePrice string `gorm:"column:c_reference_price"`
	AveragePrice   string `gorm:"column:c_average_price"`
}

// ListSubmittedTargetOrders 列出组合在 [from, to)（毫秒）内提交过的目标子单，不含被拒绝的和只在本地丢弃的（没提交过）。
// 单币每小时上限从这里汇总，不另建表。
func (s *Store) ListSubmittedTargetOrders(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	from int64,
	to int64,
) ([]SubmittedTargetOrder, error) {
	var rows []SubmittedTargetOrder
	err := s.db.WithContext(ctx).Table("t_trade_orders").
		Select("c_instrument_id, c_state, c_quantity, c_filled_quantity, c_reference_price, c_average_price").
		Where(`c_space_id = ? AND c_logical_account_id = ? AND c_owner_type = 'TARGET'
			AND c_submitted_at >= ? AND c_submitted_at < ? AND c_state <> 'REJECTED'`,
			spaceID, logicalAccountID, from, to).
		Scan(&rows).Error
	return rows, err
}

// ListOrdersForLane 列出账户在某个标的上的订单；ownerType、ownerID 非空时在 SQL 层直接过滤，
// 避免拉回全量历史订单再在内存筛选。
func (s *Store) ListOrdersForLane(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
	ownerType string,
	ownerID string,
) ([]OrderRecord, error) {
	db := s.db.WithContext(ctx).Table("t_trade_orders").
		Where(
			"c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?",
			spaceID,
			tradingAccountID,
			key.Market,
			key.Symbol,
		)
	if ownerType != "" {
		db = db.Where("c_owner_type = ?", ownerType)
	}
	if ownerID != "" {
		db = db.Where("c_owner_id = ?", ownerID)
	}
	var rows []orderRow
	if err := db.Find(&rows).Error; err != nil {
		return nil, err
	}
	return sortedOrderRecords(rows), nil
}

type OrderQuery struct {
	LogicalAccountID string
	TradingAccountID string
	InstrumentID     string
	// Market 与 ExchangeSymbol 一起过滤；只给 ExchangeSymbol 不给 Market 会把同名的现货和合约混在一起。
	Market         string
	ExchangeSymbol string
	State          string
	// OwnerType 按订单来源过滤：TARGET、OPERATOR、EXTERNAL、SYSTEM；为空不过滤。
	OwnerType string
	OnlyOpen  bool
	StartTime int64
	EndTime   int64
	Offset    int
	Limit     int
}

func (s *Store) ListOrders(ctx context.Context, spaceID string, query OrderQuery) ([]OrderRecord, int64, error) {
	if query.ExchangeSymbol != "" && query.Market == "" {
		return nil, 0, fmt.Errorf("%w: 按交易所代码查询必须同时给市场", ErrInvalidRecord)
	}
	// 按组合查未结束订单是目标执行里的高频查询，结果只有几行到几十行：指定走状态索引。
	// 不指定时 SQLite 为了省掉排序会沿 idx_trade_orders_logical_created 把组合的全部历史订单读一遍，
	// 带来源条件时又会改走来源索引读完该来源的全部订单，都随历史订单数变慢。
	table := "t_trade_orders"
	if query.OnlyOpen && query.LogicalAccountID != "" {
		table = "t_trade_orders INDEXED BY idx_trade_orders_logical_state"
	}
	db := s.db.WithContext(ctx).Table(table).Where("c_space_id = ?", spaceID)
	if query.LogicalAccountID != "" {
		db = db.Where("c_logical_account_id = ?", query.LogicalAccountID)
	}
	if query.TradingAccountID != "" {
		db = db.Where("c_trading_account_id = ?", query.TradingAccountID)
	}
	if query.InstrumentID != "" {
		db = db.Where("c_instrument_id = ?", query.InstrumentID)
	}
	if query.Market != "" {
		db = db.Where("c_market_type = ?", query.Market)
	}
	if query.ExchangeSymbol != "" {
		db = db.Where("c_exchange_symbol = ?", query.ExchangeSymbol)
	}
	if query.State != "" {
		db = db.Where("c_state = ?", query.State)
	}
	if query.OwnerType != "" {
		db = db.Where("c_owner_type = ?", query.OwnerType)
	}
	if query.OnlyOpen {
		db = db.Where("c_state IN ?", activeOrderStates)
	}
	if query.StartTime > 0 {
		db = db.Where("c_ctime >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		db = db.Where("c_ctime <= ?", query.EndTime)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []orderRow
	if err := db.Order("c_ctime DESC, c_order_id DESC").
		Offset(query.Offset).Limit(query.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	records := make([]OrderRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, orderRecordFromRow(row))
	}
	return records, total, nil
}

func (tx *Tx) GetOrder(spaceID string, orderID string) (OrderRecord, error) {
	var row orderRow
	result := tx.db.Raw(queryOrderByID, spaceID, orderID).Scan(&row)
	if result.Error != nil {
		return OrderRecord{}, result.Error
	}
	if result.RowsAffected != 1 {
		return OrderRecord{}, fmt.Errorf("%w: order not found", ErrInvalidRecord)
	}
	return orderRecordFromRow(row), nil
}

func (tx *Tx) FindOrderForFill(
	spaceID string,
	tradingAccountID string,
	clientOrderID string,
	exchangeOrderID string,
	key exchange.SymbolKey,
) (OrderRecord, error) {
	if spaceID == "" || tradingAccountID == "" || !key.Valid() ||
		(clientOrderID == "" && exchangeOrderID == "") {
		return OrderRecord{}, fmt.Errorf("%w: incomplete Fill order identity", ErrInvalidRecord)
	}
	normalizedCloid, isCloid := exchange.NormalizeCloid(clientOrderID)
	if isCloid {
		// 优先按部分唯一索引 ux_t_trade_orders_exchange_cloid 点查，保持 O(log N) 查询计划。
		rec, err := tx.GetOrderByExchangeCloid(spaceID, tradingAccountID, normalizedCloid)
		if err == nil {
			if rec.MarketType == string(key.Market) && rec.ExchangeSymbol == key.Symbol {
				if exchangeOrderID != "" && rec.ExchangeOrderID != "" &&
					rec.ExchangeOrderID != exchangeOrderID {
					return OrderRecord{}, fmt.Errorf("%w: conflicting Fill Exchange order ID", ErrConflict)
				}
				return rec, nil
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return OrderRecord{}, err
		}
	}
	var row orderRow
	query, args := queryOrderForFillByExchangeID, []any{spaceID, tradingAccountID, key.Market, key.Symbol, exchangeOrderID}
	switch {
	case clientOrderID != "" && exchangeOrderID != "":
		query, args = queryOrderForFillByEither, []any{spaceID, tradingAccountID, key.Market, key.Symbol, clientOrderID, exchangeOrderID}
	case clientOrderID != "":
		query, args = queryOrderForFillByClientID, []any{spaceID, tradingAccountID, key.Market, key.Symbol, clientOrderID}
	}
	result := tx.db.Raw(query, args...).Scan(&row)
	if result.Error != nil {
		return OrderRecord{}, result.Error
	}
	if result.RowsAffected != 1 {
		return OrderRecord{}, fmt.Errorf("%w: Fill order not found", ErrInvalidRecord)
	}
	if clientOrderID != "" && row.ClientOrderID != clientOrderID &&
		!(isCloid && row.ExchangeCloid == normalizedCloid) {
		return OrderRecord{}, fmt.Errorf("%w: conflicting Fill client order ID", ErrConflict)
	}
	if exchangeOrderID != "" && row.ExchangeOrderID != "" &&
		row.ExchangeOrderID != exchangeOrderID {
		return OrderRecord{}, fmt.Errorf("%w: conflicting Fill Exchange order ID", ErrConflict)
	}
	return orderRecordFromRow(row), nil
}

// 成交找订单：按客户端订单号、交易所订单号或组合匹配，整句常量。
const (
	queryOrderForFillByEither = `SELECT * FROM t_trade_orders
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
		AND (c_client_order_id = ? OR c_exchange_order_id = ?)`
	queryOrderForFillByClientID = `SELECT * FROM t_trade_orders
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
		AND c_client_order_id = ?`
	queryOrderForFillByExchangeID = `SELECT * FROM t_trade_orders
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
		AND c_exchange_order_id = ?`
)

// UpdatePendingOrderReference must share the transaction with the following
// versioned order update, so a refreshed quote and reservation commit together.
func (tx *Tx) UpdatePendingOrderReference(record OrderRecord, expectedVersion uint64) error {
	price, err := shared.ParseDecimal(record.ReferencePrice)
	if err != nil || price.Cmp(shared.Zero()) <= 0 || record.ReferencePriceAt <= 0 {
		return fmt.Errorf("%w: invalid order reference", ErrInvalidRecord)
	}
	if record.PaperExecutionPrice != nil {
		paperPrice, err := shared.ParseDecimal(*record.PaperExecutionPrice)
		if err != nil || paperPrice.Cmp(shared.Zero()) <= 0 {
			return fmt.Errorf("%w: invalid paper execution price", ErrInvalidRecord)
		}
	}
	result := tx.db.Exec(execUpdatePendingOrderReference,
		price.String(), record.ReferencePriceAt, record.PaperExecutionPrice, record.SpaceID, record.OrderID, expectedVersion)
	if result.Error != nil {
		return writeError(result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func (tx *Tx) UpdateOrder(record OrderRecord, expectedVersion uint64) error {
	if record.SpaceID == "" || record.OrderID == "" || record.Version != expectedVersion+1 {
		return fmt.Errorf("%w: invalid order update", ErrInvalidRecord)
	}
	if record.State == "" {
		return fmt.Errorf("%w: empty order state", ErrInvalidRecord)
	}
	quantity, err := shared.ParseDecimal(record.Quantity)
	if err != nil || quantity.Cmp(shared.Zero()) <= 0 {
		return fmt.Errorf("%w: invalid order quantity", ErrInvalidRecord)
	}
	for label, value := range map[string]*string{
		"filled quantity":             &record.FilledQuantity,
		"average price":               &record.AveragePrice,
		"reserved quantity":           &record.ReservedQuantity,
		"remaining reserved quantity": &record.RemainingReservedQuantity,
	} {
		canonical, canonicalErr := canonicalDefaultZero(*value, label, decimalNonNegative)
		if canonicalErr != nil {
			return canonicalErr
		}
		*value = canonical
	}
	filled, _ := shared.ParseDecimal(record.FilledQuantity)
	reserved, _ := shared.ParseDecimal(record.ReservedQuantity)
	remaining, _ := shared.ParseDecimal(record.RemainingReservedQuantity)
	if filled.Cmp(quantity) > 0 || remaining.Cmp(reserved) > 0 {
		return fmt.Errorf("%w: inconsistent order quantities", ErrInvalidRecord)
	}
	if record.ExchangeCloid != "" {
		normalized, ok := exchange.NormalizeCloid(record.ExchangeCloid)
		if !ok {
			return fmt.Errorf("%w: invalid exchange cloid", ErrInvalidRecord)
		}
		record.ExchangeCloid = normalized
	}
	result := tx.db.Exec(execUpdateOrderVersioned,
		record.ExchangeOrderID, record.State, record.Attempt, record.Quantity, record.FilledQuantity,
		record.AveragePrice, record.ReduceOnly, record.ReservedAsset,
		record.ReservedQuantity, record.RemainingReservedQuantity,
		record.RejectCode, record.RejectReason, record.ExchangeUpdatedAt, record.Version,
		record.SubmittedAt, record.FinishedAt, record.ExchangeCloid,
		record.SpaceID, record.OrderID, expectedVersion,
		record.ExchangeCloid, record.ExchangeCloid,
	)
	if result.Error != nil {
		return writeError(result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("%w: stale order version or conflicting exchange cloid", ErrConflict)
	}
	return nil
}

func orderRecordFromRow(row orderRow) OrderRecord {
	return OrderRecord{
		SpaceID: row.SpaceID, OrderID: row.OrderID,
		TradingAccountID: row.TradingAccountID, ClientOrderID: row.ClientOrderID,
		ExchangeCloid: row.ExchangeCloid, ExchangeOrderID: row.ExchangeOrderID, Exchange: row.Exchange,
		MarketType: row.MarketType, InstrumentID: row.InstrumentID, ExchangeSymbol: row.ExchangeSymbol, OrderType: row.OrderType,
		TimeInForce: row.TimeInForce, Side: row.Side, PositionSide: row.PositionSide,
		Quantity: row.Quantity, LimitPrice: row.LimitPrice,
		ReferencePrice: row.ReferencePrice, ReferencePriceAt: row.ReferencePriceAt,
		ReduceOnly: row.ReduceOnly, OwnerType: row.OwnerType, OwnerID: row.OwnerID,
		LogicalAccountID: valueOrEmpty(row.LogicalAccountID),
		InstanceID:       valueOrEmpty(row.InstanceID), PositionBefore: row.PositionBefore, State: row.State,
		Attempt:        row.Attempt,
		FilledQuantity: row.FilledQuantity, AveragePrice: row.AveragePrice,
		ReservedAsset: row.ReservedAsset, ReservedQuantity: row.ReservedQuantity,
		RemainingReservedQuantity: row.RemainingReservedQuantity,
		PaperExecutionPrice:       row.PaperExecutionPrice, FirstMatchPending: row.FirstMatchPending,
		RejectCode: row.RejectCode, RejectReason: row.RejectReason, ExchangeUpdatedAt: row.ExchangeUpdatedAt,
		Version:     row.Version,
		SubmittedAt: row.SubmittedAt, FinishedAt: row.FinishedAt,
		CreatedAt: unixMilliTime(row.CreatedAt), UpdatedAt: unixMilliTime(row.UpdatedAt),
	}
}

func canonicalizeOrder(record *OrderRecord) error {
	var err error
	record.Quantity, err = canonicalDecimal(record.Quantity, "order quantity", decimalPositive)
	if err != nil {
		return err
	}
	record.ReferencePrice, err = canonicalDecimal(
		record.ReferencePrice,
		"order reference price",
		decimalPositive,
	)
	if err != nil {
		return err
	}
	if record.LimitPrice != nil {
		value, err := canonicalDecimal(*record.LimitPrice, "order limit price", decimalPositive)
		if err != nil {
			return err
		}
		record.LimitPrice = &value
	}
	if record.OrderType == "LIMIT" && record.LimitPrice == nil {
		return fmt.Errorf("%w: LIMIT order price", ErrInvalidRecord)
	}
	if record.OrderType == "MARKET" && record.LimitPrice != nil {
		return fmt.Errorf("%w: MARKET order price", ErrInvalidRecord)
	}
	for _, field := range []struct {
		value *string
		label string
	}{
		{&record.FilledQuantity, "filled quantity"},
		{&record.AveragePrice, "average price"},
		{&record.ReservedQuantity, "reserved quantity"},
		{&record.RemainingReservedQuantity, "remaining reserved quantity"},
	} {
		*field.value, err = canonicalDefaultZero(*field.value, field.label, decimalNonNegative)
		if err != nil {
			return err
		}
	}
	if decimalGreater(record.FilledQuantity, record.Quantity) ||
		decimalGreater(record.RemainingReservedQuantity, record.ReservedQuantity) {
		return fmt.Errorf("%w: inconsistent order totals", ErrInvalidRecord)
	}
	return nil
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	// 新建订单。
	execInsertOrder = `INSERT INTO t_trade_orders (
			c_space_id, c_order_id, c_trading_account_id, c_client_order_id, c_exchange_cloid,
			c_exchange_order_id, c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_order_type,
			c_time_in_force, c_side, c_position_side, c_quantity, c_limit_price,
			c_reference_price, c_reference_price_at, c_reduce_only, c_owner_type,
			c_owner_id, c_logical_account_id, c_instance_id, c_position_before,
			c_state, c_attempt, c_filled_quantity, c_average_price,
			c_reserved_asset, c_reserved_quantity, c_remaining_reserved_quantity,
			c_paper_execution_price, c_first_match_pending, c_reject_code, c_reject_reason,
			c_exchange_updated_at, c_version, c_submitted_at, c_finished_at, c_ctime, c_mtime
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	// 按版本号更新订单；已落库的 c_exchange_cloid 不可被清空或覆写成不同值（传入空串保留原值，空列允许回填，传入不同非空值返回冲突）。
	execUpdateOrderVersioned = `UPDATE t_trade_orders
		SET c_exchange_order_id = ?, c_state = ?, c_attempt = ?, c_quantity = ?, c_filled_quantity = ?,
			c_average_price = ?, c_reduce_only = ?, c_reserved_asset = ?,
			c_reserved_quantity = ?, c_remaining_reserved_quantity = ?,
			c_reject_code = ?, c_reject_reason = ?, c_exchange_updated_at = ?, c_version = ?,
			c_submitted_at = ?, c_finished_at = ?,
			c_exchange_cloid = CASE WHEN c_exchange_cloid = '' THEN ? ELSE c_exchange_cloid END,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_order_id = ? AND c_version = ?
			AND (? = '' OR c_exchange_cloid = '' OR c_exchange_cloid = ?)`
	queryCountLogicalMember = `SELECT COUNT(*) FROM t_logical_account_members
		WHERE c_space_id = ? AND c_logical_account_id = ? AND c_trading_account_id = ?`
	queryOrderByID = `SELECT * FROM t_trade_orders
		WHERE c_space_id = ? AND c_order_id = ?`
	queryOrderByExchangeCloid = `SELECT * FROM t_trade_orders
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_exchange_cloid = ? AND c_exchange_cloid <> ''`
	execUpdatePendingOrderReference = `UPDATE t_trade_orders SET c_reference_price = ?, c_reference_price_at = ?, c_paper_execution_price = ?
		WHERE c_space_id = ? AND c_order_id = ? AND c_version = ? AND c_state = 'PENDING' AND c_submitted_at = 0`
	queryOrderIdentity = `SELECT c_trading_account_id, c_exchange_order_id, c_exchange, c_market_type,
			c_instrument_id, c_exchange_symbol, c_side, c_position_side, c_logical_account_id, c_owner_type
		FROM t_trade_orders
		WHERE c_space_id = ? AND c_order_id = ?`
)
