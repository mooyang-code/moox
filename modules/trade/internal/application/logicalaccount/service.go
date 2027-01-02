package logicalaccount

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	gonanoid "github.com/matoous/go-nanoid/v2"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/ordersettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/barclock"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

var (
	ErrServiceConfig    = errors.New("组合账户服务未配置")
	ErrAdoptionRequired = errors.New("执行账户上已有持仓或挂单，加入组合需要确认接管这些已有仓位")
	// ErrMemberHasExposure 是以停用状态加入组合、或停用已有成员时，执行账户上还有挂单、持仓或受管的现货资产
	// （与移出成员同一口径：非受管资产与卖不掉的零头不算）。
	ErrMemberHasExposure = errors.New("执行账户上还有挂单、持仓或受管的现货资产，不能以停用状态加入组合，也不能停用成员，请先撤单、平仓")
	// ErrRemovalHasExposure 是移出成员时，执行账户上还有挂单、持仓或受管的现货资产（非受管资产与卖不掉的零头不算）。
	ErrRemovalHasExposure = errors.New("执行账户上还有挂单、持仓或受管的现货资产，不能移出组合，请先撤单、平仓后再移出")
	// ErrMemberNotSynced 是加入、停用或移出成员时执行账户未就绪或快照过期，持仓核对不了。
	ErrMemberNotSynced = errors.New("执行账户还没同步完成，稍后再试")
	ErrNotReady        = errors.New("组合账户还没准备好，暂时不能恢复自动执行")
)

type AddMemberCommand struct {
	SpaceID               string
	LogicalAccountID      string
	TradingAccountID      string
	Enabled               bool
	Priority              int
	AdoptExistingExposure bool
}

type Readiness struct {
	Ready   bool
	Reasons []string
}

type Service struct {
	Store  *store.Store
	Syncer AccountSyncer
	// Equity 用于成员变更与资金设置变更前后的组合受管权益估值（事务外执行）；为空时自动按 Store 构造默认估值器。
	Equity EquityEvaluator
	// Prices 用于判断现货零头的最小名义金额；为空时只比较最小数量。
	Prices         targetapp.PriceSource
	Now            func() time.Time
	NewCashflowID  func() string
	MaxSnapshotAge time.Duration
	// OnFundSettingsChanged 在资金设置保存后调用，通知资金维护任务重新检查；为空时不通知。
	OnFundSettingsChanged func(spaceID, logicalAccountID string)
	// WakeTarget 在关闭策略会话（CloseTargetSession）提交之后唤醒这个组合的执行器，接法同事件消费者的 WakeTarget；为空时不唤醒（测试用）。
	WakeTarget func(spaceID, logicalAccountID string)
}

// EquityEvaluator 用冻结的成员余额快照与报价成对估算结构性变更前后的组合受管权益。
type EquityEvaluator interface {
	EvaluateLogicalAccountChange(
		ctx context.Context,
		req equityapp.ChangeValuationRequest,
	) (equityapp.LogicalValuation, equityapp.LogicalValuation, error)
}

type AccountSyncer interface {
	SyncAccount(context.Context, string) error
}

func (s *Service) Create(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	name string,
	environment exchange.AccountEnvironment,
	settlementAsset string,
	controlMode string,
) (store.LogicalAccountRecord, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, ErrServiceConfig
	}
	trimmedName := strings.TrimSpace(name)
	normalizedAsset := strings.ToUpper(strings.TrimSpace(settlementAsset))
	mode := store.ControlMode(strings.TrimSpace(controlMode))
	if mode == "" {
		mode = store.ControlStrategy
	}
	var pauseSource store.PauseSource
	var pauseReason string
	if mode == store.ControlStrategy {
		pauseSource = store.PauseSourceUser
		pauseReason = store.DefaultPauseReason
	}
	if err := store.ValidateLogicalAccountConfig(
		spaceID, logicalAccountID, trimmedName, environment, normalizedAsset, mode, string(pauseSource), pauseReason, "",
	); err != nil {
		return store.LogicalAccountRecord{}, err
	}
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			ControlMode:      string(mode),
			SpaceID:          spaceID,
			LogicalAccountID: logicalAccountID,
			Name:             trimmedName,
			Environment:      string(environment),
			SettlementAsset:  normalizedAsset,
			PauseSource:      pauseSource,
			PauseReason:      pauseReason,
		})
	})
	if err != nil {
		return store.LogicalAccountRecord{}, err
	}
	return s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
}

func (s *Service) UpdateName(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	name string,
) (store.LogicalAccountRecord, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, ErrServiceConfig
	}
	if strings.TrimSpace(name) == "" {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: 名称不能为空", store.ErrInvalidRecord)
	}
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return store.LogicalAccountRecord{}, lockErr
	}
	defer unlock()
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.SetLogicalAccountName(
			spaceID,
			logicalAccountID,
			strings.TrimSpace(name),
		)
	})
	if err != nil {
		return store.LogicalAccountRecord{}, err
	}
	return s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
}

// UpdateOrderSettings 校验并保存下单设置。每次收敛都读最新设置，保存后对之后的收敛立即生效。
func (s *Service) UpdateOrderSettings(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	document ordersettings.Document,
) (store.LogicalAccountRecord, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, ErrServiceConfig
	}
	canonical, err := document.Canonical()
	if err != nil {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: %v", store.ErrInvalidRecord, err)
	}
	// 市价单不经过涨跌停、价格笼子和港股价位表的对齐，股票组合不能用。
	if document.OrderMode == string(ordersettings.OrderModeMarket) && stockSpace(spaceID) {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: 股票组合不支持市价单，请用伪市价单（限价 IOC）", store.ErrInvalidRecord)
	}
	return s.saveSettings(ctx, spaceID, logicalAccountID, func(tx *store.Tx) error {
		return tx.SetLogicalAccountOrderSettings(spaceID, logicalAccountID, canonical)
	})
}

// stockSpace 报告空间是不是股票市场（按交易日历的时段开收盘）。
func stockSpace(spaceID string) bool {
	market, err := barclock.MarketFor(spaceID)
	return err == nil && market.Alignment == barclock.AlignmentSession
}

