package fetchplan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/cloud"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/packages/tencentenv"
)

// errBackfillFunctionPending 表示补采函数还在创建或升级：调用方稍后重试。
var errBackfillFunctionPending = errors.New("补采函数还在创建或升级")

// DefaultBackfillReservedConcurrency 是补采函数默认的最大并发实例数，由平台的函数级预留并发硬性限制；
// 可用 scf_plan.backfill_reserved_concurrency 调大（历史补齐的并发是 地域数 ×（它 − 1），留 1 个给实时缺口的补采；账号的预留并发总额不够时不要调大，建函数会报配额超限）。
const DefaultBackfillReservedConcurrency = 5

// BackfillFunctionName 返回某行情市场（市场键）在某地域的补采函数名：moox-<空间>-<数据源>-<品种>-<地域>-backfill。
// 每家数据源各有自己的补采函数，补采名额与冷却按函数计，一家被某地域出口拒绝不影响另一家。
func BackfillFunctionName(spaceID, marketKey, region string) string {
	return tencentenv.FunctionNamePrefix + planFunctionStem(spaceID, marketKey, region) + "-" + backfillNameSuffix
}

// backfillNameSuffix 是补采函数名的末段（定时函数名的末段是序号）。
const backfillNameSuffix = "backfill"

// isBackfillFunctionName 按末段判断是不是补采函数（命名空间里的其余函数都是定时函数）。
func isBackfillFunctionName(name string) bool {
	return strings.HasSuffix(name, "-"+backfillNameSuffix)
}

// BackfillRegion 返回某市场补采函数所在的地域：配置了 backfill_region 就用它（与定时函数分开地域，补采重发不占定时函数
// 那批出口地址），否则是市场白名单中的第一个地域。
func (r *PlanReconciler) BackfillRegion(marketType string) (string, bool) {
	regions := r.Options.Markets[strings.ToLower(marketType)]
	if len(regions) == 0 {
		return "", false
	}
	if r.Options.BackfillRegion != "" {
		return r.Options.BackfillRegion, true
	}
	return regions[0], true
}

// BackfillRegions 返回某市场补采函数可用的全部地域，见 PlanOptions.BackfillRegions。
func (r *PlanReconciler) BackfillRegions(marketType string) []string {
	return r.Options.BackfillRegions(marketType)
}

// BackfillRegions 返回某市场补采函数可用的全部地域（升序去重）；市场没有配云函数地域时为空。
// 平时的补采（补缺口、强制重拉）只用 BackfillRegion 一个地域；历史补齐把分块按这些地域轮流派发，出口地址分散，
// 按出口 IP 限频的行情源能分摊开，某个地域的出口被行情源拒绝（补采函数冷却）时分块转到其他地域接着补。
// 配了 backfill_region 时它也在其中：2026-11-30 港股补历史只在南京，东方财富拒绝南京出口后整段补不下去。
func (o PlanOptions) BackfillRegions(marketType string) []string {
	listed := o.Markets[strings.ToLower(marketType)]
	if len(listed) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	var regions []string
	for _, region := range append([]string{o.BackfillRegion}, listed...) {
		if region == "" {
			continue
		}
		if _, ok := seen[region]; !ok {
			seen[region] = struct{}{}
			regions = append(regions, region)
		}
	}
	sort.Strings(regions)
	return regions
}

// MaxFunctionNameLength 是腾讯云函数名的长度上限（2～60 个字符，见官方 CreateFunction 文档）。
const MaxFunctionNameLength = 60

