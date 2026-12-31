package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/replay"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
)

// instantOf 读请求里的 Unix 毫秒时刻；0 或负数报错。
func instantOf(ms int64, field string) (time.Time, error) {
	if ms <= 0 {
		return time.Time{}, fmt.Errorf("%s 必须是正的 Unix 毫秒时刻", field)
	}
	return time.UnixMilli(ms).UTC(), nil
}

func (s *Service) StartReplay(ctx context.Context, req *strategypb.StartReplayReq) (*strategypb.StartReplayRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: failure(err)}, nil
	}
	scoped, err := requireSpaceID(ctx)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if req == nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errNilRequest)}, nil
	}
	source, err := s.replaySource(ctx, scoped, req)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: lookupError(err)}, nil
	}
	// 从实例发起时，没给 factor_tasks 就读实例关联的任务，给了就必须与实例一致；其余来源必须自己给出。
	requested := req.GetFactorTasks()
	if len(requested) == 0 {
		requested = source.instanceTasks
	}
	tasks, err := normalizeFactorTasks(requested)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if source.instanceTasks != nil && !store.SameTasks(tasks, source.instanceTasks) {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("从实例发起的回放必须读取实例关联的因子任务"))}, nil
	}
	strategy, _, err := parseDefinition(source.dslYaml)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	start, err := instantOf(req.GetStartTime(), "start_time")
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	end, err := instantOf(req.GetEndTime(), "end_time")
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if !end.After(start) {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("end_time 必须晚于 start_time"))}, nil
	}
	for name, fee := range map[string]float64{"spot_fee_bps": req.GetSpotFeeBps(), "swap_fee_bps": req.GetSwapFeeBps()} {
		if math.IsNaN(fee) || math.IsInf(fee, 0) || fee < 0 || fee > store.MaxReplayFeeBps {
			return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("%s 必须在 0 到 %d 之间", name, store.MaxReplayFeeBps))}, nil
		}
	}
	if slippage := req.GetSlippageBps(); math.IsNaN(slippage) || math.IsInf(slippage, 0) || slippage < 0 || slippage > store.MaxReplaySlippageBps {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("slippage_bps 必须在 0 到 %d 之间", store.MaxReplaySlippageBps))}, nil
	}
	if threshold := req.GetRebalanceThreshold(); math.IsNaN(threshold) || threshold < 0 || threshold > store.MaxReplayRebalanceThreshold {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("rebalance_threshold 必须在 0 到 %g 之间", store.MaxReplayRebalanceThreshold))}, nil
	}
	if s.Resolver == nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("Storage 与 Factor 依赖未配置，不能回放"))}, nil
	}
	fundingColumn := strings.TrimSpace(req.GetFundingColumn())
	if fundingColumn != "" && strategy.IsPool() {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("策略池的资金费不在回放任务上写：请写在池 DSL 的 strategy_pool.fees.funding_column，成员账本都按它结算"))}, nil
	}
	if fundingColumn != "" && !dsl.ValidColumnName(fundingColumn) {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("funding_column %q 必须是 View 里的列名", fundingColumn))}, nil
	}
	inputSource, err := replayInputOf(req.GetInput(), strategy)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	fillMode, err := replayFillModeOf(req.GetFillMode())
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	compute := inputSource == store.ReplayInputCompute
	// 先做一次低成本计数：排队已满时不必再解析绑定、让 Storage 现算覆盖统计；事务内的计数仍是最终判定。
	if active, err := s.Store.CountActiveReplays(ctx, scoped); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: failure(err)}, nil
	} else if active >= store.MaxActiveReplays {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("空间 %s 已有 %d 个排队或运行中的回放，请等它们完成或取消后再发起", scoped, active))}, nil
	}
	// 策略池按成员分别解析绑定，并把成员固化进回放记录：执行时只读这份快照，不重读成员定义。
	var (
		resolved    input.Resolved
		program     *dsl.Program
		pooled      input.PoolResolved
		membersJSON string
	)
	if strategy.IsPool() {
		members, err := s.replayPoolMembers(ctx, source, strategy)
		if err != nil {
			return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
		}
		if pooled, err = s.Resolver.ResolvePool(ctx, scoped, input.TaskIDs(tasks), strategy, members); err != nil {
			return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
		}
		if membersJSON, err = pooled.MembersJSON(); err != nil {
			return &strategypb.StartReplayRsp{RetInfo: failure(err)}, nil
		}
		resolved = pooled.Resolved
	} else if resolved, program, err = s.Resolver.Resolve(ctx, scoped, tasks, strategy); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if err := input.CheckResolvedMarkets(resolved, tasks); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if compute {
		if err := checkComputeReplay(resolved); err != nil {
			return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
		}
	}
	if fundingColumn != "" && !resolved.Market.Has(dsl.MarketSwap) {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("策略不涉及永续（市场 %s），资金费只对永续持仓结算，不要写 funding_column", resolved.Market))}, nil
	}
	// 只绑一个 View（纯永续）时 ViewColumns 就是这个 View 的列，提交时就能确认资金费列存在；现货、永续两个 View 时
	// ViewColumns 是交集（现货没有这一列），留到执行时按永续的 View 检查。
	if fundingColumn != "" && resolved.Market.Single() && !slices.Contains(resolved.ViewColumns, fundingColumn) {
		return &strategypb.StartReplayRsp{RetInfo: invalid(fmt.Errorf("永续的 View 没有资金费列 %s", fundingColumn))}, nil
	}
	if fillMode == store.ReplayFillNextOpen && !compute && !slices.Contains(resolved.ViewColumns, "open") {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("回放绑定的 View 缺少 open 列，无法按次根开盘价（next_open）成交"))}, nil
	}
	// A 股日线按上海日期回放：区间两端换成所在上海日期的零点，记录与执行都用换算后的区间（行键是交易日期的 UTC 零点，见 input.ReplayRange）。
	if start, end, err = period.ReplayRange(resolved.Calendar, resolved.Bar, start, end); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	// 同步校验起点、截断终点并检查根数上限：排队后才失败、或回放没有数据的未来 bar 都会误导用户。
	// “因子现算”不查主帧 View 的覆盖范围（可回放的各期由因子引擎在回放开始时给出），只截终点并估算单步大小。
	var generations map[string]string
	switch {
	case strategy.IsPool():
		end, generations, err = s.Resolver.PoolReplayWindow(ctx, scoped, pooled, start, end, s.nowTime())
	case compute:
		var series int
		if end, generations, series, err = s.Resolver.ComputeReplayWindow(ctx, scoped, resolved, start, end, s.nowTime()); err == nil {
			widest := 0
			for _, market := range resolved.Markets() {
				widest = max(widest, len(replay.ComputeColumns(program, fundingColumn, fillMode, market)))
			}
			_, err = replay.ComputeStepPeriods(series, widest, len(program.Params) > 0, 1)
		}
	default:
		end, generations, err = s.Resolver.ReplayWindow(ctx, scoped, resolved, program, start, end, s.nowTime())
	}
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	bars, err := period.ReplayBars(resolved.Calendar, resolved.Bar, start, end, input.DefaultReplayMaxBars)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
	}
	if len(bars) == 0 {
		return &strategypb.StartReplayRsp{RetInfo: invalid(errors.New("回放区间内没有完整的 bar"))}, nil
	}
	if strategy.IsPool() {
		if err := input.CheckPoolReplayStart(resolved, *strategy.Pool, bars[0]); err != nil {
			return &strategypb.StartReplayRsp{RetInfo: invalid(err)}, nil
		}
	}
	replayID, err := store.NewID()
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: failure(err)}, nil
	}
	bindings := resolved.AllTaskBindings()
	replayTasks := make(map[string]store.ReplayTask, len(bindings))
	for key, task := range bindings {
		replayTasks[key] = store.ReplayTask{FactorTaskID: task.FactorTaskID, DatasetID: task.DatasetID, ViewGeneration: generations[key]}
	}
	replay := store.Replay{ReplayID: replayID, StrategyID: source.strategyID, InstanceID: source.instanceID, SessionID: source.sessionID, DSLYaml: source.dslYaml, DSLHash: dsl.Hash([]byte(source.dslYaml)), Calendar: resolved.Calendar, Bar: resolved.Bar, SpaceID: scoped, Tasks: replayTasks, Input: inputSource, FillMode: fillMode, CompactBars: req.GetCompactBars(), StartTime: start, EndTime: end, SpotFeeBps: req.GetSpotFeeBps(), SwapFeeBps: req.GetSwapFeeBps(), SlippageBps: req.GetSlippageBps(), RebalanceThreshold: req.GetRebalanceThreshold(), FundingColumn: fundingColumn, MembersJSON: membersJSON, Factors: resolved.Factors, CreatedAt: s.nowTime()}
	if err := s.Store.CreateReplay(ctx, replay); err != nil {
		return &strategypb.StartReplayRsp{RetInfo: writeError(err)}, nil
	}
	if s.Replays != nil {
		s.Replays.Wake()
	}
	created, err := s.Store.GetReplay(ctx, replayID)
	if err != nil {
		return &strategypb.StartReplayRsp{RetInfo: failure(err)}, nil
	}
	return &strategypb.StartReplayRsp{RetInfo: success(), Replay: replayProto(created), BarCount: int32(len(bars)), FirstBarEnd: millis(bars[0].BarEnd), LastBarEnd: millis(bars[len(bars)-1].BarEnd)}, nil
}