// UpdateFundSettings 校验并保存资金设置，并在受管权益因设置变化而改变时于同一事务内记录现金流与刷新当前分钟桶权益点。
func (s *Service) UpdateFundSettings(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	document fundsettings.Document,
) (store.LogicalAccountRecord, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, ErrServiceConfig
	}
	// 结算币在组合创建后不变，先读出来给校验用（稳定币必须含它、保证金币和底仓不能写它）。
	current, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, err
	}
	parsed, canonical, err := fundsettings.ParseDocumentForWrite(document, current.SettlementAsset)
	if err != nil {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: %v", store.ErrInvalidRecord, err)
	}
	maintenance := parsed.BNBDiscount || parsed.BNBReserveEnabled() || parsed.DustConvert || len(parsed.StablecoinTargets) > 0

	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return store.LogicalAccountRecord{}, lockErr
	}
	defer unlock()

	existing, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, err
	}
	if existing.ExecutionMode() == string(exchange.ExecutionModePaper) && maintenance {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: 模拟盘组合不支持 BNB 抵扣、BNB 保留、小额兑换和稳定币保证金（只对实盘生效）", store.ErrInvalidRecord)
	}
	if maintenance {
		if err := s.requireBinanceMembers(ctx, spaceID, logicalAccountID); err != nil {
			return store.LogicalAccountRecord{}, err
		}
	}

	// 事务外估值：仅当组合存在启用成员、旧设置可读、且本次修改影响了受管权益口径时才成对估值；差额为 0 时不记现金流。
	enabledMembers, err := s.Store.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, false)
	if err != nil {
		return store.LogicalAccountRecord{}, err
	}
	var (
		recordChange bool
		beforeVal    equityapp.LogicalValuation
		afterVal     equityapp.LogicalValuation
	)
	if len(enabledMembers) > 0 {
		oldSettings, resolveErr := s.Store.ResolveFundSettings(existing)
		if resolveErr != nil {
			log.WarnContextf(ctx, "组合 %s 旧资金设置不可解析，本次更新跳过结构性现金流估算：%v", logicalAccountID, resolveErr)
		} else if !fundSettingsEquityImpactEqual(oldSettings, parsed) {
			memberIDs := memberTradingAccountIDs(enabledMembers)
			var evalErr error
			beforeVal, afterVal, evalErr = s.equityEvaluator().EvaluateLogicalAccountChange(ctx, equityapp.ChangeValuationRequest{
				SpaceID:               spaceID,
				LogicalAccountID:      logicalAccountID,
				BeforeMemberIDs:       memberIDs,
				BeforeSettings:        oldSettings,
				AfterMemberIDs:        memberIDs,
				AfterSettings:         parsed,
				AllowDegradedFallback: false,
			})
			if evalErr != nil {
				return store.LogicalAccountRecord{}, evalErr
			}
			if !afterVal.Equity.Sub(beforeVal.Equity).IsZero() {
				recordChange = true
			}
		}
	}

	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.SetLogicalAccountFundSettings(spaceID, logicalAccountID, canonical); err != nil {
			return err
		}
		if !recordChange {
			return nil
		}
		// 事务写锁内取时间，确保此前已提交的任意权益采样桶都不晚于本次刷新桶。
		return s.writeStructuralCashflowAndPoint(
			tx, existing, "", store.CashflowSourceSettingsAdjust,
			beforeVal, afterVal, true, s.now(),
		)
	}); err != nil {
		return store.LogicalAccountRecord{}, err
	}

	record, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err == nil && s.OnFundSettingsChanged != nil {
		s.OnFundSettingsChanged(spaceID, logicalAccountID)
	}
	return record, err
}

// requireBinanceMembers 要求组合的全部成员（含停用成员）都是币安账户：BNB 抵扣、BNB 保留、小额兑 BNB、稳定币调平都是币安的功能。
func (s *Service) requireBinanceMembers(ctx context.Context, spaceID, logicalAccountID string) error {
	members, err := s.Store.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, true)
	if err != nil {
		return err
	}
	for _, member := range members {
		account, err := s.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return err
		}
		if account.Exchange != string(exchange.ExchangeBinance) {
			return fmt.Errorf("%w: 成员 %s 不是币安账户，BNB 抵扣、BNB 保留、小额兑换和稳定币保证金只适用于币安", store.ErrInvalidRecord, accountLabel(account))
		}
	}
	return nil
}

// checkMemberAgainstFundSettings 加成员（或改成员）时复查资金设置：组合已经开了 BNB 项或稳定币调平，不能再加非币安成员，
// 否则先开设置再加成员就能绕过写设置时的检查。调用方已经持有组合锁。
func (s *Service) checkMemberAgainstFundSettings(ctx context.Context, command AddMemberCommand) error {
	logical, err := s.Store.GetLogicalAccount(ctx, command.SpaceID, command.LogicalAccountID)
	if err != nil {
		return err
	}
	settings, err := s.Store.ResolveFundSettings(logical)
	if err != nil {
		return nil // 设置读不出来时执行器也不下单，这里不再叠加拒绝
	}
	if !settings.BNBDiscount && !settings.BNBReserveEnabled() && !settings.DustConvert && len(settings.StablecoinTargets) == 0 {
		return nil
	}
	account, err := s.Store.GetTradingAccountByID(ctx, command.TradingAccountID)
	if err != nil {
		return err
	}
	if account.Exchange != string(exchange.ExchangeBinance) {
		return fmt.Errorf("%w: 组合开了 BNB 抵扣、BNB 保留、小额兑换或稳定币保证金，只能加币安账户，%s 不是", store.ErrInvalidRecord, accountLabel(account))
	}
	return nil
}

func (s *Service) saveSettings(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	write func(*store.Tx) error,
) (store.LogicalAccountRecord, error) {
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return store.LogicalAccountRecord{}, lockErr
	}
	defer unlock()
	if err := s.Store.Transaction(ctx, write); err != nil {
		return store.LogicalAccountRecord{}, err
	}
	return s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
}

