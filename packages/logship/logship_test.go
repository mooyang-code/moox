package logship

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/errs"
)

// 错误分类表（设计 5.3）：通道问题重发，其余丢掉这一批。经网关转发后下游的框架错误变成业务类型、码不变，
// 所以每个码都按框架错误与业务错误两种类型各验一遍。
func TestClassifyByCode(t *testing.T) {
	channel := map[int]string{
		11: "服务不存在", 21: "服务端超时", 22: "服务端过载", 23: "服务端限流", 24: "服务端全链路超时",
		101: "调用超时", 102: "全链路超时", 111: "建连失败", 123: "客户端限流", 124: "客户端过载",
		141: "网络错误", 161: "调用取消", 171: "读帧失败", gatewayauth.RetRejected: "网关拒签",
	}
	batch := map[int]string{
		1: "服务端解码失败", 2: "服务端编码失败", 12: "方法不存在", 31: "服务端系统错误",
		121: "客户端编码失败", 122: "客户端解码失败", 131: "路由错误", 999: "未知错误",
	}
	for code, name := range channel {
		for _, err := range []error{errs.NewFrameError(code, name), errs.New(code, name), fmt.Errorf("包一层：%w", errs.New(code, name))} {
			got := Classify(err)
			require.True(t, logsink.IsTemporary(got), "码 %d（%s）应是通道问题：%v", code, name, err)
			require.ErrorIs(t, got, err)
		}
	}
	for code, name := range batch {
		for _, err := range []error{errs.NewFrameError(code, name), errs.New(code, name)} {
			require.False(t, logsink.IsTemporary(Classify(err)), "码 %d（%s）应是这一批的问题", code, name)
		}
	}
}

// 不带 tRPC 码的错误：没有启用的部署、超时取消、连接关闭、网络错误算通道问题；其余（包体超限、没有放行等）是这一批的问题。
func TestClassifyPlainErrors(t *testing.T) {
	require.NoError(t, Classify(nil))
	for _, err := range []error{
		gatewayclient.ErrNoDeployment,
		fmt.Errorf("调用：%w", gatewayclient.ErrNoDeployment),
		context.DeadlineExceeded, context.Canceled, net.ErrClosed, io.EOF, io.ErrUnexpectedEOF,
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	} {
		require.True(t, logsink.IsTemporary(Classify(err)), "%v 应是通道问题", err)
	}
	for _, err := range []error{
		errors.New("gateway request exceeds service body limit"),
		errors.New("gateway caller is not allowed for this method"),
	} {
		got := Classify(err)
		require.False(t, logsink.IsTemporary(got), "%v 应是这一批的问题", err)
		require.Equal(t, err, got)
	}
}

type fakeInvoker struct {
	mu      sync.Mutex
	calls   []string
	reqs    []*logshippb.IngestReq
	rsp     *logshippb.IngestRsp
	err     error
	closed  bool
	invoked chan struct{}
}

func (f *fakeInvoker) Invoke(_ context.Context, service, method string, req, rsp any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, service+"/"+method)
	f.reqs = append(f.reqs, proto.Clone(req.(*logshippb.IngestReq)).(*logshippb.IngestReq))
	if f.rsp != nil {
		proto.Merge(rsp.(*logshippb.IngestRsp), f.rsp)
	}
	if f.invoked != nil {
		select {
		case f.invoked <- struct{}{}:
		default:
		}
	}
	return f.err
}

func (f *fakeInvoker) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// 框架错误码 21（服务端超时，从调用返回的 error 取）是通道问题，要重发；ret_info 里的 LOG_STORAGE_FULL（也是 21）
// 与 INVALID_PARAM 是这一批的问题，丢掉。两者数值相同，不能混在一起判断。
func TestSendSeparatesFrameErrorsFromRetInfo(t *testing.T) {
	req := &logshippb.IngestReq{Component: "trade", Host: "trading", Boot: "b", BatchSeq: 3,
		Records: []*logshippb.LogRecord{{LoggedAt: 1, Level: "info", Message: "m", Seq: 1}}}

	ok := &fakeInvoker{rsp: &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Accepted: 1}}
	require.NoError(t, Send(ok)(context.Background(), req))
	require.Equal(t, []string{"trpc.moox.logcenter.LogCenter/Ingest"}, ok.calls)
	require.True(t, proto.Equal(req, ok.reqs[0]))
	// 重发的批次也算收下。
	require.NoError(t, Send(&fakeInvoker{rsp: &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{}, Duplicate: true}})(context.Background(), req))

	timeout := Send(&fakeInvoker{err: errs.NewFrameError(errs.RetServerTimeout, "日志中心落盘等待超时")})(context.Background(), req)
	require.True(t, logsink.IsTemporary(timeout), "框架码 21 应重发：%v", timeout)
	// 经网关转发后同一个码变成业务类型，仍是通道问题。
	forwarded := Send(&fakeInvoker{err: errs.New(int(errs.RetServerTimeout), "日志中心落盘等待超时")})(context.Background(), req)
	require.True(t, logsink.IsTemporary(forwarded), "转发后的码 21 应重发：%v", forwarded)

	for _, code := range []commonpb.ErrorCode{commonpb.ErrorCode_LOG_STORAGE_FULL, commonpb.ErrorCode_INVALID_PARAM} {
		err := Send(&fakeInvoker{rsp: &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{Code: code, Msg: "不收"}}})(context.Background(), req)
		require.Error(t, err)
		require.False(t, logsink.IsTemporary(err), "ret_info %s 应丢掉这一批", code)
		require.Contains(t, err.Error(), code.String())
	}
	require.EqualValues(t, 21, commonpb.ErrorCode_LOG_STORAGE_FULL, "两个 21 数值相同，正是这条测试要区分的情况")
}

