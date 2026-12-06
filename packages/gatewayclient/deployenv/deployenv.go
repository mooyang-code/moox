// Package deployenv 用部署渲染写进每个组件环境文件的变量建本进程的网关客户端：Internal 模式、本机主机签名私钥、
// 目录从本机网关取。logship（日志与指标上报共用一个客户端）和不引入 logship 的日志中心都用它建客户端。
// 本包没有 init 副作用，引入它不会装配日志输出。
package deployenv

import (
	"fmt"
	"os"
	"strings"

	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"trpc.group/trpc-go/trpc-go/codec"
)

// Env 是建网关客户端要用的部署环境变量。
type Env struct {
	// Component 是组件 ID（MOOX_SERVICE_NAME），也是调用方名。
	Component string
	// Host 是本机的主机 ID（MOOX_NODE_ID），也是签名主机。
	Host string
	// HostKeyFile 是本机签名私钥（MOOX_HOST_KEY_FILE）。
	HostKeyFile string
	// CAFile 是 MooX 私有 CA（MOOX_CA_FILE）。
	CAFile string
	// LocalAddress 是本机网关的目录地址（MOOX_GATEWAY_LOCAL_ADDRESS），为空时用 127.0.0.1:11002。
	LocalAddress string
}

// EnvFromOS 读部署环境变量。
func EnvFromOS() Env {
	get := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	return Env{
		Component:    get("MOOX_SERVICE_NAME"),
		Host:         get("MOOX_NODE_ID"),
		HostKeyFile:  get("MOOX_HOST_KEY_FILE"),
		CAFile:       get("MOOX_CA_FILE"),
		LocalAddress: get("MOOX_GATEWAY_LOCAL_ADDRESS"),
	}
}

// Validate 检查必填的变量都在。
func (e Env) Validate() error {
	var missing []string
	for _, item := range []struct{ name, value string }{
		{"MOOX_SERVICE_NAME", e.Component}, {"MOOX_NODE_ID", e.Host},
		{"MOOX_HOST_KEY_FILE", e.HostKeyFile}, {"MOOX_CA_FILE", e.CAFile},
	} {
		if item.value == "" {
			missing = append(missing, item.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("缺少环境变量 %s", strings.Join(missing, "、"))
	}
	return nil
}

// Dial 建本进程的网关客户端：Internal 模式、用本机密钥签名、不设目录缓存。读不到密钥、本机网关取不到初始目录时返回错误。
func Dial(env Env) (*gatewayclient.Client, error) {
	key, err := gatewayauth.ReadSigningKey(env.HostKeyFile)
	if err != nil {
		return nil, fmt.Errorf("读本机签名私钥：%w", err)
	}
	return gatewayclient.New(gatewayclient.Config{
		Mode:          gatewayclient.Internal,
		Credentials:   gatewayauth.Credentials{Caller: env.Component, Host: env.Host, Key: key},
		LocalHostID:   env.Host,
		LocalAddress:  env.LocalAddress,
		CAFile:        env.CAFile,
		Serialization: codec.SerializationTypePB,
	})
}
