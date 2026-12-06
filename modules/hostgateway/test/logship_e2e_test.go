//go:build logship_e2e

package test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/modules/hostgateway/internal/snapshot"
	"github.com/mooyang-code/moox/modules/hostgateway/internal/testcert"
	"github.com/mooyang-code/moox/modules/hostgateway/internal/testrpc"
	"github.com/mooyang-code/moox/modules/hostgateway/internal/testsnapshot"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/gatewayclient/deployenv"
	"github.com/mooyang-code/moox/packages/logship"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/servicecatalog/hostgatewayconfig"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/errs"
	"trpc.group/trpc-go/trpc-go/log"
)

const logCenterService = "trpc.moox.logcenter.LogCenter"

// 日志上报端到端（执行计划 3.3）：控制机网关进程，假的 LogCenter.Ingest 监听服务目录里 logcenter 的固定端口 127.0.0.1:11460。
//
//  1. 引入 logship 的组件进程在本机网关起来之前启动：照常启动；网关起来后开始发送 process_started 与 Info 日志。
//  2. 本机回环直连：控制机上的组件直连 11460，不经网关；用真实返回的错误核对分类（连不上、服务不存在、超时重发，ret_info 丢弃）。
//  3. 跨主机：存储机上的 host-gateway（作为 Ingest 调用方的规则放宽）签名后经控制机网关的 11003 转发，网关验签后转给 11460；
//     下游的框架错误经网关后码不变，仍判为通道问题。
//
// 固定端口会和同模块别的包（controlplane 的测试也监听 11112）并行时冲突，所以带 logship_e2e 构建标签，
// 普通 go test ./... 不跑，由 make test-e2e-gates（scripts/test/gates/run-e2e-gates.sh）单独运行。
func TestLogshipReachesLogCenterThroughGateway(t *testing.T) {
	ca := testcert.New(t, nil)
	raw := testsnapshot.New(t, "control") // 全部组件（含 logcenter、trade）部署在控制机上
	testsnapshot.Host(t, raw, "control").Address = "127.0.0.1"
	testsnapshot.AddHost(t, raw, "storage", "127.0.0.1", false)
	testsnapshot.Rehash(t, raw)

	cfg := hostgatewayconfig.Default("control", "control", "127.0.0.1")
	cfg.TLS = testcert.Files(t, ca, "control", nil)
	// 跨主机调用固定连目标主机的 11003，这里的控制机网关只能监听它（控制机网关取快照也固定连本机 11112，logcenter 固定 11460）。
	cfg.Server.RemoteAddr = "127.0.0.1:11003"
	cfg.Server.LocalAddr, cfg.Server.HealthAddr = testrpc.Address(t), testrpc.Address(t)
	cfg.Store.Path = filepath.Join(t.TempDir(), "cache")
	cfg.Control.KeyFile = filepath.Join(t.TempDir(), "host.key")
	require.NoError(t, os.WriteFile(cfg.Control.KeyFile, []byte(gatewayauth.EncodeSigningKey(testsnapshot.HostKey("control"))+"\n"), 0o600))
	cfg.Control.Target = serveLocalGatewayControl(t, raw)

	env := deployenv.Env{Component: "trade", Host: "control", HostKeyFile: cfg.Control.KeyFile, CAFile: cfg.TLS.CAFile, LocalAddress: cfg.Server.LocalAddr}

	// 1. 组件进程先起，本机网关还没有。
	component := startLogshipComponent(t, env)
	_, err := deployenv.Dial(env)
	require.ErrorContains(t, err, "initial directory unavailable", "本机网关没起来时建不成客户端")

	startGatewayProcess(t, cfg, "control")

	// 2. 本机回环直连。logcenter 还没起来：连不上是通道问题。
	direct, err := deployenv.Dial(env)
	require.NoError(t, err)
	defer direct.Close()
	req := &logshippb.IngestReq{Component: "trade", Host: "control", Boot: "e2e-boot", BatchSeq: 1,
		Records: []*logshippb.LogRecord{{LoggedAt: time.Now().UnixMilli(), Level: "info", Message: "直连", Seq: 1}}}
	err = logship.Send(direct)(context.Background(), req)
	require.True(t, logsink.IsTemporary(err), "logcenter 没起来时应重发：%v", err)

	center := serveFakeLogCenter(t)
	require.NoError(t, logship.Send(direct)(context.Background(), req))
	got := center.last()
	require.True(t, proto.Equal(req, got), "收到 %v", got)
	// logcenter 正在退出或落盘失败时回框架错误“服务不存在”（11）：重发。
	center.mode.Store("closing")
	err = logship.Send(direct)(context.Background(), req)
	require.True(t, logsink.IsTemporary(err), "框架码 11 应重发：%v", err)
	require.EqualValues(t, errs.RetServerNoService, errs.Code(err))
	// 等落盘超时 logcenter 回框架码 21，但调用方的时限比服务端短时，tRPC 服务端把它当全链路超时、不回包，
	// 调用方拿到的是自己的调用超时（101 或 102）：同样重发。这里把时限压到 1 秒，免得等满目录里的 10 秒。
	center.mode.Store("timeout")
	short, cancel := context.WithTimeout(context.Background(), time.Second)
	err = logship.Send(direct)(short, req)
	cancel()
	require.True(t, logsink.IsTemporary(err), "等落盘超时应重发：%v", err)
	require.Contains(t, []int{int(errs.RetClientTimeout), int(errs.RetClientFullLinkTimeout)}, int(errs.Code(err)), "%v", err)
	// ret_info 里的 LOG_STORAGE_FULL（业务码 21）与 INVALID_PARAM：丢掉这一批。
	for _, mode := range []string{"full", "invalid"} {
		center.mode.Store(mode)
		err = logship.Send(direct)(context.Background(), req)
		require.Error(t, err)
		require.False(t, logsink.IsTemporary(err), "ret_info（%s）应丢掉这一批：%v", mode, err)
	}
	center.mode.Store("")

	// 1（续）. 组件接上网关后把启动以来的日志发过来（建客户端每 5 秒重试一次，之后按退避重发）。
	require.Eventually(t, func() bool {
		return center.find(func(req *logshippb.IngestReq, record *logshippb.LogRecord) bool {
			return req.GetComponent() == "trade" && record.GetEvent() == "process_started"
		}) != nil && center.find(func(req *logshippb.IngestReq, record *logshippb.LogRecord) bool {
			return req.GetComponent() == "trade" && record.GetMessage() == "组件的 Info 日志"
		}) != nil
	}, 30*time.Second, 50*time.Millisecond, "组件的日志没有送到：%s", component.output())
	started := center.find(func(req *logshippb.IngestReq, record *logshippb.LogRecord) bool {
		return record.GetEvent() == "process_started"
	})
	require.Equal(t, "control", started.req.GetHost())
	require.Equal(t, "component-boot", started.req.GetBoot())
	require.Contains(t, started.record.GetMessage(), "trade 启动")
	require.NotEmpty(t, started.record.GetFields()["version"])

	// 3. 跨主机：存储机上的 host-gateway 签名，经控制机网关的 11003。
	view, err := snapshot.Build("storage", raw)
	require.NoError(t, err)
	remote, err := gatewayclient.New(gatewayclient.Config{
		Mode: gatewayclient.Internal, Credentials: testsnapshot.Credential("host-gateway", "storage"), LocalHostID: "storage",
		CAFile: cfg.TLS.CAFile, Source: snapshotDirectory{view: view}, Serialization: codec.SerializationTypePB,
	})
	require.NoError(t, err)
	defer remote.Close()
	cross := &logshippb.IngestReq{Component: "host-gateway", Host: "storage", Boot: "storage-boot", BatchSeq: 1,
		Records: []*logshippb.LogRecord{{LoggedAt: time.Now().UnixMilli(), Level: "warn", Message: "跨主机", Seq: 1}}}
	require.NoError(t, logship.Send(remote)(context.Background(), cross))
	require.True(t, proto.Equal(cross, center.last()), "经网关收到 %v", center.last())
	// 下游的框架错误经网关后变成业务类型、码不变，仍按码判为通道问题。
	center.mode.Store("closing")
	err = logship.Send(remote)(context.Background(), cross)
	require.True(t, logsink.IsTemporary(err), "经网关的框架码 11 应重发：%v", err)
	require.EqualValues(t, errs.RetServerNoService, errs.Code(err), "经网关转发后错误码不变")
	center.mode.Store("full")
	err = logship.Send(remote)(context.Background(), cross)
	require.False(t, logsink.IsTemporary(err), "经网关的 LOG_STORAGE_FULL 应丢掉这一批：%v", err)
	center.mode.Store("")

	component.stop(t)
}

