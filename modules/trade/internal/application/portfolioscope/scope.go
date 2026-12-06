// Package portfolioscope 把“按单个组合、一个标签或某个环境确定一组组合”的解析收成一处：
// 跨组合敞口、持仓复盘、盈亏贡献榜、现金流、绩效净值都从这里取范围，入参校验、标签成员展开、
// 环境结算币推导的口径一致。
package portfolioscope

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// Kind 是一种范围写法。
type Kind string

const (
	// KindLogical 是按单个组合。
	KindLogical Kind = "logical_account_id"
	// KindTag 是按一个组合标签。
	KindTag Kind = "tag_id"
	// KindEnvironment 是按某个账户环境里同一结算币的全部组合。
	KindEnvironment Kind = "environment"
)

// Query 是范围入参：Accepts 列出这次查询接受的写法，入参必须正好给一种。
type Query struct {
	SpaceID          string
	LogicalAccountID string
	TagID            string
	Environment      string
	// SettlementAsset 按环境解析时用来挑结算币；环境里只有一种结算币时可以不填。
	SettlementAsset string
	// Accepts 按提示文案里出现的顺序给，例如 KindLogical、KindTag、KindEnvironment。
	Accepts []Kind
}

// Scope 是解析出来的一组组合。
type Scope struct {
	// IDs 是范围内的组合 ID（按升序）。
	IDs []string
	// ByID 按组合 ID 索引范围内的组合。
	ByID map[string]store.LogicalAccountRecord
	// Environment 是范围的账户环境：按组合或标签解析时取范围内第一个组合的环境。
	Environment string
	// SettlementAsset 是范围的结算币（大写）。
	SettlementAsset string
}

