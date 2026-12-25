// Package rpc 实现 StrategyMgr 管理接口：定义、实例、结果、回放与试算。
package rpc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/tradeowner"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// Resolver 解析绑定、装配最新周期（试算）并校验回放区间。
type Resolver interface {
	// Resolve 按登记的因子任务（任务键 → 任务，附加来源的键是 来源名:市场）解析绑定（只读，不关联任务；校验与研究回放用）。
	Resolve(ctx context.Context, spaceID string, tasks map[string]string, strategy dsl.Strategy) (input.Resolved, *dsl.Program, error)
	// ResolveInstance 启用实例时的解析：任务都要已启用，解析绑定通过之后，声明了 factor_params 的策略才把主帧任务与实例永久关联（幂等）。
	ResolveInstance(ctx context.Context, instanceID, spaceID string, tasks map[string]string, strategy dsl.Strategy) (input.Resolved, *dsl.Program, error)
	// ResolvePoolInstance 是策略池启用时的解析：不关联任务（策略池不能写 factor_params），任务都要已启用，绑定按成员分别解析。
	ResolvePoolInstance(ctx context.Context, instanceID, spaceID string, tasks map[string]string, pool dsl.Strategy, members []input.PoolMemberDef) (input.PoolResolved, error)
	// ResolvePool 解析策略池的绑定（只读，不关联任务；校验接口用）。
	ResolvePool(ctx context.Context, spaceID string, taskIDs []string, pool dsl.Strategy, members []input.PoolMemberDef) (input.PoolResolved, error)
	// CheckPoolCoverage 在启用策略池时校验 View 的覆盖：按每个成员的 min_age_bars，以及 View 实际的历史够不够预热。
	CheckPoolCoverage(ctx context.Context, spaceID string, pooled input.PoolResolved, now time.Time) error
	// TaskMarket 返回因子任务的市场（任务结果 View → 数据集 → 源数据集的市场类型）。
	TaskMarket(ctx context.Context, spaceID, taskID string) (string, error)
	// CheckCoverage 在启用时校验 View 的覆盖：A 股行键、min_age_bars 所需的历史。
	CheckCoverage(ctx context.Context, spaceID string, resolved input.Resolved, now time.Time) error
	LoadLatest(ctx context.Context, spaceID string, resolved input.Resolved, program *dsl.Program, now time.Time) (input.Loaded, error)
	// ReplayWindow 校验并截断回放区间，返回截断后的终点与各市场校验所用的活动索引代次（市场 → 代次）。
	ReplayWindow(ctx context.Context, spaceID string, resolved input.Resolved, program *dsl.Program, start, end, now time.Time) (time.Time, map[string]string, error)
	// ComputeReplayWindow 是“因子现算”来源的提交校验：不查主帧 View 的覆盖范围，终点截到最近一根已收盘的 bar 之前；返回截断后的终点、
	// 各任务键的活动索引代次与主帧的序列数（估算单步大小用）。
	ComputeReplayWindow(ctx context.Context, spaceID string, resolved input.Resolved, start, end, now time.Time) (time.Time, map[string]string, int, error)
	// PoolReplayWindow 是策略池回放的区间校验：按每个成员各自的回看要求校验起点、截断终点，返回值同 ReplayWindow。
	PoolReplayWindow(ctx context.Context, spaceID string, pooled input.PoolResolved, start, end, now time.Time) (time.Time, map[string]string, error)
}

// TradeAccounts 是用到的 Trade 组合账户接口（批 3 的 3.6）：启用绑了账户的实例前只读账户核对控制模式与市场；
// 停用后通知 Trade 关闭会话（幂等，不做后台重试）。
type TradeAccounts interface {
	CheckAccount(ctx context.Context, spaceID, logicalAccountID string, markets []string) error
	// CheckPairAccount 是配对策略的账户核对：另外要求只有一个启用的成员，现货对永续的实盘必须是统一账户。
	CheckPairAccount(ctx context.Context, spaceID, logicalAccountID string, markets []string) error
	CloseSession(ctx context.Context, spaceID, logicalAccountID, instanceID, sessionID string, startedAt int64) error
}

