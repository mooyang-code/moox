// Package rpc 实现 trpc.moox.logcenter.LogCenter：Ingest 收上报的日志，Query、Hits、Facets 给管理台与 moox-cli 检索。
//
// 错误的约定（日志中心设计 5.3）：和这一批本身有关的错误（参数不合法、磁盘超上限拒收）放在 ret_info 里，
// 上报端丢掉这一批并计数；进程正在退出、落盘失败（进程随即退出由 systemd 重启）、请求的时限已到这类“暂时不收”的
// 情况返回 tRPC 框架错误（服务不存在、超时），上报端按通道问题重发。普通 error 会被 tRPC 编成业务错误，上报端会丢掉这一批，
// 所以 Ingest 不原样返回任何 error。
package rpc

import (
	"context"
	"errors"
	"strings"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/modules/logcenter/internal/query"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"trpc.group/trpc-go/trpc-go/errs"
)

// Service 是 LogCenter 服务。
type Service struct {
	ingester *ingest.Ingester
	engine   *query.Engine
}

var _ logcenterpb.LogCenterService = (*Service)(nil)

// New 创建服务。
func New(ingester *ingest.Ingester, engine *query.Engine) *Service {
	return &Service{ingester: ingester, engine: engine}
}

// Ingest 写入一批日志，落盘后才回成功（带 no_wait 的批次放进缓冲就回）。重发的批次不再写，等同一次落盘的结果后回 duplicate。
func (s *Service) Ingest(ctx context.Context, req *logshippb.IngestReq) (*logshippb.IngestRsp, error) {
	res, err := s.ingester.Submit(ctx, req)
	rsp := &logshippb.IngestRsp{Accepted: uint32(res.Accepted), Dropped: uint32(res.Dropped), Duplicate: res.Duplicate}
	switch {
	case err == nil:
		rsp.RetInfo = retOK()
	case errors.Is(err, ingest.ErrInvalid):
		rsp.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: err.Error()}
	case errors.Is(err, storage.ErrRejected):
		rsp.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_LOG_STORAGE_FULL, Msg: "日志中心磁盘超过上限，暂停写入"}
	case errors.Is(err, ingest.ErrClosed):
		return nil, errs.NewFrameError(errs.RetServerNoService, "日志中心正在退出")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// 请求的时限已到：这一批已进缓冲、仍会落盘，上报端重发时按重复处理并拿到落盘结果。
		return nil, errs.NewFrameError(errs.RetServerTimeout, "日志中心落盘等待超时")
	default:
		// 落盘失败：进程随即退出，由 systemd 重启；这一批没有落盘，上报端重发。
		return nil, errs.NewFrameError(errs.RetServerNoService, "日志落盘失败，日志中心正在重启")
	}
	return rsp, nil
}

// Query 按条件取一页日志；带管道的 LogsQL 一次返回行结果或统计结果表。
func (s *Service) Query(ctx context.Context, req *logcenterpb.QueryReq) (*logcenterpb.QueryRsp, error) {
	asc, ok := order(req.GetOrder())
	if !ok {
		return &logcenterpb.QueryRsp{RetInfo: invalid("order 只能是 desc 或 asc")}, nil
	}
	page, err := s.engine.Query(ctx, query.Request{
		Start:  req.GetStartAt(),
		End:    req.GetEndAt(),
		Filter: filter(req.GetFilter()),
		LogsQL: strings.TrimSpace(req.GetLogsql()),
		Limit:  int(req.GetLimit()),
		Cursor: req.GetCursor(),
		Asc:    asc,
	})
	if err != nil {
		return &logcenterpb.QueryRsp{RetInfo: retErr(err)}, nil
	}
	rsp := &logcenterpb.QueryRsp{
		RetInfo:    retOK(),
		Rows:       make([]*logcenterpb.LogRow, len(page.Rows)),
		NextCursor: page.Next,
		HasMore:    page.HasMore,
		Logsql:     page.LogsQL,
		Columns:    page.Columns,
	}
	for i := range page.Rows {
		rsp.Rows[i] = logRow(&page.Rows[i])
	}
	for _, row := range page.Table {
		rsp.Table = append(rsp.Table, &logcenterpb.TableRow{Values: row})
	}
	return rsp, nil
}