// Resolve 解析范围。按标签解析时，标签里已经不存在的组合成员直接去掉。
// 按环境解析时，环境里有多种结算币而入参没指定 settlement_asset 的报错。
func Resolve(ctx context.Context, ro *store.Store, q Query) (Scope, error) {
	spaceID := strings.TrimSpace(q.SpaceID)
	logicalID := strings.TrimSpace(q.LogicalAccountID)
	tagID := strings.TrimSpace(q.TagID)
	env := strings.ToUpper(strings.TrimSpace(q.Environment))
	settlementFilter := strings.ToUpper(strings.TrimSpace(q.SettlementAsset))
	if spaceID == "" {
		return Scope{}, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	given := map[Kind]string{KindLogical: logicalID, KindTag: tagID, KindEnvironment: env}
	selected, err := checkExactlyOne(q.Accepts, given)
	if err != nil {
		return Scope{}, err
	}
	if env != "" && !validEnvironment(env) {
		return Scope{}, fmt.Errorf("%w: 无效的账户环境 %q", store.ErrInvalidRecord, env)
	}

	// 按 checkExactlyOne 选中的写法解析，避免这里再排一遍优先级、和校验对不上。
	var logicals []store.LogicalAccountRecord
	switch selected {
	case KindLogical:
		var logical store.LogicalAccountRecord
		if logical, err = ro.GetLogicalAccount(ctx, spaceID, logicalID); err != nil {
			return Scope{}, err
		}
		logicals = []store.LogicalAccountRecord{logical}
	case KindTag:
		if logicals, err = tagMembers(ctx, ro, spaceID, tagID); err != nil {
			return Scope{}, err
		}
	case KindEnvironment:
		if logicals, err = environmentMembers(ctx, ro, spaceID, env, settlementFilter); err != nil {
			return Scope{}, err
		}
	default:
		return Scope{}, fmt.Errorf("%w: 不支持的范围写法 %q", store.ErrInvalidRecord, selected)
	}

	slices.SortFunc(logicals, func(left, right store.LogicalAccountRecord) int {
		return strings.Compare(left.LogicalAccountID, right.LogicalAccountID)
	})
	scope := Scope{
		IDs:             make([]string, 0, len(logicals)),
		ByID:            make(map[string]store.LogicalAccountRecord, len(logicals)),
		Environment:     env,
		SettlementAsset: settlementFilter,
	}
	for _, logical := range logicals {
		scope.IDs = append(scope.IDs, logical.LogicalAccountID)
		scope.ByID[logical.LogicalAccountID] = logical
	}
	if len(logicals) > 0 {
		// 按组合或标签解析时环境取范围内第一个组合的；结算币一律取范围内第一个组合的。
		if env == "" {
			scope.Environment = logicals[0].Environment
		}
		scope.SettlementAsset = strings.ToUpper(strings.TrimSpace(logicals[0].SettlementAsset))
	}
	return scope, nil
}

// allKinds 是全部范围写法，按固定顺序，用来给出稳定的报错文案。
var allKinds = []Kind{KindLogical, KindTag, KindEnvironment}

// checkExactlyOne 要求入参正好给了 accepts 里的一种写法，并返回给的是哪一种，供调用方按它解析。
// accepts 之外的写法填了也报错：默默忽略会让人以为按它过滤过了。提示文案按 accepts 的顺序拼。
func checkExactlyOne(accepts []Kind, given map[Kind]string) (Kind, error) {
	if len(accepts) == 0 {
		return "", fmt.Errorf("%w: 没有可用的范围写法", store.ErrInvalidRecord)
	}
	var selected Kind
	count := 0
	names := make([]string, 0, len(accepts))
	for _, kind := range accepts {
		names = append(names, string(kind))
		if given[kind] != "" {
			selected = kind
			count++
		}
	}
	for _, kind := range allKinds {
		if given[kind] != "" && !slices.Contains(accepts, kind) {
			return "", fmt.Errorf(
				"%w: 这里不支持按 %s 查询，只支持 %s",
				store.ErrInvalidRecord, kind, strings.Join(names, "、"),
			)
		}
	}
	if count == 1 {
		return selected, nil
	}
	if len(names) == 1 {
		return "", fmt.Errorf("%w: %s 不能为空", store.ErrInvalidRecord, names[0])
	}
	last := len(names) - 1
	return "", fmt.Errorf(
		"%w: %s 与 %s 必须%s选一",
		store.ErrInvalidRecord,
		strings.Join(names[:last], "、"), names[last], chineseCount(len(names)),
	)
}

func chineseCount(n int) string {
	if n >= 2 && n <= 3 {
		return []string{"二", "三"}[n-2]
	}
	return fmt.Sprintf("%d", n)
}

// tagMembers 展开标签里的组合成员；标签里已经不存在的组合去掉。
func tagMembers(ctx context.Context, ro *store.Store, spaceID, tagID string) ([]store.LogicalAccountRecord, error) {
	if _, err := ro.GetPortfolioTag(ctx, spaceID, tagID); err != nil {
		return nil, err
	}
	memberIDs, err := ro.ListPortfolioTagMembers(ctx, spaceID, tagID)
	if err != nil {
		return nil, err
	}
	if len(memberIDs) == 0 {
		return nil, nil
	}
	all, err := ro.ListLogicalAccounts(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	members := make(map[string]struct{}, len(memberIDs))
	for _, id := range memberIDs {
		members[id] = struct{}{}
	}
	var logicals []store.LogicalAccountRecord
	for _, logical := range all {
		if _, ok := members[logical.LogicalAccountID]; ok {
			logicals = append(logicals, logical)
		}
	}
	return logicals, nil
}

// environmentMembers 列出某个环境里结算币为 settlementFilter 的全部组合；
// settlementFilter 为空且环境里只有一种结算币时取那一种，有多种时报错。
func environmentMembers(
	ctx context.Context,
	ro *store.Store,
	spaceID, env, settlementFilter string,
) ([]store.LogicalAccountRecord, error) {
	all, err := ro.ListLogicalAccounts(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	byAsset := make(map[string][]store.LogicalAccountRecord)
	for _, logical := range all {
		if !strings.EqualFold(logical.Environment, env) {
			continue
		}
		asset := strings.ToUpper(strings.TrimSpace(logical.SettlementAsset))
		byAsset[asset] = append(byAsset[asset], logical)
	}
	if settlementFilter != "" {
		return byAsset[settlementFilter], nil
	}
	switch len(byAsset) {
	case 0:
		return nil, nil
	case 1:
		for _, logicals := range byAsset {
			return logicals, nil
		}
	}
	assets := make([]string, 0, len(byAsset))
	for asset := range byAsset {
		assets = append(assets, asset)
	}
	slices.Sort(assets)
	return nil, fmt.Errorf(
		"%w: 该环境下存在多种结算资产（%s），请指定 settlement_asset 或按标签查询",
		store.ErrInvalidRecord, strings.Join(assets, "/"),
	)
}

func validEnvironment(env string) bool {
	switch env {
	case string(exchange.AccountEnvironmentPaper),
		string(exchange.AccountEnvironmentTestnet),
		string(exchange.AccountEnvironmentProduction):
		return true
	default:
		return false
	}
}
