package bootstrap

import (
	"context"
	"os"
	"strings"
	"sync/atomic"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"go.uber.org/zap/zapcore"
)

// selfIdentity 是 logcenter 自己日志的流与启动号：组件名、主机取部署注入的 MOOX_SERVICE_NAME、MOOX_NODE_ID，本机运行时取默认值。
func selfIdentity() logsink.Identity {
	identity := logsink.Identity{
		ServiceName: strings.TrimSpace(os.Getenv("MOOX_SERVICE_NAME")),
		InstanceID:  strings.TrimSpace(os.Getenv("MOOX_INSTANCE_ID")),
		NodeID:      strings.TrimSpace(os.Getenv("MOOX_NODE_ID")),
		BootID:      logsink.ProcessBootID(),
	}
	if identity.ServiceName == "" {
		identity.ServiceName = "logcenter"
	}
	if identity.NodeID == "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			identity.NodeID = host
		} else {
			identity.NodeID = "local"
		}
	}
	return identity
}

// attachSelfLog 让 logcenter 自己 Info 及以上的日志经 logsink 直接写本地存储（阶段 2 的临时接法，阶段 3 改接合成一路后的接口）。
// logsink 这一路只在接上之后才收日志，接上之前的日志只在本机文件里；这一路的记录不带序号，这里按到达顺序在本进程内编号。
// 写入失败时 logsink 丢弃这一批、计数并每分钟最多写一行标准错误，不会再写日志。
func attachSelfLog(ingester *ingest.Ingester) bool {
	identity := selfIdentity()
	var seq atomic.Uint64
	return logsink.SetShipper(identity, zapcore.InfoLevel, func(ctx context.Context, id logsink.Identity, records []logsink.Record) error {
		out := make([]*logshippb.LogRecord, 0, len(records))
		for i := range records {
			if rec := selfRecord(&records[i]); rec != nil {
				rec.Seq = seq.Add(1)
				out = append(out, rec)
			}
		}
		_, err := ingester.Append(ctx, id.ServiceName, id.NodeID, id.BootID, out)
		return err
	})
}

// selfRecord 把 logsink 的记录转成上报格式：dpanic 记为 error、panic 记为 fatal；trace_id 字段单独成列；
// 与内置列重名的其余字段丢掉（否则整行会被写入校验丢弃）。
func selfRecord(r *logsink.Record) *logshippb.LogRecord {
	level := r.Level
	switch level {
	case "dpanic":
		level = "error"
	case "panic":
		level = "fatal"
	case "debug":
		return nil
	}
	rec := &logshippb.LogRecord{
		LoggedAt: r.Time.UnixMilli(),
		Level:    level,
		Message:  r.Message,
		Caller:   r.Caller,
		Event:    r.Event,
	}
	for key, value := range r.Fields {
		switch {
		case key == "trace_id":
			rec.TraceId = value
		case ingest.ReservedKey(key):
		default:
			if rec.Fields == nil {
				rec.Fields = make(map[string]string, len(r.Fields))
			}
			rec.Fields[key] = value
		}
	}
	return rec
}