// Warmer 管理策略池实例的后台预热：启用成功后开始预热，停用时取消。
type Warmer interface {
	Start(ctx context.Context, instanceID, sessionID string)
	Stop(instanceID string)
	// Blocked 返回实例预热没完成或失败的说明；没有在预热的实例为空串。确认实盘时用来给出拒绝的原因。
	Blocked(instanceID string) string
}

// ReplayWaker 通知回放执行循环有新任务。
type ReplayWaker interface {
	Wake()
}

// Service 实现 StrategyMgr。
type Service struct {
	Store    *store.Store
	Resolver Resolver
	// Trade 为空时不能启用、停用或删除挂过组合账户的实例。
	Trade   TradeAccounts
	Replays ReplayWaker
	// Warmer 为空时不预热（没有策略池的部署）。
	Warmer Warmer
	// Tasks 用于删除实例（以及启用前核对任务还在、标出删除未完成的实例）；为空时不能删除实例。
	Tasks FactorTaskAdmin
	// Lifecycle 是模块的生命周期控制器（GetLifecycle、ControlLifecycle 转给它）；为空时两个方法回答“还没有就绪”。
	Lifecycle *lifecycle.Controller
	// Pending 判断已启用实例本期暂不求值的原因（空表示没有），由 bootstrap 注入历史补齐状态的结论
	// （与监控里的暂停原因同一个判断，见 seeding.Tracker.Bound）；为空时不判断。
	Pending func(spaceID string, resolvedJSON []byte) string
	Now     func() time.Time

	// locks 是按定义 ID 的锁，引用计数归零即删除，不随出现过的定义无限增长。
	locksMu sync.Mutex
	locks   map[string]*strategyLock
}

// strategyLock 是一把定义锁及其当前的持有与等待者数。
type strategyLock struct {
	// token 是容量 1 的信号量：用通道才能在等待期间响应 context 取消（sync.Mutex 的 Lock 不可取消）
	token chan struct{}
	refs  int
}

// instanceProto 把实例转成返回给调用方的结构：字段搬运交给 baseInstanceProto，再统一填上暂不求值的原因（pending_reason）。
// 所有返回实例的接口（创建、启停、确认、查询、列表）都走这里。
func (s *Service) instanceProto(value store.Instance) *strategypb.StrategyInstance {
	item := baseInstanceProto(value)
	item.PendingReason = s.pendingReason(value)
	return item
}

// pendingReason 返回已启用实例暂不求值的原因；没有判断器、实例未启用或还没有绑定解析时为空。
func (s *Service) pendingReason(instance store.Instance) string {
	if s.Pending == nil || !instance.Enabled || len(instance.ResolvedJSON) == 0 {
		return ""
	}
	return s.Pending(instance.SpaceID, instance.ResolvedJSON)
}

func (s *Service) nowTime() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// lockStrategy 串行化同一定义下的修改与实例启停。等待期间响应 ctx：期限到了返回错误并回收引用计数，
// 不会让已超时的 RPC 处理协程继续排队等一个后台长时间持有的锁。
func (s *Service) lockStrategy(ctx context.Context, strategyID string) (func(), error) {
	s.locksMu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*strategyLock)
	}
	lock := s.locks[strategyID]
	if lock == nil {
		lock = &strategyLock{token: make(chan struct{}, 1)}
		s.locks[strategyID] = lock
	}
	lock.refs++
	s.locksMu.Unlock()
	release := func() {
		s.locksMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.locks, strategyID)
		}
		s.locksMu.Unlock()
	}
	select {
	case lock.token <- struct{}{}:
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
	return func() {
		<-lock.token
		release()
	}, nil
}