// replayFillModeOf 确定回放的成交价模式：不写按 close（当期收盘价）；next_open 按次根开盘价（Delay 1）成交。
func replayFillModeOf(raw string) (string, error) {
	mode := strings.TrimSpace(raw)
	if mode == "" {
		return store.ReplayFillClose, nil
	}
	if mode != store.ReplayFillClose && mode != store.ReplayFillNextOpen {
		return "", fmt.Errorf("fill_mode 只能是 %s（当期收盘价）或 %s（次根开盘价）", store.ReplayFillClose, store.ReplayFillNextOpen)
	}
	return mode, nil
}

// replayInputOf 确定回放主帧的输入来源：不写按 view；声明了 factor_params 的策略必须用 compute（可变成员的参数随策略逐期变化，
// View 里的历史值是按当时提交的参数算的）；compute 不支持策略池。其余限制要等解析出绑定后再查（见 checkComputeReplay）。
func replayInputOf(raw string, strategy dsl.Strategy) (string, error) {
	source := strings.TrimSpace(raw)
	if source == "" {
		source = store.ReplayInputView
	}
	if source != store.ReplayInputView && source != store.ReplayInputCompute {
		return "", fmt.Errorf("input 只能是 %s（读结果 View）或 %s（因子现算）", store.ReplayInputView, store.ReplayInputCompute)
	}
	if len(strategy.FactorParams) > 0 && source != store.ReplayInputCompute {
		return "", errors.New("声明了 factor_params 的策略只能用“因子现算”来源回放（input=compute）：可变成员的参数随策略逐期变化，View 里的历史值是按当时提交的参数算的")
	}
	if source == store.ReplayInputCompute && strategy.IsPool() {
		return "", errors.New("“因子现算”来源不支持策略池，策略池请用 View 来源回放")
	}
	return source, nil
}

