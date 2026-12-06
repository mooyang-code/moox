// Package logship 把组件的 tRPC 日志发往日志中心（日志中心设计 5.1、5.4）。常驻组件的 main 空白引入本包：
//
//   - init 里装配 logsink 的 moox 输出（logsink.InstallDefaultFactory），不用改 trpc_go.yaml；
//   - 默认日志装配好之后（logsink.OnSetup）写一条关键事件 process_started，并在后台协程里建网关客户端、接上发送方。
//
// 网关客户端由 gatewayclient/deployenv 按部署环境变量建（Internal 模式）：目录从本机网关取，logcenter 在本机就直连它的回环端口，在控制机就签名后直连控制机网关的 11003。
// 建不成（本机网关还没起来等）每 5 秒重试，绝不让进程启动失败；在此之前的日志在 logsink 队列里等着。
// 建好的客户端同时交给指标上报（report.UseGateway），各组件调 Monitor 的 ReportMetrics 与日志上报共用这一个。
// 部署环境变量不全（本机直接运行等）时只往标准错误写一行，日志只留本机文件。
//
// 引入本包同时注册服务端过滤器 tracectx（packages/tracecontext），scripts/check/check-logship.sh 由此间接保证每个组件都注册了它。
//
// 发送路径不写 tRPC 日志（会重新进队列）：网关客户端不设目录刷新与调用失败的回调，失败只往标准错误写，每分钟最多一行。
package logship

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/gatewayclient/deployenv"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/mooyang-code/moox/packages/report/logsink"
	// 注册服务端过滤器 tracectx：各组件的 trpc_go.yaml 都列着它，没注册的话进程启动时 panic。
	_ "github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/errs"
	trpcpb "trpc.group/trpc/trpc-protocol/pb/go/trpc"
)

const (
	ingestService = "trpc.moox.logcenter.LogCenter"
	ingestMethod  = "Ingest"
	// dialInterval 是建网关客户端失败后的重试间隔。
	dialInterval = 5 * time.Second
	// failureReportInterval 是把建客户端失败写到标准错误的最小间隔。
	failureReportInterval = time.Minute
)

func init() {
	logsink.InstallDefaultFactory()
	logsink.OnSetup(start)
}

// start 在默认日志装配好之后执行：写 process_started，再在后台接上发送方。
func start() {
	env := deployenv.EnvFromOS()
	name := env.Component
	if name == "" {
		name = filepath.Base(os.Args[0])
	}
	logsink.ProcessStarted(name)
	if err := env.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "%s logship: %v，日志只写本机文件，不发往日志中心\n", time.Now().Format(time.RFC3339), err)
		return
	}
	go connect(env, dialInterval, func(env deployenv.Env) (sender, error) { return deployenv.Dial(env) }, logsink.Attach, report.UseGateway)
}

// sender 是建好的网关客户端（*gatewayclient.Client），测试里替换。
type sender interface {
	gatewayclient.Invoker
	Close() error
}

// connect 反复建网关客户端，直到建成后接上 logsink、交给指标上报（useGateway）。两边都没用上（各自已经有了）才关掉客户端。
// 失败往标准错误写，每分钟最多一行。
func connect(env deployenv.Env, interval time.Duration, dial func(deployenv.Env) (sender, error), attach func(logsink.Identity, logsink.Send) bool, useGateway func(gatewayclient.Invoker) bool) {
	var reported time.Time
	for {
		client, err := dial(env)
		if err == nil {
			attached := attach(logsink.Identity{Component: env.Component, Host: env.Host}, Send(client))
			if used := useGateway(client); !attached && !used {
				_ = client.Close()
			}
			return
		}
		if now := time.Now(); now.Sub(reported) >= failureReportInterval {
			reported = now
			fmt.Fprintf(os.Stderr, "%s logship: 建网关客户端失败，%s 后重试：%v\n", now.Format(time.RFC3339), interval, err)
		}
		time.Sleep(interval)
	}
}

// Send 把 logsink 攒好的一批经网关客户端交给日志中心的 Ingest，并按设计 5.3 给错误分类：
// 调用返回的错误按 Classify 分；调用成功但 ret_info 不是成功（参数不合法、盘满拒收）是这一批的问题。
func Send(invoker gatewayclient.Invoker) logsink.Send {
	return func(ctx context.Context, req *logshippb.IngestReq) error {
		rsp := &logshippb.IngestRsp{}
		if err := invoker.Invoke(ctx, ingestService, ingestMethod, req, rsp); err != nil {
			return Classify(err)
		}
		if info := rsp.GetRetInfo(); info.GetCode() != commonpb.ErrorCode_SUCCESS {
			return fmt.Errorf("日志中心不收这一批（%s）：%s", info.GetCode(), info.GetMsg())
		}
		return nil
	}
}

// channelCodes 是表示“暂时连不上或对方暂时不收”的 tRPC 错误码。经网关转发后，下游的框架错误到调用方变成业务类型、
// 错误码不变，所以只按码分，不看类型。注意框架码 21（服务端超时）与 ret_info 里的业务码 LOG_STORAGE_FULL（也是 21）
// 不是一回事：前者在这里（调用返回的 error），后者在 Send 里（响应的 ret_info），是这一批的问题。
var channelCodes = map[trpcpb.TrpcRetCode]bool{
	errs.RetServerNoService:       true, // 11：logcenter 正在退出、落盘失败正在重启，或网关上还没有这条路由
	errs.RetServerTimeout:         true, // 21：等落盘时请求时限已到（这一批仍会落盘，重发按重复处理）
	errs.RetServerOverload:        true, // 22
	errs.RetServerThrottled:       true, // 23
	errs.RetServerFullLinkTimeout: true, // 24
	errs.RetClientTimeout:         true, // 101：调用超时（含网关转发上游超时）
	errs.RetClientFullLinkTimeout: true, // 102
	errs.RetClientConnectFail:     true, // 111：建连失败
	errs.RetClientThrottled:       true, // 123
	errs.RetClientOverload:        true, // 124
	errs.RetClientNetErr:          true, // 141：网络错误
	errs.RetClientCanceled:        true, // 161
	errs.RetClientReadFrameErr:    true, // 171：读帧失败（连接被对端关闭或重置）
	gatewayauth.RetRejected:       true, // 11403：网关重签后仍拒签（各主机目录版本短暂不一致）
}

// Classify 给调用 Ingest 返回的错误分类（设计 5.3）：通道问题用 logsink.Temporary 标出，logsink 原样重发这一批；
// 其余错误（包体超限、编码解码失败、没有放行等）原样返回，logsink 丢掉这一批并计数。
func Classify(err error) error {
	if err == nil {
		return nil
	}
	var netErr net.Error
	switch {
	case errors.Is(err, gatewayclient.ErrNoDeployment), // 目录里 logcenter 还没有启用的部署
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.Is(err, net.ErrClosed), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.As(err, &netErr),
		channelCodes[errs.Code(err)]:
		return logsink.Temporary(err)
	default:
		return err
	}
}
