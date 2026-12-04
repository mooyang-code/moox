package bootstrap

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report/logsink"
)

// selfSubmitTimeout 是自己的一批等落盘的最长时间，与服务目录里 Ingest 的超时相同；超时按通道问题原样重发，
// 重发的批次按序号判为重复，等同一次落盘的结果。
const selfSubmitTimeout = 10 * time.Second

// selfIdentity 是 logcenter 自己日志的流：组件名、主机取部署注入的 MOOX_SERVICE_NAME、MOOX_NODE_ID，本机运行时取默认值。
func selfIdentity() logsink.Identity {
	identity := logsink.Identity{
		Component: strings.TrimSpace(os.Getenv("MOOX_SERVICE_NAME")),
		Host:      strings.TrimSpace(os.Getenv("MOOX_NODE_ID")),
	}
	if identity.Component == "" {
		identity.Component = Component
	}
	if identity.Host == "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			identity.Host = host
		} else {
			identity.Host = "local"
		}
	}
	return identity
}

// attachSelfLog 把 logcenter 自己的日志接到本地写入：logsink 攒好的批次直接交给 Ingester.Submit，与经网关来的 Ingest 走同一条路
// （同样校验、按批次序号去重、落盘后才算收下），不走网络。接上之前的日志在 logsink 队列里等着。
func attachSelfLog(ingester *ingest.Ingester) bool {
	return logsink.Attach(selfIdentity(), func(ctx context.Context, req *logshippb.IngestReq) error {
		ctx, cancel := context.WithTimeout(ctx, selfSubmitTimeout)
		defer cancel()
		_, err := ingester.Submit(ctx, req)
		return classifySelfSubmit(err)
	})
}

// classifySelfSubmit 按设计 5.3 给本地写入的错误分类：正在停止、等落盘超时是通道问题，原样重发；
// 批次不合法、盘满拒收是这一批的问题，logsink 丢掉这一批并计数。
func classifySelfSubmit(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ingest.ErrClosed), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return logsink.Temporary(err)
	default:
		return err
	}
}