// checkComputeReplay 是“因子现算”来源在解析出绑定后的限制：不支持股票市场（引擎回放的计算核心没有核对过交易日历与午休）。
// 现货加永续两个主帧任务时每个任务在引擎上各开一个会话。
func checkComputeReplay(resolved input.Resolved) error {
	if resolved.Calendar != period.DefaultCalendar || resolved.Market.Has(dsl.MarketEquity) {
		return fmt.Errorf("“因子现算”来源暂不支持股票市场（日历 %s）：请用 View 来源回放", resolved.Calendar)
	}
	return nil
}

// replayInput 是被回放的 DSL 文本及其来源。
type replayInput struct {
	dslYaml    string
	strategyID *string
	instanceID *string
	sessionID  *string
	// instanceTasks 是从实例发起时实例关联的因子任务（市场 → 任务）；其他来源为 nil。
	instanceTasks map[string]string
	// membersJSON 是从策略池实例发起时会话固化的成员快照：回放实例在跑（或最后在跑）的成员版本，而不是成员的当前定义。
	membersJSON string
}

// replaySource 按 strategy_id、dsl_yaml、instance_id 三选一确定被回放的 DSL 文本：定义当前的版本、给定文本，
// 或实例当前会话（停用时为最近一次会话）固化的版本——后者与实例在跑或最后在跑的策略一致。
// 请求本身的问题标成 badRequestError，读库故障原样返回，由调用方用 lookupError 映射。
func (s *Service) replaySource(ctx context.Context, scoped string, req *strategypb.StartReplayReq) (replayInput, error) {
	strategyID := strings.TrimSpace(req.GetStrategyId())
	instanceID := strings.TrimSpace(req.GetInstanceId())
	text := req.GetDslYaml()
	given := 0
	for _, value := range []string{strategyID, instanceID, strings.TrimSpace(text)} {
		if value != "" {
			given++
		}
	}
	if given != 1 {
		return replayInput{}, &badRequestError{errors.New("strategy_id、dsl_yaml、instance_id 必须且只能给出其一")}
	}
	switch {
	case strategyID != "":
		def, err := s.Store.GetDefinition(ctx, strategyID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && def.DeletedAt != nil) {
			return replayInput{}, &badRequestError{fmt.Errorf("策略定义 %s 不存在", strategyID)}
		}
		if err != nil {
			return replayInput{}, err
		}
		return replayInput{dslYaml: def.DSLYaml, strategyID: &def.StrategyID}, nil
	case instanceID != "":
		instance, err := s.Store.GetInstance(ctx, instanceID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && instance.SpaceID != scoped) {
			return replayInput{}, &badRequestError{fmt.Errorf("实例 %s 不存在或不在当前空间", instanceID)}
		}
		if err != nil {
			return replayInput{}, err
		}
		sessionID := ""
		if instance.SessionID != nil {
			sessionID = *instance.SessionID
		} else if sessions, err := s.Store.ListSessions(ctx, instance.InstanceID); err == nil && len(sessions) > 0 {
			sessionID = sessions[0].SessionID
		}
		if sessionID == "" {
			return replayInput{}, &badRequestError{fmt.Errorf("实例 %s 还没有启用过，没有可回放的会话版本", instanceID)}
		}
		session, err := s.Store.GetSession(ctx, sessionID)
		if err != nil {
			return replayInput{}, err
		}
		version, err := s.Store.GetDefinitionVersion(ctx, session.DSLHash)
		if err != nil {
			return replayInput{}, err
		}
		return replayInput{dslYaml: version.DSLYaml, strategyID: &instance.StrategyID, instanceID: &instance.InstanceID, sessionID: &sessionID, instanceTasks: instance.FactorTasks, membersJSON: session.MembersJSON}, nil
	default:
		return replayInput{dslYaml: text}, nil
	}
}