// lockStrategies 按 ID 排序依次加锁（去重），避免两个请求以相反顺序加锁而死锁。
// 任何一把等待失败都释放已取得的锁。
func (s *Service) lockStrategies(ctx context.Context, strategyIDs ...string) (func(), error) {
	ids := append([]string(nil), strategyIDs...)
	sort.Strings(ids)
	unlocks := make([]func(), 0, len(ids))
	releaseAll := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			continue
		}
		unlock, err := s.lockStrategy(ctx, id)
		if err != nil {
			releaseAll()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return releaseAll, nil
}

// lockInstance 锁住实例当前引用的定义（以及 extra 中的定义，例如改绑的目标），返回拿锁后重读的实例；
// 等锁期间实例被改绑到别的定义时换锁重试。所有修改实例或其会话的路径都经过这里。
func (s *Service) lockInstance(ctx context.Context, instanceID string, extra ...string) (store.Instance, func(), error) {
	instance, err := s.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return store.Instance{}, nil, err
	}
	for attempt := 0; ; attempt++ {
		unlock, lockErr := s.lockStrategies(ctx, append([]string{instance.StrategyID}, extra...)...)
		if lockErr != nil {
			return store.Instance{}, nil, lockErr
		}
		current, err := s.Store.GetInstance(ctx, instanceID)
		if err != nil {
			unlock()
			return store.Instance{}, nil, err
		}
		if current.StrategyID == instance.StrategyID {
			return current, unlock, nil
		}
		unlock()
		if attempt >= 3 {
			return store.Instance{}, nil, errors.New("实例正在被并发修改，请稍后重试")
		}
		instance = current
	}
}

func success() *commonpb.RetInfo {
	return &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS, Msg: "success"}
}

func invalid(err error) *commonpb.RetInfo {
	return &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: publicMessage(err)}
}

func failure(err error) *commonpb.RetInfo {
	if errors.Is(err, store.ErrNotFound) {
		return &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND, Msg: publicMessage(err)}
	}
	return &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: publicMessage(err)}
}

// badRequestError 标记请求本身的问题（缺少空间或 ID、资源不在当前空间、业务输入校验不通过）。
type badRequestError struct{ error }

func (e *badRequestError) Unwrap() error { return e.error }

// lookupError 把查找资源的错误映射为返回码：请求本身的问题 → INVALID_PARAM；
// 记录不存在 → NOT_FOUND；其余（存储错误）→ INNER_ERR。
func lookupError(err error) *commonpb.RetInfo {
	var bad *badRequestError
	if errors.As(err, &bad) {
		return invalid(err)
	}
	return failure(err)
}

// writeError 把写库与校验错误映射为返回码：记录不存在 → NOT_FOUND；定义重复 → CONFLICT；
// 显式标记的请求/业务校验拒绝 → INVALID_PARAM；其余（底层数据库错误、触发器中止、上下文取消/超时）→ INNER_ERR。
func writeError(err error) *commonpb.RetInfo {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return failure(err)
	case errors.Is(err, store.ErrDefinitionExists):
		return &commonpb.RetInfo{Code: commonpb.ErrorCode_CONFLICT, Msg: publicMessage(err)}
	case errors.Is(err, store.ErrInvalid):
		return invalid(err)
	default:
		var bad *badRequestError
		if errors.As(err, &bad) {
			return invalid(err)
		}
		return failure(err)
	}
}

// internalError 标记本服务自身的故障（读写本地库失败、依赖没有接线）：与请求内容无关，不能按参数错误返回。
type internalError struct{ error }

func (e *internalError) Unwrap() error { return e.error }

// internalErr 给本地库等内部调用的错误打上内部故障标记；nil 原样返回。库层显式标记的业务拒绝（store.ErrInvalid）
// 仍由 operationError 按参数错误返回。
func internalErr(err error) error {
	if err == nil {
		return nil
	}
	return &internalError{err}
}

