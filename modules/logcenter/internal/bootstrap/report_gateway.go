package bootstrap

import (
	"context"
	"time"

	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/gatewayclient/deployenv"
	"trpc.group/trpc-go/trpc-go/log"
)

// 建发指标上报用的网关客户端失败后每 5 秒重试，失败日志每分钟最多一条。
const (
	reportGatewayRetry    = 5 * time.Second
	reportGatewayLogEvery = time.Minute
)

// reportClient 是建好的网关客户端（*gatewayclient.Client），测试里替换。
type reportClient interface {
	gatewayclient.Invoker
	Close() error
}

// dialReportGateway 按部署环境变量建网关客户端，配置与 logship 相同（都用 deployenv）。
func dialReportGateway(env deployenv.Env) (reportClient, error) { return deployenv.Dial(env) }

// connectReportGateway 反复建发指标上报用的网关客户端，建成后交给 useGateway（report.UseGateway）。logcenter 不引入 logship
// （自己的日志直接写本地），所以客户端自己建。交进去的客户端归整个进程、之后不再关闭（与 logship 相同）：report.UseGateway
// 只认第一次交进来的那个、不可替换，在这里关掉会让进程级的上报客户端永久失效；没被采用（本进程已经有了）的当场关掉。
// 本机网关还没起来等建不成时每 5 秒重试，ctx 结束就停；部署环境变量不全（本机运行）时只记一条日志，指标不上报。
func connectReportGateway(ctx context.Context, env deployenv.Env, interval time.Duration, dial func(deployenv.Env) (reportClient, error), useGateway func(gatewayclient.Invoker) bool) {
	if err := env.Validate(); err != nil {
		log.Warnf("%v，日志中心的指标不上报", err)
		return
	}
	var reported time.Time
	for {
		client, err := dial(env)
		if err == nil {
			if !useGateway(client) {
				_ = client.Close()
			}
			return
		}
		if now := time.Now(); now.Sub(reported) >= reportGatewayLogEvery {
			reported = now
			log.Warnf("建指标上报用的网关客户端失败，%s 后重试：%v", interval, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
