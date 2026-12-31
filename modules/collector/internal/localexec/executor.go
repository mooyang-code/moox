// Package localexec 是拉取与补采的本地执行端：与 SCF 函数同一套处理代码（serverless/market_data.Execute），
// 以内部 RPC MarketFetchExecutor.Invoke 提供给 Collector，挂在 collector-stream 进程里。一个执行端服务部署给它的全部空间，
// 各空间的补采共用一份并发名额（同一台机器的资源），定时拉取不占名额。
package localexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	marketserverless "github.com/mooyang-code/moox/modules/collector/internal/serverless/market_data"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
)

// DefaultConcurrency 是本地执行端同时执行的补采调用数上限：补采并发大时不能拖慢同进程的推送接收与定时拉取。
const DefaultConcurrency = 4

// MaxEventBytes 与 SCF 调用事件的上限一致。
const MaxEventBytes = 128 << 10

// Executor 实现 MarketFetchExecutor。
type Executor struct {
	pb.UnimplementedMarketFetchExecutor
	spaces     map[string]bool
	newHandler func() *marketfetch.Handler
	slots      chan struct{}
}

// New 构造服务 spaceIDs 这些空间的本地执行端；newHandler 每次调用返回一个已装配存储的处理器（存储写入走本进程的网关客户端），
// 空间由执行端按调用设置。
func New(spaceIDs []string, concurrency int, newHandler func() *marketfetch.Handler) *Executor {
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	spaces := make(map[string]bool, len(spaceIDs))
	for _, spaceID := range spaceIDs {
		spaces[normalizeSpace(spaceID)] = true
	}
	return &Executor{spaces: spaces, newHandler: newHandler, slots: make(chan struct{}, concurrency)}
}

func normalizeSpace(spaceID string) string { return strings.ToLower(strings.TrimSpace(spaceID)) }

// Serves 表示这个执行端服务该空间。
func (e *Executor) Serves(spaceID string) bool { return e != nil && e.spaces[normalizeSpace(spaceID)] }

// FunctionName 是本地执行端在写入来源与日志里使用的名字。
func FunctionName(spaceID string) string {
	return "local-" + strings.ToLower(strings.TrimSpace(spaceID))
}

// Invoke 执行一次与 SCF 函数相同的事件；并发超过上限时排队，直到调用方超时。
func (e *Executor) Invoke(ctx context.Context, req *pb.InvokeMarketFetchReq) (*pb.InvokeMarketFetchRsp, error) {
	fail := func(code pb.ErrorCode, message string) (*pb.InvokeMarketFetchRsp, error) {
		return &pb.InvokeMarketFetchRsp{RetInfo: &pb.RetInfo{Code: code, Msg: message}}, nil
	}
	if e == nil || e.newHandler == nil {
		return fail(pb.ErrorCode_INNER_ERR, "本地执行端未初始化")
	}
	spaceID := normalizeSpace(req.GetSpaceId())
	if !e.spaces[spaceID] {
		return fail(pb.ErrorCode_INVALID_PARAM, fmt.Sprintf("本地执行端不服务空间 %s", spaceID))
	}
	if len(req.GetEvent()) == 0 || len(req.GetEvent()) > MaxEventBytes {
		return fail(pb.ErrorCode_INVALID_PARAM, "事件为空或超过 128KB")
	}
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return fail(pb.ErrorCode_INNER_ERR, "本地执行端繁忙："+ctx.Err().Error())
	}
	handler := e.newHandler()
	handler.SpaceID = spaceID
	handler.RespectParentDeadline = true
	response, err := marketserverless.Execute(ctx, req.GetEvent(), marketserverless.Env{SpaceID: spaceID, FunctionName: FunctionName(spaceID), Handler: handler})
	if err != nil {
		return fail(pb.ErrorCode_INNER_ERR, err.Error())
	}
	raw, err := json.Marshal(response)
	if err != nil {
		return fail(pb.ErrorCode_INNER_ERR, err.Error())
	}
	return &pb.InvokeMarketFetchRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS, Msg: "ok"}, Response: raw}, nil
}

// InFlight 返回正在执行的补采调用数（指标与健康检查用）。
func (e *Executor) InFlight() int { return len(e.slots) }

// RunPlan 按空间 spaceID 的计划执行一次定时拉取。它不占并发名额：每个市场每期只有一次，并发由计划与行情源限速约束；
// 名额只留给补采（Invoke），否则首轮补历史占满名额时，实时那一期会排到允许的迟到时间之后被记成缺口。
func (e *Executor) RunPlan(ctx context.Context, spaceID string, plan *marketfetch.Plan, run marketfetch.PlanRun) (*model.Response, error) {
	spaceID = normalizeSpace(spaceID)
	if !e.spaces[spaceID] {
		return nil, fmt.Errorf("本地执行端不服务空间 %s", spaceID)
	}
	handler := e.newHandler()
	handler.SpaceID = spaceID
	handler.RespectParentDeadline = true
	return handler.RunPlan(ctx, plan, run)
}