// operationError 给启用、停用这类既查本地库又调上游的操作分类。其中的业务拒绝大多是不带标记的普通错误，所以反过来只认故障：
// 上下文取消或超时、记录不存在、标了 internalError 的本地故障、与 Storage/Factor/Trade 通信失败、上游自己报内部错误
// → 按 failure 返回（NOT_FOUND 或 INNER_ERR）；其余（含显式标记的请求与业务校验拒绝、上游明确的业务拒绝）→ INVALID_PARAM。
func operationError(err error) *commonpb.RetInfo {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failure(err)
	}
	var bad *badRequestError
	if errors.As(err, &bad) || errors.Is(err, store.ErrInvalid) {
		return invalid(err)
	}
	var (
		internal       *internalError
		upstreamDown   *upstream.TransportError
		tradeDown      *tradeowner.TransportError
		upstreamFailed *upstream.ServiceError
		tradeFailed    *tradeowner.ResponseError
	)
	switch {
	case errors.Is(err, store.ErrNotFound),
		errors.As(err, &internal),
		errors.As(err, &upstreamDown),
		errors.As(err, &tradeDown),
		errors.As(err, &upstreamFailed) && upstreamFailed.Code == commonpb.ErrorCode_INNER_ERR,
		errors.As(err, &tradeFailed) && tradeFailed.Code == tradepb.ErrorCode_INNER_ERR:
		return failure(err)
	}
	return invalid(err)
}

// publicMessage 是返回给接口调用方的错误信息：存储驱动、Storage/Factor 与 Trade 传输的原始错误只写日志。
func publicMessage(err error) string {
	message, _ := store.FriendlyMessage(err)
	if raw := rawCause(err); raw != nil && raw.Error() != message && !strings.Contains(message, raw.Error()) {
		log.Warnf("策略接口返回错误：%s；原始错误：%v", message, raw)
	}
	if detail := tradeowner.Detail(err); detail != "" {
		log.Warnf("策略接口返回错误：%s；Trade 的说明：%s", message, detail)
	}
	return message
}

// rawCause 返回错误链最内层的原始错误，用于日志。
func rawCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// requestSpaceID 读取主机网关转发的可信空间（控制台转发时写入元数据，网关原样透传）。
func requestSpaceID(ctx context.Context) string {
	spaceID, _ := spacecontext.FromContext(ctx)
	return spaceID
}

func requireSpaceID(ctx context.Context) (string, error) {
	if value := requestSpaceID(ctx); value != "" {
		return value, nil
	}
	return "", errors.New("缺少 space_id 元数据")
}

func (s *Service) ready() error {
	if s == nil || s.Store == nil {
		return errors.New("策略存储不可用")
	}
	return nil
}

// parseDefinition 解析并校验 DSL 文本，返回策略与内容哈希。
func parseDefinition(raw string) (dsl.Strategy, string, error) {
	if strings.TrimSpace(raw) == "" {
		return dsl.Strategy{}, "", errors.New("dsl_yaml 不能为空")
	}
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		return dsl.Strategy{}, "", err
	}
	return strategy, dsl.Hash([]byte(raw)), nil
}