func TestEnvValidate(t *testing.T) {
	t.Setenv("MOOX_SERVICE_NAME", "trade")
	t.Setenv("MOOX_NODE_ID", "trading")
	t.Setenv("MOOX_HOST_KEY_FILE", "/srv/moox/secrets/host.key")
	t.Setenv("MOOX_CA_FILE", "")
	t.Setenv("MOOX_GATEWAY_LOCAL_ADDRESS", "127.0.0.1:11002")
	env := EnvFromOS()
	require.Equal(t, Env{Component: "trade", Host: "trading", HostKeyFile: "/srv/moox/secrets/host.key", LocalAddress: "127.0.0.1:11002"}, env)
	require.EqualError(t, env.Validate(), "缺少环境变量 MOOX_CA_FILE")
	require.EqualError(t, Env{}.Validate(), "缺少环境变量 MOOX_SERVICE_NAME、MOOX_NODE_ID、MOOX_HOST_KEY_FILE、MOOX_CA_FILE")
	env.CAFile = "/srv/moox/secrets/moox-ca.crt"
	require.NoError(t, env.Validate())
}

// 读不到密钥、本机网关没起来时 Dial 返回错误（不会让进程退出，由 connect 重试）。
func TestDialFailsWithoutKeyOrGateway(t *testing.T) {
	dir := t.TempDir()
	_, err := Dial(Env{Component: "trade", Host: "trading", HostKeyFile: filepath.Join(dir, "missing.key"), CAFile: filepath.Join(dir, "ca.crt")})
	require.ErrorContains(t, err, "读本机签名私钥")
}

// 建不成就按间隔重试，建成后用环境里的组件与主机接上 logsink、交给指标上报；两边都用不上（已经有了）才关掉客户端。
func TestConnectRetriesUntilDialSucceeds(t *testing.T) {
	env := Env{Component: "trade", Host: "trading", HostKeyFile: "k", CAFile: "c"}
	client := &fakeInvoker{rsp: &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{}}}
	dials := 0
	dial := func(got Env) (sender, error) {
		require.Equal(t, env, got)
		dials++
		if dials < 3 {
			return nil, errors.New("initial directory unavailable")
		}
		return client, nil
	}
	var attached []logsink.Identity
	var send logsink.Send
	start := time.Now()
	var reporting []gatewayclient.Invoker
	connect(env, 10*time.Millisecond, dial, func(identity logsink.Identity, s logsink.Send) bool {
		attached, send = append(attached, identity), s
		return true
	}, func(invoker gatewayclient.Invoker) bool {
		reporting = append(reporting, invoker)
		return true
	})
	require.Equal(t, 3, dials)
	require.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond)
	require.Equal(t, []logsink.Identity{{Component: "trade", Host: "trading"}}, attached)
	require.NoError(t, send(context.Background(), &logshippb.IngestReq{}))
	require.Len(t, client.calls, 1)
	require.Equal(t, []gatewayclient.Invoker{client}, reporting, "指标上报与日志上报共用这个客户端")
	require.False(t, client.closed)

	notAttached := func(logsink.Identity, logsink.Send) bool { return false }
	reportOnly := &fakeInvoker{}
	connect(env, time.Millisecond, func(Env) (sender, error) { return reportOnly, nil }, notAttached, func(gatewayclient.Invoker) bool { return true })
	require.False(t, reportOnly.closed, "指标上报用上了就不关")

	other := &fakeInvoker{}
	connect(env, time.Millisecond, func(Env) (sender, error) { return other, nil }, notAttached, func(gatewayclient.Invoker) bool { return false })
	require.True(t, other.closed)
}