// CheckFunctionNames 检查某行情市场在本空间会建出的云函数名不超过腾讯云的上限（建任务时调用，不在计划生成里拒绝）。
// 补采函数名比同地域的定时函数名长（末段 backfill 对三位序号），补采地域又包含定时函数的全部地域，所以只算补采函数名；
// 品种没配云函数地域时不建函数，不检查。
func (o PlanOptions) CheckFunctionNames(provider, marketType string) error {
	key := marketfetch.MarketKey(provider, marketType)
	for _, region := range o.BackfillRegions(marketType) {
		if name := BackfillFunctionName(o.SpaceID, key, region); len(name) > MaxFunctionNameLength {
			return fmt.Errorf("数据源 %s 的 %s 在地域 %s 的云函数名 %s 有 %d 个字符，超过腾讯云的上限 %d 个字符，建不出来；请换用更短的空间 ID",
				provider, marketType, region, name, len(name), MaxFunctionNameLength)
		}
	}
	return nil
}

// BackfillReservedConcurrency 是本空间补采函数的最大并发实例数。
func (r *PlanReconciler) BackfillReservedConcurrency() int {
	if r.Options.BackfillReservedConcurrency > 0 {
		return r.Options.BackfillReservedConcurrency
	}
	return DefaultBackfillReservedConcurrency
}

// backfillRef 返回某行情市场补采函数在云上的位置（补采函数不分片，在本空间的命名空间里）。
func (r *PlanReconciler) backfillRef(marketKey, region string) cloud.FunctionRef {
	return cloud.FunctionRef{AccountID: r.Deploy.CloudAccountID, Region: region, Namespace: tencentenv.PlanNamespace(r.SpaceID), Name: BackfillFunctionName(r.SpaceID, marketKey, region)}
}

// backfillSpec 是补采函数的期望内容：不带定时器与采集计划，同步调用，预留并发份内存硬性限制并发实例数。
func (r *PlanReconciler) backfillSpec(ref cloud.FunctionRef, access map[string]string) (cloud.FunctionSpec, error) {
	network, ok := r.Deploy.Networks[ref.Region]
	if !ok {
		return cloud.FunctionSpec{}, fmt.Errorf("region %s has no network configured", ref.Region)
	}
	if err := network.Check(); err != nil {
		return cloud.FunctionSpec{}, fmt.Errorf("region %s: %w", ref.Region, err)
	}
	environment := map[string]string{"MOOX_MARKET_FETCH_MODE": "backfill", "MOOX_FETCH_TIMEOUT_SECONDS": strconv.Itoa(tencentenv.CollectorTimerTimeoutSeconds)}
	for _, key := range []string{"MOOX_ENTRY_ADDRESS", "MOOX_ENTRY_HOST", "MOOX_CALLER", "MOOX_CALLER_KEY_ID", "MOOX_CALLER_KEY"} {
		if value, ok := access[key]; ok {
			environment[key] = value
		}
	}
	for key, value := range r.Deploy.BaseEnvironment {
		if _, set := environment[key]; !set {
			environment[key] = value
		}
	}
	memory := r.memoryMB()
	return cloud.FunctionSpec{
		Ref: ref, Environment: environment, MemoryMB: int64(memory), TimeoutS: tencentenv.CollectorTimerTimeoutSeconds,
		VPCID: network.VPCID, SubnetID: network.SubnetID, ReservedMem: int64(r.BackfillReservedConcurrency() * memory),
	}, nil
}