// replayPoolMembers 返回策略池回放的成员定义：从实例发起时取会话固化的成员快照，其余来源取成员的当前定义（并核对都能进池）。
func (s *Service) replayPoolMembers(ctx context.Context, source replayInput, strategy dsl.Strategy) ([]input.PoolMemberDef, error) {
	if source.instanceID != nil {
		members, err := input.PoolMemberDefs(source.membersJSON)
		if err != nil {
			return nil, fmt.Errorf("实例 %s 的会话：%w", *source.instanceID, err)
		}
		return members, nil
	}
	return s.checkPool(ctx, strategy)
}

func (s *Service) scopedReplay(ctx context.Context, replayID string) (store.Replay, error) {
	scoped, err := requireSpaceID(ctx)
	if err != nil {
		return store.Replay{}, &badRequestError{err}
	}
	if strings.TrimSpace(replayID) == "" {
		return store.Replay{}, &badRequestError{errors.New("replay_id 不能为空")}
	}
	replay, err := s.Store.GetReplay(ctx, replayID)
	if err != nil {
		return store.Replay{}, err
	}
	if replay.SpaceID != scoped {
		return store.Replay{}, &badRequestError{errors.New("回放不在当前空间")}
	}
	return replay, nil
}

func (s *Service) GetReplay(ctx context.Context, req *strategypb.GetReplayReq) (*strategypb.GetReplayRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.GetReplayRsp{RetInfo: failure(err)}, nil
	}
	replay, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.GetReplayRsp{RetInfo: lookupError(err)}, nil
	}
	return &strategypb.GetReplayRsp{RetInfo: success(), Replay: replayProto(replay)}, nil
}

