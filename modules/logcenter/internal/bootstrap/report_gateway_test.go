package bootstrap

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/gatewayclient/deployenv"
	"github.com/stretchr/testify/require"
)

type fakeReportClient struct{ closed atomic.Bool }

func (*fakeReportClient) Invoke(context.Context, string, string, any, any) error { return nil }
func (c *fakeReportClient) Close() error {
	c.closed.Store(true)
	return nil
}

var reportEnv = deployenv.Env{Component: "logcenter", Host: "control", HostKeyFile: "k", CAFile: "c"}

// processGateway 模拟 report.UseGateway：进程里只认第一次交进来的客户端。
func processGateway() (func(gatewayclient.Invoker) bool, *atomic.Pointer[gatewayclient.Invoker]) {
	var adopted atomic.Pointer[gatewayclient.Invoker]
	return func(invoker gatewayclient.Invoker) bool { return adopted.CompareAndSwap(nil, &invoker) }, &adopted
}

// 建不成就按间隔重试，建成后交给指标上报，用环境里的组件与主机建。
func TestConnectReportGatewayRetriesUntilDialSucceeds(t *testing.T) {
	client := &fakeReportClient{}
	dials := 0
	dial := func(got deployenv.Env) (reportClient, error) {
		require.Equal(t, reportEnv, got)
		dials++
		if dials < 3 {
			return nil, errors.New("initial directory unavailable")
		}
		return client, nil
	}
	useGateway, adopted := processGateway()
	start := time.Now()
	connectReportGateway(context.Background(), reportEnv, 10*time.Millisecond, dial, useGateway)
	require.Equal(t, 3, dials)
	require.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond)
	require.Equal(t, gatewayclient.Invoker(client), *adopted.Load())
	require.False(t, client.closed.Load())
}

// 交进去的客户端归整个进程：之后启动它的上下文结束也不关。同一进程第二次启动（集成测试）时新建的客户端没被采用，
// 当场关掉，第一次交进去的那个仍可用。
func TestConnectReportGatewayKeepsAdoptedClientOpen(t *testing.T) {
	useGateway, adopted := processGateway()
	first := &fakeReportClient{}
	ctx, cancel := context.WithCancel(context.Background())
	connectReportGateway(ctx, reportEnv, time.Millisecond, func(deployenv.Env) (reportClient, error) { return first, nil }, useGateway)
	cancel()
	require.False(t, first.closed.Load(), "上下文结束不关已交进去的客户端")

	second := &fakeReportClient{}
	connectReportGateway(context.Background(), reportEnv, time.Millisecond, func(deployenv.Env) (reportClient, error) { return second, nil }, useGateway)
	require.True(t, second.closed.Load(), "没被采用的客户端当场关掉")
	require.False(t, first.closed.Load())
	require.Equal(t, gatewayclient.Invoker(first), *adopted.Load())
}

// 部署环境变量不全时不建客户端；重试期间上下文结束就停。
func TestConnectReportGatewayStopsWithoutEnvOrOnCancel(t *testing.T) {
	useGateway, adopted := processGateway()
	var dials atomic.Int32
	failing := func(deployenv.Env) (reportClient, error) {
		dials.Add(1)
		return nil, errors.New("gateway not ready")
	}
	connectReportGateway(context.Background(), deployenv.Env{Component: "logcenter"}, time.Millisecond, failing, useGateway)
	require.Zero(t, dials.Load())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		connectReportGateway(ctx, reportEnv, time.Hour, failing, useGateway)
		close(done)
	}()
	require.Eventually(t, func() bool { return dials.Load() > 0 }, time.Second, time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("上下文结束后应停止重试")
	}
	require.Nil(t, adopted.Load())
}
