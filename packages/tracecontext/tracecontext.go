// Package tracecontext 生成、校验并传递链路号（trace_id，日志中心设计 5.7）。
//
// 一次请求、一轮后台任务、一条事件的处理各有一个链路号，写进这一段的日志字段 trace_id，
// 经网关客户端（请求头 X-Trace-Id）与 EventBus（事件信封与消息头）传给下游，日志中心按它查出经过的各组件的日志。
//
//   - 服务端过滤器 tracectx（init 里注册）：上下文里已有号就沿用；否则取元数据 X-Trace-Id（键名不区分大小写），
//     没有或不合格就生成，再用 log.WithContextFields 写进这次请求的日志字段。
//   - Start：手写的后台循环每一轮、事件的每条消息、入口的每次调用用它建一个带号的上下文。
//
// 号只存在上下文的值里，FromContext 只读这个值。本包不写日志：logcenter 的 Ingest 也经过这个过滤器，属于写入路径。
package tracecontext

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"

	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/filter"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	// Header 是网关请求头、tRPC 元数据与 EventBus 消息头里链路号的键名。
	Header = "X-Trace-Id"
	// Field 是日志里链路号的字段名（logsink 把它单独成列）。
	Field = "trace_id"
	// FilterName 是注册到 tRPC 服务端的过滤器名，有服务端过滤器列表的 trpc_go.yaml 都要列上。
	FilterName = "tracectx"
	// MaxLength 是链路号的最大字节数：云函数的 RequestId（36 位 UUID）与补采的块 ID 都要能原样沿用。
	MaxLength = 256
)

type ctxKey struct{}

func init() { filter.Register(FilterName, serverFilter, nil) }

// New 生成一个新号：8 个随机字节写成 16 位十六进制。
func New() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read 不会返回错误（读不到随机数时进程直接退出）
	return hex.EncodeToString(raw[:])
}

// Valid 报告 id 能否原样沿用：1～256 字节、只含不带空格的可见 ASCII 字符。不合格的号换新号，不拒绝请求。
func Valid(id string) bool {
	if id == "" || len(id) > MaxLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// FromContext 返回上下文里的链路号，没有时为空。号只来自过滤器 tracectx 与 Start。
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// Start 建一个带链路号的上下文：id 不合格（含为空）时生成新号；fields 是追加到日志的键值对（键、值、键、值…），
// 键或值为空的一对、键为 trace_id 的一对不加。
//
// 新上下文保留 base 的取消、截止时间与上下文值，但用一条新的 tRPC 消息（codec.WithNewMessage）：
// 不带 base 消息里的 logger 与元数据，所以 base 带不带号都不会叠出多个 trace_id 字段，
// 也不会把 base 元数据里旧的 X-Trace-Id 带给下游。logger 是默认 logger 加上 trace_id 与 fields。
//
// 后台循环每一轮开头调用一次；不要在长期使用的上下文上直接调 log.WithContextFields，字段会越叠越多。
func Start(base context.Context, id string, fields ...string) context.Context {
	if base == nil {
		base = context.Background()
	}
	if !Valid(id) {
		id = New()
	}
	logFields := make([]log.Field, 0, 1+len(fields)/2)
	logFields = append(logFields, log.Field{Key: Field, Value: id})
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] != "" && fields[i+1] != "" && fields[i] != Field {
			logFields = append(logFields, log.Field{Key: fields[i], Value: fields[i+1]})
		}
	}
	ctx, msg := codec.WithNewMessage(context.WithValue(base, ctxKey{}, id))
	// 与 log.WithContextFields 的写法一致：用 log.With 会多减一层调用栈，调用位置会指到 trpc-go 的 log.go。
	msg.WithLogger(log.GetDefaultLogger().With(logFields...))
	return ctx
}

// serverFilter 是服务端过滤器 tracectx。tRPC 每个请求都新建消息、放回前清空 logger，直接改这次请求的消息是安全的。
// 上下文里已有号时什么都不加：Admin 的进程内分派会再过一遍过滤器，消息里已经带着控制台入口写的号。
func serverFilter(ctx context.Context, req interface{}, next filter.ServerHandleFunc) (interface{}, error) {
	if FromContext(ctx) != "" {
		return next(ctx, req)
	}
	id := fromMetadata(ctx)
	if !Valid(id) {
		id = New()
	}
	ctx = log.WithContextFields(context.WithValue(ctx, ctxKey{}, id), Field, id)
	return next(ctx, req)
}

// fromMetadata 取请求元数据里的 X-Trace-Id，键名不区分大小写（同 spacecontext）；有多个时取第一个合格的。
func fromMetadata(ctx context.Context) string {
	for key, value := range codec.Message(ctx).ServerMetaData() {
		if strings.EqualFold(key, Header) && Valid(string(value)) {
			return string(value)
		}
	}
	return ""
}