// AddMember 加入成员或修改成员（启停、优先级），返回给用户的提示（正常时为空）。
func (s *Service) AddMember(ctx context.Context, command AddMemberCommand) (string, error) {
	if s == nil || s.Store == nil {
		return "", ErrServiceConfig
	}
	if s.Syncer == nil {
		return "", ErrServiceConfig
	}
	// 归属检查放在同步和持仓检查之前，否则已属于别的组合的账户会先看到无关的错误。
	if owner, _, err := s.Store.FindLogicalAccountMembership(ctx, command.SpaceID, command.TradingAccountID); err == nil {
		if owner.LogicalAccountID != command.LogicalAccountID {
			return "", fmt.Errorf("%w（组合账户 %s）", store.ErrMemberElsewhere, owner.Name)
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	members, err := s.Store.ListLogicalAccountMembers(ctx, command.SpaceID, command.LogicalAccountID, true)
	if err != nil {
		return "", err
	}
	for _, member := range members {
		// 启用成员只改优先级时不碰持仓，有持仓的成员也能调整。
		if member.TradingAccountID == command.TradingAccountID && member.Enabled && command.Enabled {
			unlockAll, lockErr := s.Store.LockMemberChange(ctx, command.SpaceID, command.LogicalAccountID, command.TradingAccountID)
			if lockErr != nil {
				return "", lockErr
			}
			defer unlockAll()
			return "", s.putMember(ctx, command)
		}
	}
	if !command.Enabled {
		return s.putDisabledMember(ctx, command)
	}
	if err := s.Syncer.SyncAccount(ctx, command.TradingAccountID); err != nil {
		return "", err
	}
	// 全部带期限：任何一把锁等待超时都释放已取得的锁并返回，不占住全局成员锁
	unlockAll, lockErr := s.Store.LockMemberChange(ctx, command.SpaceID, command.LogicalAccountID, command.TradingAccountID)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlockAll()
	exposed, err := s.memberHasExposure(
		ctx, command.SpaceID, command.TradingAccountID,
	)
	if err != nil {
		return "", err
	}
	if exposed && !command.AdoptExistingExposure {
		return "", ErrAdoptionRequired
	}
	return "", s.putMember(ctx, command)
}

// putDisabledMember 以停用状态加入组合，或停用已有成员。停用后组合不再管这个账户，所以和移出成员同一口径：
// 只看挂单、持仓和受管资产（非受管资产与卖不掉的零头不算）；凭证失效或没有会话时只按本地记录确认，返回提示。
func (s *Service) putDisabledMember(ctx context.Context, command AddMemberCommand) (string, error) {
	syncErr := s.Syncer.SyncAccount(ctx, command.TradingAccountID)
	// 只有凭证失效或账户没有会话（同步永远不会成功）才退到只看本地记录；超时、限频等暂时性失败照旧报错。
	if syncErr != nil && (ctx.Err() != nil || !credentialUnavailable(syncErr)) {
		return "", syncErr
	}
	unlockAll, lockErr := s.Store.LockMemberChange(ctx, command.SpaceID, command.LogicalAccountID, command.TradingAccountID)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlockAll()
	exposed, err := s.managedExposure(ctx, command.SpaceID, command.LogicalAccountID, command.TradingAccountID, syncErr == nil)
	if err != nil {
		return "", errors.Join(syncErr, err)
	}
	if exposed {
		if syncErr != nil {
			return "", fmt.Errorf("%w（同步失败：%s）", ErrMemberHasExposure, syncFailureSummary(syncErr))
		}
		return "", ErrMemberHasExposure
	}
	if err := s.putMember(ctx, command); err != nil {
		return "", err
	}
	if syncErr != nil {
		return UnverifiedMemberWarning, nil
	}
	return "", nil
}

func (s *Service) putMember(ctx context.Context, command AddMemberCommand) error {
	if err := s.checkMemberAgainstFundSettings(ctx, command); err != nil {
		return err
	}
	logical, err := s.Store.GetLogicalAccount(ctx, command.SpaceID, command.LogicalAccountID)
	if err != nil {
		return err
	}
	members, err := s.Store.ListLogicalAccountMembers(ctx, command.SpaceID, command.LogicalAccountID, true)
	if err != nil {
		return err
	}
	wasMember := false
	wasEnabled := false
	beforeEnabledIDs := make([]string, 0, len(members))
	for _, member := range members {
		if member.Enabled {
			beforeEnabledIDs = append(beforeEnabledIDs, member.TradingAccountID)
		}
		if member.TradingAccountID == command.TradingAccountID {
			wasMember = true
			wasEnabled = member.Enabled
		}
	}

	var (
		source          string
		afterEnabledIDs []string
	)
	switch {
	case !wasMember && command.Enabled:
		source = store.CashflowSourceMemberJoin
		afterEnabledIDs = append(append([]string(nil), beforeEnabledIDs...), command.TradingAccountID)
	case wasMember && !wasEnabled && command.Enabled:
		source = store.CashflowSourceMemberEnable
		afterEnabledIDs = append(append([]string(nil), beforeEnabledIDs...), command.TradingAccountID)
	case wasMember && wasEnabled && !command.Enabled:
		source = store.CashflowSourceMemberDisable
		afterEnabledIDs = removeID(beforeEnabledIDs, command.TradingAccountID)
	}

	var (
		recordChange bool
		beforeVal    equityapp.LogicalValuation
		afterVal     equityapp.LogicalValuation
	)
	if source != "" && logical.CanEditMembers() {
		// 仅在执行账户存在且环境与结算币均匹配时才做事务外估值；非 ErrRecordNotFound 读错误直接返回，绝不静默跳过现金流与权益点刷新。
		acct, acctErr := s.Store.GetTradingAccount(ctx, command.SpaceID, command.TradingAccountID)
		if acctErr != nil && !errors.Is(acctErr, gorm.ErrRecordNotFound) {
			return acctErr
		}
		if acctErr == nil &&
			string(acct.EffectiveEnvironment()) == logical.Environment &&
			acct.SettlementAsset == logical.SettlementAsset {
			settings, resolveErr := s.Store.ResolveFundSettings(logical)
			if resolveErr != nil {
				settings, _, _ = fundsettings.ParseLenient("")
			}
			// 停用成员在凭证失效或无会话时不能阻断，允许降级估值；加入/启用成员要求实时估值成功。
			allowDegraded := source == store.CashflowSourceMemberDisable
			beforeVal, afterVal, err = s.equityEvaluator().EvaluateLogicalAccountChange(ctx, equityapp.ChangeValuationRequest{
				SpaceID:               command.SpaceID,
				LogicalAccountID:      command.LogicalAccountID,
				BeforeMemberIDs:       beforeEnabledIDs,
				BeforeSettings:        settings,
				AfterMemberIDs:        afterEnabledIDs,
				AfterSettings:         settings,
				AllowDegradedFallback: allowDegraded,
			})
			if err != nil {
				return err
			}
			recordChange = true
		}
	}

	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: command.SpaceID, LogicalAccountID: command.LogicalAccountID,
			TradingAccountID: command.TradingAccountID,
			Enabled:          command.Enabled, Priority: command.Priority,
		}); err != nil {
			return err
		}
		if !recordChange {
			return nil
		}
		return s.writeStructuralCashflowAndPoint(
			tx, logical, command.TradingAccountID, source,
			beforeVal, afterVal, len(afterEnabledIDs) > 0, s.now(),
		)
	})
}

