// Package tracetest 是测试里核对日志字段（trace_id 等）用的辅助，只给 _test.go 引入。
package tracetest

import (
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

const writerName = "tracetest_observer"

// observerWriter 把 zap 观察器的 core 交给 tRPC 的 logger。
type observerWriter struct{ core zapcore.Core }

func (observerWriter) Type() string { return "log" }

func (w observerWriter) Setup(_ string, decoder plugin.Decoder) error {
	output := decoder.(*log.Decoder)
	output.Core, output.ZapLevel = w.core, zap.NewAtomicLevelAt(zapcore.DebugLevel)
	return nil
}

// Observe 把 tRPC 的默认 logger 换成观察器（Debug 级），测试结束时换回原来的；返回记下的日志。
// 换的是进程级的默认 logger：用它的测试不要 t.Parallel。在换之前建好的上下文（tracecontext.Start、过滤器）
// 用的是旧 logger，要在 Observe 之后再建。
func Observe(t testing.TB) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	log.RegisterWriter(writerName, observerWriter{core: core})
	previous := log.GetDefaultLogger()
	log.SetLogger(log.NewZapLog(log.Config{{Writer: writerName}}))
	t.Cleanup(func() { log.SetLogger(previous) })
	return logs
}

// Values 返回一条日志里某个键的全部取值（同名字段出现几次就有几个）。
func Values(entry observer.LoggedEntry, key string) []string {
	var values []string
	for _, field := range entry.Context {
		if field.Key == key {
			values = append(values, field.String)
		}
	}
	return values
}