func (s *Service) ListReplays(ctx context.Context, req *strategypb.ListReplaysReq) (*strategypb.ListReplaysRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.ListReplaysRsp{RetInfo: failure(err)}, nil
	}
	scoped, err := requireSpaceID(ctx)
	if err != nil {
		return &strategypb.ListReplaysRsp{RetInfo: invalid(err)}, nil
	}
	page, size := pageValues(req.GetPage())
	replays, total, err := s.Store.ListReplays(ctx, scoped, (page-1)*size, size)
	if err != nil {
		return &strategypb.ListReplaysRsp{RetInfo: failure(err)}, nil
	}
	// 列表不带 DSL 全文（存储层不读取），详情用 GetReplay 读取。
	items := make([]*strategypb.Replay, 0, len(replays))
	for _, replay := range replays {
		items = append(items, replayProto(replay))
	}
	return &strategypb.ListReplaysRsp{RetInfo: success(), Replays: items, PageResult: pageResult(page, size, total)}, nil
}

func (s *Service) ListReplayBars(ctx context.Context, req *strategypb.ListReplayBarsReq) (*strategypb.ListReplayBarsRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.ListReplayBarsRsp{RetInfo: failure(err)}, nil
	}
	replay, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.ListReplayBarsRsp{RetInfo: lookupError(err)}, nil
	}
	// 完整记录含目标与持仓 JSON，每页最多 100 根，避免报文超过网关的大小上限；brief 只有曲线与摘要字段，每页最多 5000 根。
	page, size := pageValues(req.GetPage())
	limit := 100
	if req.GetBrief() {
		limit = 5000
	}
	if req.GetPage() != nil && req.GetPage().GetSize() > 0 {
		size = int(req.GetPage().GetSize())
	}
	size = min(size, limit)
	bars, total, err := s.Store.ListReplayBars(ctx, replay.ReplayID, (page-1)*size, size, req.GetBrief())
	if err != nil {
		return &strategypb.ListReplayBarsRsp{RetInfo: failure(err)}, nil
	}
	items := make([]*strategypb.ReplayBar, 0, len(bars))
	for _, bar := range bars {
		items = append(items, replayBarProto(bar))
	}
	return &strategypb.ListReplayBarsRsp{RetInfo: success(), Bars: items, PageResult: pageResult(page, size, total)}, nil
}