// CreateStrategy 创建全局策略定义（无空间归属，不要求 X-Space-Id）。
func (s *Service) CreateStrategy(ctx context.Context, req *strategypb.CreateStrategyReq) (*strategypb.CreateStrategyRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.CreateStrategyRsp{RetInfo: failure(err)}, nil
	}
	if req == nil || req.GetStrategy() == nil {
		return &strategypb.CreateStrategyRsp{RetInfo: invalid(errors.New("strategy 不能为空"))}, nil
	}
	strategy, hash, err := parseDefinition(req.GetStrategy().GetDslYaml())
	if err != nil {
		return &strategypb.CreateStrategyRsp{RetInfo: invalid(err)}, nil
	}
	if _, err := s.checkPool(ctx, strategy); err != nil {
		return &strategypb.CreateStrategyRsp{RetInfo: writeError(err)}, nil
	}
	id := strings.TrimSpace(req.GetStrategy().GetStrategyId())
	if id == "" {
		if id, err = store.NewID(); err != nil {
			return &strategypb.CreateStrategyRsp{RetInfo: failure(err)}, nil
		}
	}
	now := s.nowTime()
	def := store.Definition{StrategyID: id, Name: strategy.Name, DSLYaml: req.GetStrategy().GetDslYaml(), DSLHash: hash, CreatedAt: now, UpdatedAt: now}
	if err := s.Store.CreateDefinition(ctx, def); err != nil {
		if errors.Is(err, store.ErrDefinitionExists) {
			return &strategypb.CreateStrategyRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_CONFLICT, Msg: "策略定义 " + id + " 已存在"}}, nil
		}
		return &strategypb.CreateStrategyRsp{RetInfo: writeError(fmt.Errorf("创建策略定义失败：%w", err))}, nil
	}
	return &strategypb.CreateStrategyRsp{RetInfo: success(), Strategy: definitionProto(def)}, nil
}

// UpdateStrategy 修改全局策略定义（无空间归属，不要求 X-Space-Id）。
func (s *Service) UpdateStrategy(ctx context.Context, req *strategypb.UpdateStrategyReq) (*strategypb.UpdateStrategyRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: failure(err)}, nil
	}
	if req == nil || strings.TrimSpace(req.GetStrategyId()) == "" {
		return &strategypb.UpdateStrategyRsp{RetInfo: invalid(errors.New("strategy_id 不能为空"))}, nil
	}
	strategy, hash, err := parseDefinition(req.GetDslYaml())
	if err != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: invalid(err)}, nil
	}
	if _, err := s.checkPool(ctx, strategy); err != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: writeError(err)}, nil
	}
	unlock, lockErr := s.lockStrategy(ctx, req.GetStrategyId())
	if lockErr != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: failure(lockErr)}, nil
	}
	defer unlock()
	def := store.Definition{StrategyID: req.GetStrategyId(), Name: strategy.Name, DSLYaml: req.GetDslYaml(), DSLHash: hash, UpdatedAt: s.nowTime()}
	if err := s.Store.UpdateDefinition(ctx, def); err != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: writeError(err)}, nil
	}
	updated, err := s.Store.GetDefinition(ctx, req.GetStrategyId())
	if err != nil {
		return &strategypb.UpdateStrategyRsp{RetInfo: failure(err)}, nil
	}
	return &strategypb.UpdateStrategyRsp{RetInfo: success(), Strategy: definitionProto(updated)}, nil
}

// GetStrategy 读取全局策略定义及其纯 DSL 推导的任务要求（space_optional：不要求 X-Space-Id，不查依赖空间的外部任务）。
func (s *Service) GetStrategy(ctx context.Context, req *strategypb.GetStrategyReq) (*strategypb.GetStrategyRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.GetStrategyRsp{RetInfo: failure(err)}, nil
	}
	if req == nil || strings.TrimSpace(req.GetStrategyId()) == "" {
		return &strategypb.GetStrategyRsp{RetInfo: invalid(errors.New("strategy_id 不能为空"))}, nil
	}
	def, err := s.Store.GetDefinition(ctx, req.GetStrategyId())
	if err != nil {
		return &strategypb.GetStrategyRsp{RetInfo: failure(err)}, nil
	}
	rsp := &strategypb.GetStrategyRsp{RetInfo: success(), Strategy: definitionProto(def)}
	if strategy, err := dsl.Parse([]byte(def.DSLYaml)); err == nil {
		rsp.Requirement = s.taskRequirement(ctx, strategy)
	}
	return rsp, nil
}