// credentialUnavailable 判断同步失败是不是因为凭证失效或账户没有会话。
func credentialUnavailable(err error) bool {
	if exchange.IsKind(err, exchange.ErrorAuthentication) {
		return true
	}
	var accountErr *orderapp.AccountExecutionError
	return errors.As(err, &accountErr) && accountErr.Operation == "adapter"
}

// syncFailureSummary 是给前端看的同步失败原因：用中文说清是没有会话还是凭证失效，不带交易所原文（可能是英文或带请求串）。
func syncFailureSummary(err error) string {
	var accountErr *orderapp.AccountExecutionError
	switch {
	case errors.As(err, &accountErr) && accountErr.Operation == "adapter":
		return "账户会话没有启动或账户已停用"
	case exchange.IsKind(err, exchange.ErrorAuthentication):
		return "凭证失效，" + exchange.FailureSummary(err)
	}
	return exchange.FailureSummary(err)
}

// UnverifiedMemberWarning 是同步失败、只凭本地记录移除或停用成员时返回的提示。
const UnverifiedMemberWarning = "执行账户同步失败（例如凭证已失效），只按本地记录确认没有挂单和持仓，交易所侧仓位没有核对"

// RemoveMember 移除成员，返回给用户的提示（正常移除时为空）。凭证失效等原因同步失败时，
// 本地确认没有未结束订单、持仓和受管余额也允许移除，否则账户永远移不出组合。
func (s *Service) RemoveMember(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	tradingAccountID string,
) (string, error) {
	if s == nil || s.Store == nil {
		return "", ErrServiceConfig
	}
	if s.Syncer == nil {
		return "", ErrServiceConfig
	}
	syncErr := s.Syncer.SyncAccount(ctx, tradingAccountID)
	// 只有凭证失效或账户没有会话（同步永远不会成功）才退到只看本地记录；超时、限频等暂时性失败照旧报错。
	if syncErr != nil && (ctx.Err() != nil || !credentialUnavailable(syncErr)) {
		return "", syncErr
	}
	unlockAll, lockErr := s.Store.LockMemberChange(ctx, spaceID, logicalAccountID, tradingAccountID)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlockAll()
	exposed, err := s.managedExposure(ctx, spaceID, logicalAccountID, tradingAccountID, syncErr == nil)
	if err != nil {
		return "", errors.Join(syncErr, err)
	}
	if exposed {
		if syncErr != nil {
			// 本地还有挂单、持仓或受管资产：照样按“有持仓不能移出”报，不能只返回同步错误（没有会话时会被当成“稍后重试”，
			// 重试多少次都不会成功，也看不出是有持仓）。同步错误只作为原因附上，不参与错误码判断。
			return "", fmt.Errorf("%w（同步失败：%s）", ErrRemovalHasExposure, syncFailureSummary(syncErr))
		}
		return "", ErrRemovalHasExposure
	}
	logical, logicalErr := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if logicalErr != nil && !errors.Is(logicalErr, gorm.ErrRecordNotFound) {
		return "", logicalErr
	}
	var (
		recordChange    bool
		beforeVal       equityapp.LogicalValuation
		afterVal        equityapp.LogicalValuation
		hasAfterMembers bool
	)
	if logicalErr == nil && logical.CanEditMembers() {
		members, listErr := s.Store.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, true)
		if listErr != nil {
			return "", listErr
		}
		wasEnabled := false
		beforeEnabledIDs := make([]string, 0, len(members))
		for _, member := range members {
			if member.Enabled {
				beforeEnabledIDs = append(beforeEnabledIDs, member.TradingAccountID)
				if member.TradingAccountID == tradingAccountID {
					wasEnabled = true
				}
			}
		}
		if wasEnabled {
			afterEnabledIDs := removeID(beforeEnabledIDs, tradingAccountID)
			hasAfterMembers = len(afterEnabledIDs) > 0
			settings, resolveErr := s.Store.ResolveFundSettings(logical)
			if resolveErr != nil {
				settings, _, _ = fundsettings.ParseLenient("")
			}
			beforeVal, afterVal, err = s.equityEvaluator().EvaluateLogicalAccountChange(ctx, equityapp.ChangeValuationRequest{
				SpaceID:               spaceID,
				LogicalAccountID:      logicalAccountID,
				BeforeMemberIDs:       beforeEnabledIDs,
				BeforeSettings:        settings,
				AfterMemberIDs:        afterEnabledIDs,
				AfterSettings:         settings,
				AllowDegradedFallback: true,
			})
			if err != nil {
				return "", err
			}
			recordChange = true
		}
	}

	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteLogicalAccountMember(
			spaceID, logicalAccountID, tradingAccountID,
		); err != nil {
			return err
		}
		if !recordChange {
			return nil
		}
		return s.writeStructuralCashflowAndPoint(
			tx, logical, tradingAccountID, store.CashflowSourceMemberLeave,
			beforeVal, afterVal, hasAfterMembers, s.now(),
		)
	}); err != nil {
		return "", err
	}
	if syncErr != nil {
		return UnverifiedMemberWarning, nil
	}
	return "", nil
}