func (s *Service) ListReplayInstrumentEvents(ctx context.Context, req *strategypb.ListReplayInstrumentEventsReq) (*strategypb.ListReplayInstrumentEventsRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: failure(err)}, nil
	}
	replay, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: lookupError(err)}, nil
	}
	instrumentID := strings.TrimSpace(req.GetInstrumentId())
	if instrumentID == "" {
		return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: invalid(errors.New("instrument_id 不能为空"))}, nil
	}
	market, err := resolveReplayEventMarket(replay.Tasks, req.GetMarket())
	if err != nil {
		return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: invalid(err)}, nil
	}
	events, err := s.Store.ListReplayInstrumentEvents(ctx, replay.ReplayID, instrumentID, market)
	if err != nil {
		return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: failure(err)}, nil
	}
	items := make([]*strategypb.ReplayInstrumentEvent, 0, len(events))
	for _, ev := range events {
		var barStart time.Time
		if replay.Bar != "" {
			if bounds, boundErr := period.FromBarEnd(replay.Calendar, replay.Bar, ev.BarEndTime); boundErr == nil {
				barStart = bounds.StorageStart
			}
		}
		items = append(items, replayInstrumentEventProto(ev, barStart))
	}
	return &strategypb.ListReplayInstrumentEventsRsp{RetInfo: success(), Events: items}, nil
}

// resolveReplayEventMarket 解析单标的信号查询的市场：显式给出时校验取值合法；省略时单市场回放自动取唯一主市场，
// 多市场回放要求调用方明确指定市场以隔离同标的现货与永续持仓。
func resolveReplayEventMarket(tasks map[string]store.ReplayTask, raw string) (string, error) {
	market := strings.ToLower(strings.TrimSpace(raw))
	if market != "" {
		switch market {
		case dsl.MarketSpot, dsl.MarketSwap, dsl.MarketEquity:
			return market, nil
		default:
			return "", fmt.Errorf("market %q 无效：只能是 spot、swap 或 equity", raw)
		}
	}
	var mainMarkets []string
	for _, key := range []string{dsl.MarketSpot, dsl.MarketSwap, dsl.MarketEquity} {
		if _, ok := tasks[key]; ok {
			mainMarkets = append(mainMarkets, key)
		}
	}
	if len(mainMarkets) == 1 {
		return mainMarkets[0], nil
	}
	if len(mainMarkets) > 1 {
		return "", fmt.Errorf("多市场回放（%s）查询单标的信号必须指定 market", strings.Join(mainMarkets, "、"))
	}
	return "", errors.New("缺少市场参数 market")
}

func (s *Service) CancelReplay(ctx context.Context, req *strategypb.CancelReplayReq) (*strategypb.CancelReplayRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.CancelReplayRsp{RetInfo: failure(err)}, nil
	}
	replay, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.CancelReplayRsp{RetInfo: lookupError(err)}, nil
	}
	if err := s.Store.CancelReplay(ctx, replay.ReplayID, s.nowTime()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &strategypb.CancelReplayRsp{RetInfo: invalid(fmt.Errorf("回放 %s 不在可取消的状态", replay.ReplayID))}, nil
		}
		return &strategypb.CancelReplayRsp{RetInfo: failure(err)}, nil
	}
	cancelled, err := s.Store.GetReplay(ctx, replay.ReplayID)
	if err != nil {
		return &strategypb.CancelReplayRsp{RetInfo: failure(err)}, nil
	}
	return &strategypb.CancelReplayRsp{RetInfo: success(), Replay: replayProto(cancelled)}, nil
}

func (s *Service) PinReplay(ctx context.Context, req *strategypb.PinReplayReq) (*strategypb.PinReplayRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.PinReplayRsp{RetInfo: failure(err)}, nil
	}
	if req == nil {
		return &strategypb.PinReplayRsp{RetInfo: invalid(errNilRequest)}, nil
	}
	target, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.PinReplayRsp{RetInfo: lookupError(err)}, nil
	}
	if err := s.Store.SetReplayPinned(ctx, target.ReplayID, req.GetPinned(), s.nowTime()); err != nil {
		return &strategypb.PinReplayRsp{RetInfo: failure(err)}, nil
	}
	updated, err := s.Store.GetReplay(ctx, target.ReplayID)
	if err != nil {
		return &strategypb.PinReplayRsp{RetInfo: failure(err)}, nil
	}
	return &strategypb.PinReplayRsp{RetInfo: success(), Replay: replayProto(updated)}, nil
}