// EnsureBackfillFunctionIn 保证计划市场在指定地域的补采函数就绪（与定时函数同一代码包，不带定时器），返回函数名；
// 地域必须是该品种的 BackfillRegions 之一（历史补齐按地域轮流派发分块）。
// 就绪缓存里已有它、并且代码包与外部入口指纹（外部入口与调用方身份）都没变就直接返回；否则没有操作在跑就起一个 Ensure，
// 本次调用等一会儿，做完了就返回函数名，还在做就返回“仍在创建”（errBackfillFunctionPending），调用方下一轮再试。
// 补采函数没有定时器，暂停期间照常创建（恢复追赶时系统暂停还开着，补采却要跑）。
func (r *PlanReconciler) EnsureBackfillFunctionIn(ctx context.Context, market marketfetch.PlanMarket, region string) (string, error) {
	if !slices.Contains(r.BackfillRegions(market.MarketType), region) {
		return "", fmt.Errorf("region %s is not a backfill region of market %s", region, market.MarketType)
	}
	if err := r.refreshPackage(ctx); err != nil {
		return "", err
	}
	if r.Entry == nil {
		return "", errors.New("SCF entry environment is required")
	}
	access, err := r.Entry(region)
	if err != nil {
		return "", err
	}
	ref := r.backfillRef(market.Key(), region)
	name := ref.Name
	fingerprint := backfillEntryFingerprint(access)
	key := opKeyBackfill + "|" + fingerprint
	r.readMu.Lock()
	if r.backfillRefs == nil {
		r.backfillRefs = map[string]cloud.FunctionRef{}
	}
	r.backfillRefs[name] = ref
	r.readMu.Unlock()
	r.backfillMu.Lock()
	// 持有补采锁之后才读取目标代码包：在锁外读取，较早读到旧包的调用等到锁后会把已升级的函数降回旧版本。
	pkg := r.packageID()
	ready := func(currentPkg string) bool {
		return currentPkg != "" && r.backfillReady[name] == currentPkg+"|"+fingerprint
	}
	settleLocked := func(op *functionOp) error {
		if op.err != nil {
			return fmt.Errorf("ensure backfill function %s: %w", name, op.err)
		}
		r.markBackfillReady(name, op.packageID+"|"+fingerprint)
		return nil
	}
	if ready(pkg) {
		r.backfillMu.Unlock()
		return name, nil
	}
	if op := r.ops().take(refKey(ref), key); op != nil {
		if err := settleLocked(op); err != nil {
			r.backfillMu.Unlock()
			return "", err
		}
		if ready(pkg) {
			r.backfillMu.Unlock()
			return name, nil
		}
	}
	if r.ops().busy(refKey(ref)) {
		r.backfillMu.Unlock()
		return "", fmt.Errorf("backfill function %s: %w", name, errBackfillFunctionPending)
	}
	spec, err := r.backfillSpec(ref, access)
	if err != nil {
		r.backfillMu.Unlock()
		return "", err
	}
	op, err := r.ops().start(refKey(ref), key, false, func(ctx context.Context, op *functionOp) error {
		spec, err := r.withPackage(ctx, op, spec)
		if err != nil {
			return err
		}
		return r.Cloud.Ensure(ctx, spec)
	})
	if err != nil {
		r.backfillMu.Unlock()
		return "", fmt.Errorf("backfill function %s: %w", name, err)
	}
	r.backfillMu.Unlock()

	// 在锁外等待云端操作完成（最长约 50s），避免阻塞其他地域/市场的补采调用及删除清理。
	r.ops().wait(ctx, []*functionOp{op}, r.roundWait(ctx))

	r.backfillMu.Lock()
	defer r.backfillMu.Unlock()
	done := r.ops().take(refKey(ref), key)
	if done == nil {
		if op.finished() && op.err != nil {
			return "", fmt.Errorf("ensure backfill function %s: %w", name, op.err)
		}
		// 等待结束与重新加锁之间可能已被其他并发调用取走并标记就绪；
		// 仅在缓存已确认匹配最新代码包与指纹时返回就绪，防止误报中途已被删除的函数。
		if ready(r.packageID()) {
			return name, nil
		}
		return "", fmt.Errorf("backfill function %s: %w", name, errBackfillFunctionPending)
	}
	if err := settleLocked(done); err != nil {
		return "", err
	}
	return name, nil
}

// backfillEntryFingerprint 由外部入口地址、实例、调用方与密钥 ID 算出指纹，不含密钥本身。
func backfillEntryFingerprint(access map[string]string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{access["MOOX_ENTRY_ADDRESS"], access["MOOX_ENTRY_HOST"], access["MOOX_CALLER"], access["MOOX_CALLER_KEY_ID"]}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// markBackfillReady 记下补采函数已确认的“代码包|外部入口指纹”。
func (r *PlanReconciler) markBackfillReady(name, key string) {
	if r.backfillReady == nil {
		r.backfillReady = map[string]string{}
	}
	r.backfillReady[name] = key
}
