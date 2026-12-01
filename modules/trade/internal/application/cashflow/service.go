// Package cashflow 管理组合账户现金流的查询、手工补录与状态核对。
package cashflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gonanoid "github.com/matoous/go-nanoid/v2"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

var ErrServiceConfig = errors.New("现金流服务未配置")

// Service 提供现金流的只读列表查询、手工补录与状态/备注更新。
type Service struct {
	Store *store.Store
	Now   func() time.Time
	NewID func() string
}

// ListQuery 按单个组合账户或单个标签筛选现金流。
type ListQuery struct {
	SpaceID          string
	LogicalAccountID string
	TagID            string
	Status           string
	FromMS           int64
	ToMS             int64
	Limit            int
}

// CreateManualCommand 是手工补录一笔现金流的请求。
type CreateManualCommand struct {
	SpaceID          string
	LogicalAccountID string
	TradingAccountID string
	Asset            string
	Amount           string
	Value            string
	OccurredAt       int64
	Note             string
}

// UpdateCommand 是更新现金流状态或备注的请求。
type UpdateCommand struct {
	SpaceID    string
	CashflowID string
	Status     *string
	Note       *string
}

func (s *Service) List(ctx context.Context, query ListQuery) ([]store.CashflowRecord, error) {
	if s == nil || s.Store == nil {
		return nil, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(query.SpaceID)
	logicalID := strings.TrimSpace(query.LogicalAccountID)
	tagID := strings.TrimSpace(query.TagID)
	if spaceID == "" {
		return nil, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	if (logicalID == "") == (tagID == "") {
		return nil, fmt.Errorf("%w: logical_account_id 与 tag_id 必须二选一", store.ErrInvalidRecord)
	}
	if query.FromMS < 0 || query.ToMS < 0 || query.Limit < 0 {
		return nil, fmt.Errorf("%w: 时间范围与条数上限不能为负", store.ErrInvalidRecord)
	}
	if query.FromMS > 0 && query.ToMS > 0 && query.FromMS > query.ToMS {
		return nil, fmt.Errorf("%w: 起始时间不能晚于结束时间", store.ErrInvalidRecord)
	}

	ro := s.Store.ReadOnly()
	var accountIDs []string
	if logicalID != "" {
		if _, err := ro.GetLogicalAccount(ctx, spaceID, logicalID); err != nil {
			return nil, err
		}
		accountIDs = []string{logicalID}
	} else {
		if _, err := ro.GetPortfolioTag(ctx, spaceID, tagID); err != nil {
			return nil, err
		}
		members, err := ro.ListPortfolioTagMembers(ctx, spaceID, tagID)
		if err != nil {
			return nil, err
		}
		accountIDs = members
	}

	return ro.ListCashflows(ctx, store.CashflowListQuery{
		SpaceID:           spaceID,
		LogicalAccountIDs: accountIDs,
		Status:            query.Status,
		FromMS:            query.FromMS,
		ToMS:              query.ToMS,
		OrderDesc:         true,
		Limit:             query.Limit,
	})
}

func (s *Service) CreateManual(ctx context.Context, cmd CreateManualCommand) (store.CashflowRecord, error) {
	if s == nil || s.Store == nil {
		return store.CashflowRecord{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(cmd.SpaceID)
	logicalID := strings.TrimSpace(cmd.LogicalAccountID)
	tradingID := strings.TrimSpace(cmd.TradingAccountID)
	if spaceID == "" || logicalID == "" {
		return store.CashflowRecord{}, fmt.Errorf("%w: space_id 与 logical_account_id 不能为空", store.ErrInvalidRecord)
	}
	logical, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalID)
	if err != nil {
		return store.CashflowRecord{}, err
	}
	if tradingID != "" {
		if _, err := s.Store.GetTradingAccount(ctx, spaceID, tradingID); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return store.CashflowRecord{}, fmt.Errorf("%w: 执行账户 %s 不存在", store.ErrInvalidRecord, tradingID)
			}
			return store.CashflowRecord{}, err
		}
	}

	valueDec, err := shared.ParseDecimal(strings.TrimSpace(cmd.Value))
	if err != nil || valueDec.IsZero() {
		return store.CashflowRecord{}, fmt.Errorf("%w: 折算金额必须为非零数字", store.ErrInvalidRecord)
	}
	asset := strings.ToUpper(strings.TrimSpace(cmd.Asset))
	if asset == "" {
		asset = logical.SettlementAsset
	}
	rawAmount := strings.TrimSpace(cmd.Amount)
	var amountDec shared.Decimal
	if rawAmount == "" {
		if !strings.EqualFold(asset, logical.SettlementAsset) {
			return store.CashflowRecord{}, fmt.Errorf("%w: 非结算币现金流必须填写资产数量", store.ErrInvalidRecord)
		}
		amountDec = valueDec
	} else {
		amountDec, err = shared.ParseDecimal(rawAmount)
		if err != nil || amountDec.IsZero() {
			return store.CashflowRecord{}, fmt.Errorf("%w: 资产数量必须为非零数字", store.ErrInvalidRecord)
		}
		if amountDec.IsNegative() != valueDec.IsNegative() {
			return store.CashflowRecord{}, fmt.Errorf("%w: 资产数量与折算金额的正负方向必须一致", store.ErrInvalidRecord)
		}
		if strings.EqualFold(asset, logical.SettlementAsset) && amountDec.Cmp(valueDec) != 0 {
			return store.CashflowRecord{}, fmt.Errorf("%w: 结算币现金流的资产数量必须与折算金额一致", store.ErrInvalidRecord)
		}
	}

	occurredAt := cmd.OccurredAt
	if occurredAt < 0 {
		return store.CashflowRecord{}, fmt.Errorf("%w: 发生时间不能为负", store.ErrInvalidRecord)
	}
	if occurredAt == 0 {
		occurredAt = s.now().UnixMilli()
	}

	cashflowID := s.newID()
	record := store.CashflowRecord{
		SpaceID:          spaceID,
		CashflowID:       cashflowID,
		LogicalAccountID: logicalID,
		TradingAccountID: tradingID,
		Source:           store.CashflowSourceManual,
		Asset:            asset,
		Amount:           amountDec.String(),
		Value:            valueDec.String(),
		ValuationSource:  store.ValuationManualInput,
		OccurredAt:       occurredAt,
		Status:           store.CashflowStatusConfirmed,
		Note:             strings.TrimSpace(cmd.Note),
	}
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.InsertCashflow(record)
	}); err != nil {
		return store.CashflowRecord{}, err
	}
	return s.Store.GetCashflow(ctx, spaceID, cashflowID)
}

func (s *Service) Update(ctx context.Context, cmd UpdateCommand) (store.CashflowRecord, error) {
	if s == nil || s.Store == nil {
		return store.CashflowRecord{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(cmd.SpaceID)
	cashflowID := strings.TrimSpace(cmd.CashflowID)
	if spaceID == "" || cashflowID == "" {
		return store.CashflowRecord{}, fmt.Errorf("%w: space_id 与 cashflow_id 不能为空", store.ErrInvalidRecord)
	}
	if cmd.Status == nil && cmd.Note == nil {
		return store.CashflowRecord{}, fmt.Errorf("%w: 至少需要更新状态或备注之一", store.ErrInvalidRecord)
	}
	var updated store.CashflowRecord
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		var txErr error
		updated, txErr = tx.UpdateCashflow(spaceID, cashflowID, cmd.Status, cmd.Note)
		return txErr
	})
	if err != nil {
		return store.CashflowRecord{}, err
	}
	return updated, nil
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) newID() string {
	if s != nil && s.NewID != nil {
		return s.NewID()
	}
	id, err := gonanoid.New()
	if err != nil {
		panic(fmt.Sprintf("generate cashflow ID: %v", err))
	}
	return id
}