// Hits 按时间分桶统计各级别的条数；LogsQL 只用过滤部分。
func (s *Service) Hits(ctx context.Context, req *logcenterpb.HitsReq) (*logcenterpb.HitsRsp, error) {
	hits, err := s.engine.Hits(ctx, req.GetStartAt(), req.GetEndAt(), filter(req.GetFilter()), strings.TrimSpace(req.GetLogsql()))
	if err != nil {
		return &logcenterpb.HitsRsp{RetInfo: retErr(err)}, nil
	}
	rsp := &logcenterpb.HitsRsp{
		RetInfo: retOK(),
		Step:    hits.Step,
		Buckets: make([]*logcenterpb.HitBucket, len(hits.Buckets)),
		Total:   uint32(hits.Total),
		Logsql:  hits.LogsQL,
	}
	for i, b := range hits.Buckets {
		rsp.Buckets[i] = &logcenterpb.HitBucket{
			StartAt: b.Start,
			Info:    uint32(b.Info),
			Warn:    uint32(b.Warn),
			Error:   uint32(b.Error),
			Fatal:   uint32(b.Fatal),
			Total:   uint32(b.Total),
		}
	}
	return rsp, nil
}

// Facets 统计 component、host、level、caller、event 各自出现最多的 10 个取值；LogsQL 只用过滤部分。
func (s *Service) Facets(ctx context.Context, req *logcenterpb.FacetsReq) (*logcenterpb.FacetsRsp, error) {
	facets, err := s.engine.Facets(ctx, req.GetStartAt(), req.GetEndAt(), filter(req.GetFilter()), strings.TrimSpace(req.GetLogsql()))
	if err != nil {
		return &logcenterpb.FacetsRsp{RetInfo: retErr(err)}, nil
	}
	rsp := &logcenterpb.FacetsRsp{RetInfo: retOK(), Logsql: facets.LogsQL}
	for _, f := range facets.Facets {
		facet := &logcenterpb.Facet{Field: f.Field, Values: make([]*logcenterpb.FacetValue, len(f.Values))}
		for i, v := range f.Values {
			facet.Values[i] = &logcenterpb.FacetValue{Value: v.Value, Hits: v.Hits}
		}
		rsp.Facets = append(rsp.Facets, facet)
	}
	return rsp, nil
}

func order(s string) (asc, ok bool) {
	switch strings.TrimSpace(s) {
	case "", "desc":
		return false, true
	case "asc":
		return true, true
	}
	return false, false
}

func filter(f *logcenterpb.Filter) query.Filter {
	if f == nil {
		return query.Filter{}
	}
	return query.Filter{
		Components: f.GetComponents(),
		Hosts:      f.GetHosts(),
		Levels:     f.GetLevels(),
		Important:  f.GetImportant(),
		Keyword:    f.GetKeyword(),
		Caller:     f.GetCaller(),
		Event:      f.GetEvent(),
		TraceID:    f.GetTraceId(),
		Fields:     f.GetFields(),
	}
}

func logRow(r *query.Row) *logcenterpb.LogRow {
	out := &logcenterpb.LogRow{
		LoggedAt:  r.Time,
		Level:     r.Level,
		Component: r.Component,
		Host:      r.Host,
		Boot:      r.Boot,
		Seq:       r.Seq,
		TraceId:   r.TraceID,
		Caller:    r.Caller,
		Event:     r.Event,
		Message:   r.Msg,
		Cursor:    r.Cursor,
	}
	if len(r.Fields) > 0 {
		out.Fields = make(map[string]string, len(r.Fields))
		for _, f := range r.Fields {
			out.Fields[f.Key] = f.Value
		}
	}
	return out
}

func retOK() *commonpb.RetInfo { return &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS, Msg: "ok"} }

func invalid(msg string) *commonpb.RetInfo {
	return &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: msg}
}

// retErr 把查询的错误放进 ret_info：条件不合法是 INVALID_PARAM；超时、结果太大、分组太多要用户缩小范围，是 QUERY_SHAPE_UNSUPPORTED；
// 其余（读盘出错）是 INNER_ERR。
func retErr(err error) *commonpb.RetInfo {
	code := commonpb.ErrorCode_INNER_ERR
	switch {
	case errors.Is(err, query.ErrInvalid):
		code = commonpb.ErrorCode_INVALID_PARAM
	case errors.Is(err, query.ErrTimeout), errors.Is(err, query.ErrTooLarge), errors.Is(err, query.ErrResultTooLarge),
		errors.Is(err, query.ErrTooManyGroups):
		code = commonpb.ErrorCode_QUERY_SHAPE_UNSUPPORTED
	}
	return &commonpb.RetInfo{Code: code, Msg: err.Error()}
}
