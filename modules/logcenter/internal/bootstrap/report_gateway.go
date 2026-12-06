package bootstrap

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/report"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/log"
)

// 建发指标上报用的网关客户端失败后每 5 秒重试，失败日志每分钟最多一条。
const (
	reportGatewayRetry    = 5 * time.Second
	reportGatewayLogEvery = time.Minute
)

// reportGatewayEnv 是建网关客户端要用的部署环境变量（部署渲染给每个组件都写了）。
type reportGatewayEnv struct {
	component, host, keyFile, caFile, localAddress string
}

func reportGatewayEnvFromOS() reportGatewayEnv {
	get := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	return reportGatewayEnv{
		component: get("MOOX_SERVICE_NAME"), host: get("MOOX_NODE_ID"),
		keyFile: get("MOOX_HOST_KEY_FILE"), caFile: get("MOOX_CA_FILE"), localAddress: get("MOOX_GATEWAY_LOCAL_ADDRESS"),
	}
}

func (e reportGatewayEnv) complete() bool {
	return e.component != "" && e.host != "" && e.keyFile != "" && e.caFile != ""
}

// dialReportGateway 建日志中心发指标上报用的网关客户端。logcenter 不引入 logship（自己的日志直接写本地），
// 其余组件的指标上报用 logship 建的客户端；这里的配置与 logship.Dial 相同（Internal 模式、本机主机签名私钥、连本机主机网关），改一处要同步另一处。
func dialReportGateway(env reportGatewayEnv) (*gatewayclient.Client, error) {
	key, err := gatewayauth.ReadSigningKey(env.keyFile)
	if err != nil {
		return nil, fmt.Errorf("读本机签名私钥：%w", err)
	}
	return gatewayclient.New(gatewayclient.Config{
		Mode:          gatewayclient.Internal,
		Credentials:   gatewayauth.Credentials{Caller: env.component, Host: env.host, Key: key},
		LocalHostID:   env.host,
		LocalAddress:  env.localAddress,
		CAFile:        env.caFile,
		Serialization: codec.SerializationTypePB,
	})
}

// connectReportGateway 反复建发指标上报用的网关客户端，建成后交给 report.UseGateway，ctx 结束时关掉。
// 本机网关还没起来等建不成时每 5 秒重试；部署环境变量不全（本机运行）时只记一条日志，指标不上报。
func connectReportGateway(ctx context.Context, env reportGatewayEnv, dial func(reportGatewayEnv) (*gatewayclient.Client, error)) {
	if !env.complete() {
		log.Warn("缺少部署环境变量（MOOX_SERVICE_NAME、MOOX_NODE_ID、MOOX_HOST_KEY_FILE、MOOX_CA_FILE），日志中心的指标不上报")
		return
	}
	var reported time.Time
	for {
		client, err := dial(env)
		if err == nil {
			if !report.UseGateway(client) {
				_ = client.Close()
				return
			}
			<-ctx.Done()
			_ = client.Close()
			return
		}
		if now := time.Now(); now.Sub(reported) >= reportGatewayLogEvery {
			reported = now
			log.Warnf("建指标上报用的网关客户端失败，%s 后重试：%v", reportGatewayRetry, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reportGatewayRetry):
		}
	}
}