// CloseTargetSession 关闭策略会话（批 3 的 3.6，幂等）：在组合锁内推进组合的 c_closed_through（取它与 startedAt 中较大的一个），
// 当前目标行属于开始时刻不大于它的会话、并且还没过期时，把有效期改成“现在”与 bar_end_time 加 1 毫秒中较大的一个，目标行不删；
// 提交之后唤醒一次这个组合的执行器。之后由执行器的过期路径撤掉这份目标的挂单并把它置为过期，撤不下来由那条路径自己重试，
// 这里不撤单。开始时刻不大于 c_closed_through 的会话的目标一律不再接受。instanceID、sessionID 只用于日志。
// 返回关闭之后的 c_closed_through。
func (s *Service) CloseTargetSession(
	ctx context.Context,
	spaceID, logicalAccountID, instanceID, sessionID string,
	startedAt int64,
) (int64, error) {
	if s == nil || s.Store == nil {
		return 0, ErrServiceConfig
	}
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return 0, lockErr
	}
	defer unlock()
	var closed int64
	var shortened bool
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		var err error
		closed, shortened, err = tx.CloseTargetSession(spaceID, logicalAccountID, startedAt, s.now().UnixMilli())
		return err
	}); err != nil {
		return 0, err
	}
	validity := "不用改"
	if shortened {
		validity = "已缩短"
	}
	log.InfoContextf(ctx, "组合 %s 关闭策略会话 %s/%s（开始于 %d）：已关闭到 %d，目标有效期%s", logicalAccountID, instanceID, sessionID, startedAt, closed, validity)
	// 已收敛、已阻塞的目标不被定时扫描：不唤醒的话，带挂单的目标要等原来按旧有效期算好的定时器到点才撤单。
	if s.WakeTarget != nil {
		s.WakeTarget(spaceID, logicalAccountID)
	}
	return closed, nil
}

func (s *Service) Pause(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	reason string,
) (store.LogicalAccountRecord, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, ErrServiceConfig
	}
	if strings.TrimSpace(reason) == "" {
		return store.LogicalAccountRecord{}, fmt.Errorf("%w: 暂停原因不能为空", store.ErrInvalidRecord)
	}
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return store.LogicalAccountRecord{}, lockErr
	}
	defer unlock()
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(
			spaceID, logicalAccountID, store.UserPause(strings.TrimSpace(reason)),
		)
	}); err != nil {
		return store.LogicalAccountRecord{}, err
	}
	return s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
}

// PauseIf 只在组合当前的暂停来源与减仓状态仍是 expected（零值表示仍在自动执行）时暂停成 pause，返回是否改了。
func (s *Service) PauseIf(ctx context.Context, spaceID, logicalAccountID string, expected, pause store.Pause) (bool, error) {
	if s == nil || s.Store == nil {
		return false, ErrServiceConfig
	}
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return false, lockErr
	}
	defer unlock()
	var paused bool
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		var pauseErr error
		paused, pauseErr = tx.PauseLogicalAccountIf(spaceID, logicalAccountID, expected, pause)
		return pauseErr
	})
	return paused, err
}

// Resume 恢复策略组合的自动执行。riskEventIDs 是调用方看到的未解除风控触发记录，必须与库里一致，
// 在同一事务里一并解除：确认框打开期间可能又触发了一条，不能在用户没看到时解除。
func (s *Service) Resume(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	riskEventIDs []string,
) (store.LogicalAccountRecord, string, error) {
	if s == nil || s.Store == nil {
		return store.LogicalAccountRecord{}, "", ErrServiceConfig
	}
	unlock, err := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	defer unlock()
	before, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	if before.ControlMode != "STRATEGY" {
		return store.LogicalAccountRecord{}, "", ErrNotReady
	}
	unlockExecution, err := s.Store.LockLogicalAccountExecutionContext(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	defer unlockExecution()
	current, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	if current.Pause() != before.Pause() {
		return store.LogicalAccountRecord{}, "", fmt.Errorf(
			"%w：恢复期间组合的状态被改动了，请重试",
			ErrNotReady,
		)
	}
	readiness, err := s.readiness(ctx, s.Store, spaceID, logicalAccountID)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	if !readiness.Ready {
		return store.LogicalAccountRecord{}, "", fmt.Errorf(
			"%w：%s", ErrNotReady, strings.Join(readiness.Reasons, "；"),
		)
	}
	running, err := s.Store.ListRunningOperatorActions(
		ctx, spaceID, logicalAccountID,
	)
	if err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	if len(running) > 0 {
		return store.LogicalAccountRecord{}, "",
			fmt.Errorf("%w：还有人工操作在执行", ErrNotReady)
	}
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := rejectTotalRestriction(tx, spaceID, current.Environment, current.SettlementAsset); err != nil {
			return err
		}
		if err := releaseSeenRiskEvents(tx, spaceID, logicalAccountID, riskEventIDs, s.now()); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount(spaceID, logicalAccountID)
	}); err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	current, err = s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	return current, "恢复后会按最新目标重新收敛，人工清仓后的仓位可能重新开仓", err
}

// rejectTotalRestriction 在本空间该环境同结算币分桶的全部组合还限制开仓时拒绝恢复：那要先在风控管理页解除，恢复单个组合不代为解除。
func rejectTotalRestriction(tx *store.Tx, spaceID, environment, settlementAsset string) error {
	totals, err := tx.ListRiskTotalEvents(store.RiskTotalEventQuery{
		SpaceID: spaceID, Environment: environment, SettlementAsset: settlementAsset, ActiveOnly: true,
	})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(totals, store.RiskTotalEventRecord.Restricting) {
		return fmt.Errorf("%w：全部组合风控记录还没解除，请先到风控管理页“全部组合”解除", ErrNotReady)
	}
	return nil
}

// releaseSeenRiskEvents 在恢复的事务里解除风控触发记录：传入的记录 ID 要与未解除的记录完全一致。
func releaseSeenRiskEvents(tx *store.Tx, spaceID, logicalAccountID string, seen []string, now time.Time) error {
	active, err := tx.ListRiskEvents(store.RiskEventQuery{SpaceID: spaceID, LogicalAccountID: logicalAccountID, ActiveOnly: true})
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(active))
	for _, event := range active {
		ids = append(ids, event.EventID)
	}
	if !sameIDSet(ids, seen) {
		if len(seen) == 0 {
			return fmt.Errorf("%w：组合有未解除的风控触发记录，请在组合详情页确认后恢复", ErrNotReady)
		}
		return fmt.Errorf("%w：风控触发记录有变化，请刷新页面后重试", ErrNotReady)
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = tx.ReleaseRiskEvents(spaceID, logicalAccountID, ids, store.RiskReleaseUser, "恢复自动执行", now.UnixMilli())
	return err
}

