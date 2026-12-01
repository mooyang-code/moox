// Package rpcclient 是 moox-cli 经 SSH 网关以强类型 protobuf 调各模块的客户端：
// Collector 的采集任务、云账号、代码包与云函数，Admin 的密钥读取，以及公共的 InvokeChecked 辅助函数。
package rpcclient

import (
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

// Client borrows the command-owned SSH gateway.
type Client struct {
	Gateway gatewayclient.Invoker
	SpaceID string
	// HostID 非空时把调用发到这台主机，用于只在个别主机上部署的服务（如 HostAgentMgr）。
	HostID string
}