// fakeLogCenter 是假的 LogCenter.Ingest：记下收到的批次，按 mode 回成功、框架错误（照 logcenter 的 rpc.Service）或 ret_info 错误。
type fakeLogCenter struct {
	mode atomic.Value // string
	mu   sync.Mutex
	reqs []*logshippb.IngestReq
}

type foundRecord struct {
	req    *logshippb.IngestReq
	record *logshippb.LogRecord
}

func serveFakeLogCenter(t *testing.T) *fakeLogCenter {
	t.Helper()
	center := &fakeLogCenter{}
	center.mode.Store("")
	socket, err := net.Listen("tcp", "127.0.0.1:11460")
	require.NoError(t, err, "服务目录里 logcenter 的端口被占用")
	testrpc.Serve(t, socket, logCenterService, func(ctx context.Context, body []byte) ([]byte, error) {
		if method := codec.Message(ctx).ServerRPCName(); method != "/"+logCenterService+"/Ingest" {
			return nil, fmt.Errorf("unexpected method %s", method)
		}
		req := &logshippb.IngestReq{}
		if err := proto.Unmarshal(body, req); err != nil {
			return nil, err
		}
		center.mu.Lock()
		center.reqs = append(center.reqs, req)
		center.mu.Unlock()
		rsp := &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Accepted: uint32(len(req.GetRecords()))}
		switch center.mode.Load().(string) {
		case "closing":
			return nil, errs.NewFrameError(errs.RetServerNoService, "日志中心正在退出")
		case "timeout":
			return nil, errs.NewFrameError(errs.RetServerTimeout, "日志中心落盘等待超时")
		case "full":
			rsp = &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_LOG_STORAGE_FULL, Msg: "盘满"}}
		case "invalid":
			rsp = &logshippb.IngestRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "不合法"}}
		}
		return proto.Marshal(rsp)
	})
	return center
}