func sameIDSet(left, right []string) bool {
	a, b := slices.Clone(left), slices.Clone(right)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// Readiness 判断组合账户能否恢复自动执行，从 st 读库：管理台的查询接口传只读视图，写接口返回结果时传读写连接上的 Store。
func (s *Service) Readiness(
	ctx context.Context,
	st *store.Store,
	spaceID string,
	logicalAccountID string,
) (Readiness, error) {
	if s == nil || st == nil {
		return Readiness{}, ErrServiceConfig
	}
	return s.readiness(ctx, st, spaceID, logicalAccountID)
}

func (s *Service) readiness(
	ctx context.Context,
	st *store.Store,
	spaceID string,
	logicalAccountID string,
) (Readiness, error) {
	logicalAccount, err := st.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return Readiness{}, err
	}
	members, err := st.ListLogicalAccountMembers(
		ctx, spaceID, logicalAccountID, false,
	)
	if err != nil {
		return Readiness{}, err
	}
	_, readinessByID, err := s.ReadinessBatch(ctx, st, []store.LogicalAccountRecord{logicalAccount}, map[string][]store.LogicalAccountMemberRecord{
		logicalAccountID: members,
	})
	if err != nil {
		return Readiness{}, err
	}
	return readinessByID[logicalAccountID], nil
}

// ReadinessBatch 批量计算一组组合账户的可交易市场与就绪状态：成员账户、活跃订单与当前目标均一次性批量查出，
// 不做缓存也不退化为按组合逐条查询。membersByLogical 可包含启用与停用成员，计算时只看启用成员。
func (s *Service) ReadinessBatch(
	ctx context.Context,
	st *store.Store,
	records []store.LogicalAccountRecord,
	membersByLogical map[string][]store.LogicalAccountMemberRecord,
) (map[string][]string, map[string]Readiness, error) {
	if s == nil || st == nil {
		return nil, nil, ErrServiceConfig
	}
	marketsByLogical := make(map[string][]string, len(records))
	readinessByLogical := make(map[string]Readiness, len(records))
	if len(records) == 0 {
		return marketsByLogical, readinessByLogical, nil
	}
	spaceID := records[0].SpaceID
	enabledByLogical := make(map[string][]store.LogicalAccountMemberRecord, len(records))
	accountIDSet := make(map[string]struct{})
	strategyLogicalIDs := make([]string, 0, len(records))
	for _, record := range records {
		for _, member := range membersByLogical[record.LogicalAccountID] {
			if member.Enabled {
				enabledByLogical[record.LogicalAccountID] = append(enabledByLogical[record.LogicalAccountID], member)
				accountIDSet[member.TradingAccountID] = struct{}{}
			}
		}
		if record.ControlMode != string(store.ControlManual) {
			strategyLogicalIDs = append(strategyLogicalIDs, record.LogicalAccountID)
		}
	}
	accountIDs := make([]string, 0, len(accountIDSet))
	for accountID := range accountIDSet {
		accountIDs = append(accountIDs, accountID)
	}
	accounts, err := st.BatchGetTradingAccountsByIDs(ctx, accountIDs)
	if err != nil {
		return nil, nil, err
	}
	activeOrders, err := st.BatchListActiveOrdersForAccounts(ctx, spaceID, accountIDs)
	if err != nil {
		return nil, nil, err
	}
	targets, err := st.BatchGetLogicalAccountTargets(ctx, spaceID, strategyLogicalIDs)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	instrumentsByAccount := make(map[string][]store.InstrumentRecord)
	for _, record := range records {
		enabled := enabledByLogical[record.LogicalAccountID]
		marketSets := make([][]exchange.MarketType, 0, len(enabled))
		reasons := make([]string, 0)
		if len(enabled) == 0 {
			reasons = append(reasons, "没有启用的成员")
		}
		for _, member := range enabled {
			account, ok := accounts[member.TradingAccountID]
			if !ok {
				return nil, nil, gorm.ErrRecordNotFound
			}
			marketSets = append(marketSets, account.MarketTypes())
			// 原因会显示在页面上、拼进恢复被拒的报错，用账户名称。
			label := accountLabel(account)
			switch {
			case account.Status != "ENABLED":
				reasons = append(reasons, label+" 已停用")
			case !account.Ready:
				reasons = append(reasons, label+" 未就绪")
			case account.LastSyncAt <= 0:
				reasons = append(reasons, label+" 尚未完成首次同步")
			case s.snapshotStale(now, account.LastSyncAt):
				reasons = append(reasons, label+" 账户快照已过期")
			}
			for _, current := range activeOrders[account.TradingAccountID] {
				if current.State == "SUBMITTING" || current.State == "SUBMIT_UNKNOWN" {
					reasons = append(
						reasons,
						label+" 有未确认的提交订单 "+current.OrderID,
					)
				}
				if current.OwnerType == "EXTERNAL" {
					reasons = append(
						reasons,
						label+" 有外部挂单 "+current.OrderID+"（不是 MooX 下的单），撤掉后再恢复",
					)
				}
			}
		}
		union := exchange.UnionMarkets(marketSets...)
		markets := make([]string, len(union))
		for i, market := range union {
			markets[i] = string(market)
		}
		marketsByLogical[record.LogicalAccountID] = markets
		if record.ControlMode != string(store.ControlManual) {
			if target, hasTarget := targets[record.LogicalAccountID]; hasTarget && now.UnixMilli() < target.ValidUntil {
				supported, supportErr := supportedInstrumentsBatch(ctx, st, enabled, accounts, instrumentsByAccount)
				if supportErr != nil {
					return nil, nil, supportErr
				}
				for _, desired := range target.Targets {
					// 保持标的不会被下单，不因它暂时不可用而阻止恢复自动化。
					if desired.Hold {
						continue
					}
					if _, ok := supported[desired.InstrumentID]; !ok {
						reasons = append(
							reasons,
							"目标里的标的 "+desired.InstrumentID+" 在启用的执行账户上都不能交易（没有这个标的、已暂停或下架，或结算资产不同）",
						)
					}
				}
			}
		}
		sort.Strings(reasons)
		readinessByLogical[record.LogicalAccountID] = Readiness{
			Ready:   len(reasons) == 0,
			Reasons: reasons,
		}
	}
	return marketsByLogical, readinessByLogical, nil
}

