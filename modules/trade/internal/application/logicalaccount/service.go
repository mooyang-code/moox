package logicalaccount

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/ordersettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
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
	// Prices 用于判断现货零头的最小名义金额；为空时只比较最小数量。
	Prices         targetapp.PriceSource
	Now            func() time.Time
	MaxSnapshotAge time.Duration
	// OnFundSettingsChanged 在资金设置保存后调用，通知资金维护任务重新检查；为空时不通知。
	OnFundSettingsChanged func(spaceID, logicalAccountID string)
	// WakeTarget 在关闭策略会话（CloseTargetSession）提交之后唤醒这个组合的执行器，接法同事件消费者的 WakeTarget；为空时不唤醒（测试用）。
	WakeTarget func(spaceID, logicalAccountID string)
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
	return s.saveSettings(ctx, spaceID, logicalAccountID, nil, func(tx *store.Tx) error {
		return tx.SetLogicalAccountOrderSettings(spaceID, logicalAccountID, canonical)
	})
}

// UpdateFundSettings 校验并保存资金设置，保存后通知资金维护任务重新检查。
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
	// 下面的检查读组合和成员的当前状态，放在组合锁里做：和加成员、改成员互斥，不会检查通过后成员又变了。
	check := func(existing store.LogicalAccountRecord) error {
		// BNB 抵扣、BNB 保留、小额兑换和稳定币调平只对实盘组合生效：模拟盘组合设了也没有任何维护任务去补，
		// 换算目标时却会一直扣着 BNB 的缺口，所以直接拒绝。
		if existing.ExecutionMode() == string(exchange.ExecutionModePaper) && maintenance {
			return fmt.Errorf("%w: 模拟盘组合不支持 BNB 抵扣、BNB 保留、小额兑换和稳定币保证金（只对实盘生效）", store.ErrInvalidRecord)
		}
		if !maintenance {
			return nil
		}
		return s.requireBinanceMembers(ctx, spaceID, logicalAccountID)
	}
	record, err := s.saveSettings(ctx, spaceID, logicalAccountID, check, func(tx *store.Tx) error {
		return tx.SetLogicalAccountFundSettings(spaceID, logicalAccountID, canonical)
	})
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
	check func(store.LogicalAccountRecord) error,
	write func(*store.Tx) error,
) (store.LogicalAccountRecord, error) {
	unlock, lockErr := s.Store.LockLogicalAccountContext(ctx, spaceID, logicalAccountID)
	if lockErr != nil {
		return store.LogicalAccountRecord{}, lockErr
	}
	defer unlock()
	if check != nil {
		existing, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
		if err != nil {
			return store.LogicalAccountRecord{}, err
		}
		if err := check(existing); err != nil {
			return store.LogicalAccountRecord{}, err
		}
	}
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
	exposed, err := s.managedExposure(ctx, command.SpaceID, command.TradingAccountID, syncErr == nil)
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
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: command.SpaceID, LogicalAccountID: command.LogicalAccountID,
			TradingAccountID: command.TradingAccountID,
			Enabled:          command.Enabled, Priority: command.Priority,
		})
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
	exposed, err := s.managedExposure(ctx, spaceID, tradingAccountID, syncErr == nil)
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
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeleteLogicalAccountMember(
			spaceID, logicalAccountID, tradingAccountID,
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

func (s *Service) Resume(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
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
		return tx.ResumeLogicalAccount(spaceID, logicalAccountID)
	}); err != nil {
		return store.LogicalAccountRecord{}, "", err
	}
	current, err = s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	return current, "恢复后会按最新目标重新收敛，人工清仓后的仓位可能重新开仓", err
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
		readinessByLogical[record.LogicalAccountID] = Readiness{Ready: len(reasons) == 0, Reasons: reasons}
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
func (s *Service) managedExposure(ctx context.Context, spaceID, tradingAccountID string, requireFresh bool) (bool, error) {
	exposed, facts, err := s.exposure(ctx, spaceID, tradingAccountID, requireFresh)
	if err != nil || !exposed {
		return false, err
	}
	account := facts.account
	// 有挂单：下面无论哪条路径都判有敞口，直接返回。
	if len(facts.orders) > 0 {
		return true, nil
	}
	if account.HasPositionMarket() {
		for _, position := range facts.positions {
			quantity, parseErr := shared.ParseDecimal(position.SignedQuantity)
			if parseErr != nil {
				return false, parseErr
			}
			if !quantity.IsZero() {
				return true, nil
			}
		}
	}
	if !account.HasBalanceMarket() {
		return true, nil
	}
	managed, err := s.Store.ManagedAssets(ctx, spaceID, tradingAccountID)
	if err != nil {
		return false, err
	}
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, tradingAccountID)
	if err != nil {
		return false, err
	}
	// 与清仓同一套规则：按总量判断，卖出后留下的零头下不了单，不挡移除。
	byAsset := exposure.SpotInstruments(instruments, account.SettlementAsset)
	for _, balance := range account.SpotBalances() {
		total, parseErr := shared.ParseDecimal(balance.Total)
		if parseErr != nil {
			return false, parseErr
		}
		if _, ok := managed[balance.Asset]; !ok || balance.Asset == account.SettlementAsset || total.IsZero() {
			continue
		}
		instrument, found := byAsset[balance.Asset]
		if !found {
			return true, nil
		}
		price := shared.Zero()
		if s.Prices != nil {
			if quote, quoteErr := s.Prices.LatestPrice(ctx, tradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol)); quoteErr == nil {
				price = quote.Price
			}
		}
		if !exposure.SpotDust(total, price, instrument) {
			return true, nil
		}
	}
	return false, nil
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