func (c *fakeLogCenter) last() *logshippb.IngestReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reqs) == 0 {
		return nil
	}
	return c.reqs[len(c.reqs)-1]
}

func (c *fakeLogCenter) find(match func(*logshippb.IngestReq, *logshippb.LogRecord) bool) *foundRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, req := range c.reqs {
		for _, record := range req.GetRecords() {
			if match(req, record) {
				return &foundRecord{req: req, record: record}
			}
		}
	}
	return nil
}

// serveLocalGatewayControl 是控制机上假的 Admin GatewayControl：控制机网关直连本机 127.0.0.1:11112（明文、不签名），这里下发 raw 快照。
func serveLocalGatewayControl(t *testing.T, raw *pb.HostGatewaySnapshot) string {
	t.Helper()
	socket, err := net.Listen("tcp", "127.0.0.1:11112")
	require.NoError(t, err, "Admin 的 GatewayControl 端口被占用")
	testrpc.Serve(t, socket, servicecatalog.GatewayControlPath, func(ctx context.Context, body []byte) ([]byte, error) {
		if method := codec.Message(ctx).ServerRPCName(); method != "/"+servicecatalog.GatewayControlPath+"/PullSnapshot" {
			return nil, fmt.Errorf("unexpected GatewayControl method %s", method)
		}
		req := &pb.PullSnapshotReq{}
		if err := proto.Unmarshal(body, req); err != nil {
			return nil, err
		}
		rsp := &pb.PullSnapshotRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}
		if req.CurrentHash != raw.Hash {
			rsp.Changed, rsp.Snapshot = true, raw
		}
		return proto.Marshal(rsp)
	})
	return socket.Addr().String()
}