// ListStrategies 分页列出全局策略定义（无空间归属，不要求 X-Space-Id）。
func (s *Service) ListStrategies(ctx context.Context, req *strategypb.ListStrategiesReq) (*strategypb.ListStrategiesRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.ListStrategiesRsp{RetInfo: failure(err)}, nil
	}
	defs, err := s.Store.ListDefinitions(ctx)
	if err != nil {
		return &strategypb.ListStrategiesRsp{RetInfo: failure(err)}, nil
	}
	page, size, start, end := pageBounds(req.GetPage(), len(defs))
	items := make([]*strategypb.Strategy, 0, end-start)
	for _, def := range defs[start:end] {
		items = append(items, definitionProto(def))
	}
	return &strategypb.ListStrategiesRsp{RetInfo: success(), Strategies: items, PageResult: pageResult(page, size, int64(len(defs)))}, nil
}

// DeleteStrategy 软删除全局策略定义（无空间归属，不要求 X-Space-Id）。
func (s *Service) DeleteStrategy(ctx context.Context, req *strategypb.DeleteStrategyReq) (*strategypb.DeleteStrategyRsp, error) {
	if err := s.ready(); err != nil {
		return &strategypb.DeleteStrategyRsp{RetInfo: failure(err)}, nil
	}
	if req == nil || strings.TrimSpace(req.GetStrategyId()) == "" {
		return &strategypb.DeleteStrategyRsp{RetInfo: invalid(errors.New("strategy_id 不能为空"))}, nil
	}
	unlock, lockErr := s.lockStrategy(ctx, req.GetStrategyId())
	if lockErr != nil {
		return &strategypb.DeleteStrategyRsp{RetInfo: failure(lockErr)}, nil
	}
	defer unlock()
	if err := s.Store.SoftDeleteDefinition(ctx, req.GetStrategyId(), s.nowTime()); err != nil {
		return &strategypb.DeleteStrategyRsp{RetInfo: writeError(err)}, nil
	}
	return &strategypb.DeleteStrategyRsp{RetInfo: success()}, nil
}

// poolMemberDefs 读取策略池各成员引用的策略定义（成员必须存在、没有被删除），解析出成员的 DSL；不是策略池时返回 nil。
func (s *Service) poolMemberDefs(ctx context.Context, pool dsl.Strategy) ([]input.PoolMemberDef, error) {
	if !pool.IsPool() {
		return nil, nil
	}
	defs := make([]input.PoolMemberDef, 0, len(pool.Pool.Members))
	for _, member := range pool.Pool.Members {
		def, err := s.Store.GetDefinition(ctx, member.StrategyID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && def.DeletedAt != nil) {
			return nil, &badRequestError{fmt.Errorf("成员 %s 引用的策略 %s 不存在", member.ID, member.StrategyID)}
		}
		if err != nil {
			return nil, err
		}
		strategy, err := dsl.Parse([]byte(def.DSLYaml))
		if err != nil {
			return nil, &badRequestError{fmt.Errorf("成员 %s 引用的策略 %s 的 DSL 无效：%w", member.ID, member.StrategyID, err)}
		}
		defs = append(defs, input.PoolMemberDef{ID: member.ID, StrategyID: member.StrategyID, DSLYaml: def.DSLYaml, DSLHash: def.DSLHash, Strategy: strategy})
	}
	return defs, nil
}

// checkPool 在保存与校验策略池时核对成员：都存在、都能进池（不嵌套、没有 factor_params、周期一致；没写 market 的成员保存时放行，启用时按绑定的任务判断），
// 返回成员定义。不是策略池时什么也不做。
func (s *Service) checkPool(ctx context.Context, strategy dsl.Strategy) ([]input.PoolMemberDef, error) {
	members, err := s.poolMemberDefs(ctx, strategy)
	if err != nil || members == nil {
		return nil, err
	}
	strategies := make(map[string]dsl.Strategy, len(members))
	for _, member := range members {
		strategies[member.ID] = member.Strategy
	}
	if _, err := dsl.ValidatePoolMembers(strategy, strategies); err != nil {
		return nil, &badRequestError{err}
	}
	return members, nil
}