// accountLabel 是给用户看的执行账户名称，没有名称时退回编号。
func accountLabel(account store.TradingAccountRecord) string {
	if account.Name != "" {
		return account.Name
	}
	return account.TradingAccountID
}

func supportedInstrumentsBatch(
	ctx context.Context,
	st *store.Store,
	members []store.LogicalAccountMemberRecord,
	accounts map[string]store.TradingAccountRecord,
	instrumentsByAccount map[string][]store.InstrumentRecord,
) (map[string]struct{}, error) {
	supported := make(map[string]struct{})
	for _, member := range members {
		account, ok := accounts[member.TradingAccountID]
		if !ok {
			return nil, gorm.ErrRecordNotFound
		}
		instruments, loaded := instrumentsByAccount[account.TradingAccountID]
		if !loaded {
			var err error
			instruments, err = st.ListInstrumentsForAccount(ctx, account.TradingAccountID)
			if err != nil {
				return nil, err
			}
			instrumentsByAccount[account.TradingAccountID] = instruments
		}
		for _, instrument := range instruments {
			if !exchange.StatusTradable(instrument.Status) {
				continue
			}
			if instrument.SettlementAsset != "" &&
				instrument.SettlementAsset != account.SettlementAsset {
				continue
			}
			supported[instrument.InstrumentID] = struct{}{}
		}
	}
	return supported, nil
}

func (s *Service) memberHasExposure(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
) (bool, error) {
	exposed, _, err := s.exposure(ctx, spaceID, tradingAccountID, true)
	return exposed, err
}

// exposureFacts 是 exposure 查到的账户、挂单和持仓，managedExposure 直接复用，不再重复查询。
// 有挂单时 exposure 提前返回，positions 为空。
type exposureFacts struct {
	account   store.TradingAccountRecord
	orders    []store.OrderRecord
	positions []store.PositionRecord
}

// exposure 判断执行账户是否有挂单、持仓或非结算资产余额；requireFresh 为真时要求账户就绪且快照新鲜，
// 否则返回 ErrMemberNotSynced（只有成员变更用它）。
func (s *Service) exposure(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	requireFresh bool,
) (bool, exposureFacts, error) {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return false, exposureFacts{}, err
	}
	facts := exposureFacts{account: account}
	if requireFresh && (!account.Ready || account.LastSyncAt <= 0 ||
		s.snapshotStale(s.now(), account.LastSyncAt)) {
		return false, facts, ErrMemberNotSynced
	}
	facts.orders, err = s.Store.ListActiveOrdersForAccount(ctx, spaceID, tradingAccountID)
	if err != nil {
		return false, facts, err
	}
	if len(facts.orders) > 0 {
		return true, facts, nil
	}
	facts.positions, err = s.Store.ListPositions(ctx, spaceID, tradingAccountID, exchange.SymbolKey{})
	if err != nil {
		return false, facts, err
	}
	for _, position := range facts.positions {
		quantity, parseErr := shared.ParseDecimal(position.SignedQuantity)
		if parseErr != nil {
			return false, facts, parseErr
		}
		if !quantity.IsZero() {
			return true, facts, nil
		}
	}
	if account.HasBalanceMarket() {
		for _, balance := range account.SpotBalances() {
			if balance.Asset == account.SettlementAsset {
				continue
			}
			total, parseErr := shared.ParseDecimal(balance.Total)
			if parseErr != nil {
				return false, facts, parseErr
			}
			if !total.IsZero() {
				return true, facts, nil
			}
		}
	}
	return false, facts, nil
}

// managedExposure 用于移除和停用成员：非受管资产不归 MooX 管，不挡移除和停用。
// 合约持仓与现货余额都按清仓同一套视图判断（exposure.ManagedSwapPositions、ManagedSpotHoldings）：
// 套利底仓的现货腿与对冲腿、BNB 保留等排除资产不算敞口。资金设置按 logicalAccountID 这个组合读，
// 以停用状态新加入的成员还不在组合里，也按要加入的组合的排除设置算。
func (s *Service) managedExposure(ctx context.Context, spaceID, logicalAccountID, tradingAccountID string, requireFresh bool) (bool, error) {
	exposed, facts, err := s.exposure(ctx, spaceID, tradingAccountID, requireFresh)
	if err != nil || !exposed {
		return false, err
	}
	account := facts.account
	// 有挂单：下面无论哪条路径都判有敞口，直接返回。
	if len(facts.orders) > 0 {
		return true, nil
	}
	settings, err := s.exposureFundSettings(ctx, spaceID, logicalAccountID)
	if err != nil {
		return false, err
	}
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, tradingAccountID)
	if err != nil {
		return false, err
	}
	index := exposure.Index(instruments, account.SettlementAsset)
	if account.HasPositionMarket() {
		swaps, swapErr := exposure.ManagedSwapPositions(facts.positions, index, settings)
		if swapErr != nil {
			return false, swapErr
		}
		if len(swaps) > 0 {
			return true, nil
		}
	}
	if !account.HasBalanceMarket() {
		return false, nil
	}
	// 目标里的标的只在成员启用时并入受管资产，和 Store.ManagedAssets 同一口径。
	targetsFrom := ""
	current, _, findErr := s.Store.FindLogicalAccountByTradingAccount(ctx, spaceID, tradingAccountID)
	switch {
	case findErr == nil && current.LogicalAccountID == logicalAccountID:
		targetsFrom = logicalAccountID
	case findErr != nil && !errors.Is(findErr, gorm.ErrRecordNotFound):
		return false, findErr
	}
	managed, err := s.Store.ManagedAssetsForLogical(ctx, spaceID, targetsFrom, tradingAccountID, settings)
	if err != nil {
		return false, err
	}
	// 与清仓同一套规则：按总量判断，卖出后留下的零头下不了单，不挡移除。
	holdings, err := exposure.ManagedSpotHoldings(account, managed)
	if err != nil {
		return false, err
	}
	for _, holding := range holdings {
		instrument, found := index.TradableSpot(holding.Asset)
		if !found {
			return true, nil
		}
		price := shared.Zero()
		if s.Prices != nil {
			if quote, quoteErr := s.Prices.LatestPrice(ctx, tradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol)); quoteErr == nil {
				price = quote.Price
			}
		}
		if !exposure.SpotDust(holding.Total, price, instrument) {
			return true, nil
		}
	}
	return false, nil
}