// startGatewayProcess 在子进程里跑网关（TestGatewayProcess），等本机目录可取后返回；测试结束时关 stdin 让它正常退出。
func startGatewayProcess(t *testing.T, cfg hostgatewayconfig.Config, nodeID string) {
	t.Helper()
	trpcConfig := gatewayTRPCConfig(t)
	configFile := filepath.Join(t.TempDir(), "app.yaml")
	encoded, err := hostgatewayconfig.Encode(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configFile, encoded, 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	process := exec.Command(executable, "-test.run=^TestGatewayProcess$")
	process.Env = append(os.Environ(), "MOOX_HOST_GATEWAY_TEST_CONFIG="+configFile, "MOOX_HOST_GATEWAY_TEST_TRPC="+trpcConfig,
		"MOOX_INSTANCE_ID="+nodeID, "MOOX_NODE_ID="+nodeID, "MOOX_BOOT_ID=gateway-boot")
	handle := startProcess(t, process)
	t.Cleanup(func() { handle.stop(t) })
	source, err := gatewayclient.NewLocalDirectorySource(cfg.Server.LocalAddr, time.Second)
	require.NoError(t, err)
	defer source.Close()
	require.Eventually(t, func() bool { _, err := source.Fetch(context.Background(), ""); return err == nil }, 10*time.Second, 30*time.Millisecond,
		"网关没有起来：%s", handle.output())
}

// startLogshipComponent 在子进程里跑一个引入 logship 的“组件”（TestLogshipComponentProcess），等它装配好日志后返回。
func startLogshipComponent(t *testing.T, env deployenv.Env) *childProcess {
	t.Helper()
	dir := t.TempDir()
	trpcConfig := filepath.Join(dir, "trpc_go.yaml")
	require.NoError(t, os.WriteFile(trpcConfig, []byte(fmt.Sprintf(`plugins:
  log:
    default:
      - writer: file
        level: info
        writer_config:
          log_path: %s
          filename: trpc.log
`, dir)), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	process := exec.Command(executable, "-test.run=^TestLogshipComponentProcess$")
	process.Env = append(os.Environ(), "MOOX_LOGSHIP_TEST_TRPC="+trpcConfig, "MOOX_BOOT_ID=component-boot",
		"MOOX_SERVICE_NAME="+env.Component, "MOOX_NODE_ID="+env.Host, "MOOX_HOST_KEY_FILE="+env.HostKeyFile,
		"MOOX_CA_FILE="+env.CAFile, "MOOX_GATEWAY_LOCAL_ADDRESS="+env.LocalAddress)
	handle := startProcess(t, process)
	t.Cleanup(func() { handle.stop(t) })
	require.Eventually(t, func() bool { return strings.Contains(handle.output(), "component-ready") }, 10*time.Second, 20*time.Millisecond,
		"组件没有起来：%s", handle.output())
	return handle
}

// TestLogshipComponentProcess 是 startLogshipComponent 的子进程：按 tRPC 配置装配日志插件（logship 的钩子在这里执行），
// 写一条 Info 日志，等父进程关 stdin 后 Sync 退出。
func TestLogshipComponentProcess(t *testing.T) {
	path := os.Getenv("MOOX_LOGSHIP_TEST_TRPC")
	if path == "" {
		return
	}
	cfg, err := trpc.LoadConfig(path)
	require.NoError(t, err)
	_, err = trpc.SetupPlugins(cfg.Plugins)
	require.NoError(t, err)
	log.Info("组件的 Info 日志")
	fmt.Println("component-ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	log.Sync()
}

// childProcess 是测试起的子进程：合并的输出与退出结果。
type childProcess struct {
	cmd     *exec.Cmd
	input   io.WriteCloser
	done    chan error
	mu      sync.Mutex
	buf     strings.Builder
	stopped bool
}

func startProcess(t *testing.T, process *exec.Cmd) *childProcess {
	t.Helper()
	input, err := process.StdinPipe()
	require.NoError(t, err)
	reader, writer := io.Pipe()
	process.Stdout, process.Stderr = writer, writer
	require.NoError(t, process.Start())
	child := &childProcess{cmd: process, input: input, done: make(chan error, 1)}
	go func() {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			child.mu.Lock()
			child.buf.WriteString(scanner.Text() + "\n")
			child.mu.Unlock()
		}
	}()
	go func() {
		err := process.Wait()
		_ = writer.Close()
		child.done <- err
	}()
	return child
}

func (c *childProcess) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// stop 关 stdin 请子进程退出，最多等 10 秒；可以重复调用。
func (c *childProcess) stop(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	c.mu.Unlock()
	_ = c.input.Close()
	select {
	case err := <-c.done:
		if err != nil {
			t.Errorf("子进程退出出错：%v\n%s", err, c.output())
		}
	case <-time.After(10 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.done
		t.Errorf("子进程没有退出：%s", c.output())
	}
}