func (s *Service) EvaluateReplaySplit(ctx context.Context, req *strategypb.EvaluateReplaySplitReq) (*strategypb.EvaluateReplaySplitRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: failure(err)}, nil
	}
	if req == nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: invalid(errNilRequest)}, nil
	}
	target, err := s.scopedReplay(ctx, req.GetReplayId())
	if err != nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: lookupError(err)}, nil
	}
	splitTime, err := instantOf(req.GetSplitTime(), "split_time")
	if err != nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: invalid(err)}, nil
	}
	bars, err := s.Store.ListAllReplayBarsBrief(ctx, target.ReplayID)
	if err != nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: failure(err)}, nil
	}
	eval, err := replay.EvaluateSplit(target, bars, splitTime)
	if err != nil {
		return &strategypb.EvaluateReplaySplitRsp{RetInfo: invalid(err)}, nil
	}
	return &strategypb.EvaluateReplaySplitRsp{
		RetInfo:                success(),
		SplitTime:              millis(eval.SplitTime),
		InSample:               replaySplitSegmentProto(eval.InSample),
		OutOfSample:            replaySplitSegmentProto(eval.OutOfSample),
		SharpeConsistency:      eval.SharpeConsistency,
		DailySharpeConsistency: eval.DailySharpeConsistency,
		Note:                   eval.Note,
	}, nil
}

func (s *Service) CompareReplays(ctx context.Context, req *strategypb.CompareReplaysReq) (*strategypb.CompareReplaysRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.CompareReplaysRsp{RetInfo: failure(err)}, nil
	}
	if req == nil {
		return &strategypb.CompareReplaysRsp{RetInfo: invalid(errNilRequest)}, nil
	}
	rawIDs := req.GetReplayIds()
	if len(rawIDs) < 2 {
		return &strategypb.CompareReplaysRsp{RetInfo: invalid(errors.New("至少需要 2 条回放才能进行对比"))}, nil
	}
	if len(rawIDs) > replay.MaxCompareReplays {
		return &strategypb.CompareReplaysRsp{RetInfo: invalid(fmt.Errorf("单次最多支持对比 %d 条回放", replay.MaxCompareReplays))}, nil
	}

	seen := make(map[string]struct{}, len(rawIDs))
	entries := make([]replay.CompareEntry, 0, len(rawIDs))
	for _, rawID := range rawIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return &strategypb.CompareReplaysRsp{RetInfo: invalid(errors.New("replay_ids 不能包含空 ID"))}, nil
		}
		if _, dup := seen[id]; dup {
			return &strategypb.CompareReplaysRsp{RetInfo: invalid(fmt.Errorf("replay_ids 包含重复的回放 %s", id))}, nil
		}
		seen[id] = struct{}{}

		target, err := s.scopedReplay(ctx, id)
		if err != nil {
			return &strategypb.CompareReplaysRsp{RetInfo: lookupError(err)}, nil
		}
		bars, err := s.Store.ListAllReplayBarsBrief(ctx, target.ReplayID)
		if err != nil {
			return &strategypb.CompareReplaysRsp{RetInfo: failure(err)}, nil
		}
		entries = append(entries, replay.CompareEntry{Replay: target, Bars: bars})
	}

	result, err := replay.CompareReplays(replay.CompareInput{
		Entries:         entries,
		BenchmarkID:     req.GetBenchmarkId(),
		BaseWeights:     req.GetBaseWeights(),
		CandidateID:     req.GetCandidateId(),
		CandidateWeight: req.GetCandidateWeight(),
	})
	if err != nil {
		return &strategypb.CompareReplaysRsp{RetInfo: invalid(err)}, nil
	}
	return compareReplaysRspProto(result), nil
}