// exposureFundSettings 读判断受管敞口用的资金设置：组合已经不在了（移除成员时允许）按默认设置；
// 排除字段读不出来时报错，不能凭默认设置把排除资产当成受管资产或反过来。
func (s *Service) exposureFundSettings(ctx context.Context, spaceID, logicalAccountID string) (fundsettings.Settings, error) {
	logical, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		settings, _, _ := fundsettings.ParseLenient("")
		return settings, nil
	}
	if err != nil {
		return fundsettings.Settings{}, err
	}
	return s.Store.ResolveFundSettings(logical)
}

func (s *Service) snapshotStale(now time.Time, lastSyncAt int64) bool {
	if lastSyncAt <= 0 {
		return true
	}
	maxAge := s.MaxSnapshotAge
	if maxAge <= 0 {
		maxAge = time.Minute
	}
	return now.Sub(shared.UnixMilliTime(lastSyncAt)) > maxAge
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) newCashflowID() string {
	if s != nil && s.NewCashflowID != nil {
		return s.NewCashflowID()
	}
	id, err := gonanoid.New()
	if err != nil {
		panic(fmt.Sprintf("generate cashflow ID: %v", err))
	}
	return id
}

func (s *Service) equityEvaluator() EquityEvaluator {
	if s != nil && s.Equity != nil {
		return s.Equity
	}
	return &equityapp.Service{Store: s.Store, Now: s.Now}
}

func memberTradingAccountIDs(members []store.LogicalAccountMemberRecord) []string {
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.TradingAccountID)
	}
	return ids
}

func removeID(ids []string, target string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != target {
			out = append(out, id)
		}
	}
	return out
}

// writeStructuralCashflowAndPoint 在同一数据库事务内写入结构性现金流（差额非 0 时）并强制刷新当前分钟桶的组合权益点。
func (s *Service) writeStructuralCashflowAndPoint(
	tx *store.Tx,
	logical store.LogicalAccountRecord,
	tradingAccountID string,
	source string,
	beforeVal equityapp.LogicalValuation,
	afterVal equityapp.LogicalValuation,
	hasAfterMembers bool,
	at time.Time,
) error {
	occurredAt := at.UTC().UnixMilli()
	bucketTime := equityapp.MinuteBucket(at)
	delta := afterVal.Equity.Sub(beforeVal.Equity)
	if !delta.IsZero() {
		if err := tx.InsertCashflow(store.CashflowRecord{
			SpaceID:          logical.SpaceID,
			CashflowID:       s.newCashflowID(),
			LogicalAccountID: logical.LogicalAccountID,
			TradingAccountID: tradingAccountID,
			Source:           source,
			Asset:            logical.SettlementAsset,
			Amount:           delta.String(),
			Value:            delta.String(),
			ValuationSource:  store.ValuationSnapshot,
			OccurredAt:       occurredAt,
			Status:           store.CashflowStatusConfirmed,
		}); err != nil {
			return err
		}
	}

	if bucketTime <= 0 {
		return nil
	}
	// 来源时间写这次估值用的成员快照时间；没有启用成员时无快照可言，写变更时刻。
	// 它只是记录，同一分钟桶按写入顺序覆盖，不比较来源时间（换算目标也不读这张表，见 equity.ResolveLogicalAccountEquity）。
	sourceTime := occurredAt
	if hasAfterMembers && afterVal.SourceTime > 0 {
		sourceTime = afterVal.SourceTime
	}
	var pnlPtr *string
	if hasAfterMembers && afterVal.UnrealizedPnL != nil {
		v := afterVal.UnrealizedPnL.String()
		pnlPtr = &v
	}
	return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
		SpaceID:          logical.SpaceID,
		LogicalAccountID: logical.LogicalAccountID,
		BucketTime:       bucketTime,
		Equity:           afterVal.Equity.String(),
		AvailableFunds:   afterVal.AvailableFunds.String(),
		UsedMargin:       afterVal.UsedMargin.String(),
		UnrealizedPnL:    pnlPtr,
		SourceTime:       sourceTime,
		Degraded:         afterVal.Degraded,
	})
}

// fundSettingsEquityImpactEqual 判断两份资金设置在影响组合受管权益与受管资产集合的字段上是否完全一致。
func fundSettingsEquityImpactEqual(a, b fundsettings.Settings) bool {
	if a.BNBReserveEnabled() != b.BNBReserveEnabled() {
		return false
	}
	if !decimalMapEqual(a.MarginCoins, b.MarginCoins) {
		return false
	}
	if !stringSetEqual(a.StablecoinMargin, b.StablecoinMargin) {
		return false
	}
	if !decimalMapKeysEqual(a.StablecoinTargets, b.StablecoinTargets) {
		return false
	}
	return stringSetEqual(a.ArbitrageBaseAssets, b.ArbitrageBaseAssets)
}

func decimalMapEqual(a, b map[string]shared.Decimal) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.Cmp(vb) != 0 {
			return false
		}
	}
	return true
}

func decimalMapKeysEqual(a, b map[string]shared.Decimal) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func stringSetEqual(a, b []string) bool {
	setA := make(map[string]struct{}, len(a))
	for _, v := range a {
		setA[strings.ToUpper(strings.TrimSpace(v))] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, v := range b {
		setB[strings.ToUpper(strings.TrimSpace(v))] = struct{}{}
	}
	if len(setA) != len(setB) {
		return false
	}
	for k := range setA {
		if _, ok := setB[k]; !ok {
			return false
		}
	}
	return true
}
