// Package test 起真实的 moox-logcenter 进程做端到端验证：写入、查询、Hits、kill -9 后重启不丢已确认的批次也不重复，
// 以及 logcenter 自己的日志经 logsink 写进了存储。
package test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

const recordsPerBatch = 50

func TestProcessIngestQueryCrashRestart(t *testing.T) {
	binary := buildLogCenter(t)
	env := newProcessEnv(t, binary)

	proc := env.start(t)
	lc := env.client()
	ctx := t.Context()
	boot := fmt.Sprintf("b%d", time.Now().UnixNano())
	now := time.Now()

	// 1. 写 20 批，每批落盘后才回成功。
	acked := map[string]bool{}
	for seq := uint64(1); seq <= 20; seq++ {
		rsp, err := lc.Ingest(ctx, batch(boot, seq, now))
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
		require.EqualValues(t, recordsPerBatch, rsp.GetAccepted())
		acked[batchKey(boot, seq)] = true
	}
	// 重发的批次不再写，回 duplicate。
	rsp, err := lc.Ingest(ctx, batch(boot, 7, now))
	require.NoError(t, err)
	require.True(t, rsp.GetDuplicate())
	// 整批身份不合法是业务错误。
	bad := batch(boot, 21, now)
	bad.Component = "bad@name"
	rsp, err = lc.Ingest(ctx, bad)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())

	start, end := now.Add(-time.Hour).UnixMilli(), now.Add(time.Hour).UnixMilli()
	rows := queryAll(t, lc, start, end, "asc")
	checkRows(t, rows, acked)
	hits, err := lc.Hits(ctx, &logcenterpb.HitsReq{StartAt: start, EndAt: end, Filter: &logcenterpb.Filter{Components: []string{"e2e"}}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, hits.GetRetInfo().GetCode())
	require.EqualValues(t, len(rows), hits.GetTotal())
	require.NotEmpty(t, hits.GetLogsql())

	// 2. 四个上报端（各自的启动号，批次串行发送）一边写，一边 kill -9：只要求已确认的批次都在。
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(boot string) {
			defer wg.Done()
			for seq := uint64(1); ; seq++ {
				callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				rsp, err := lc.Ingest(callCtx, batch(boot, seq, now))
				cancel()
				if err != nil {
					return
				}
				if rsp.GetRetInfo().GetCode() == commonpb.ErrorCode_SUCCESS {
					mu.Lock()
					acked[batchKey(boot, seq)] = true
					mu.Unlock()
				}
			}
		}(fmt.Sprintf("%s-w%d", boot, w))
	}
	time.Sleep(1500 * time.Millisecond)
	require.NoError(t, proc.Process.Kill())
	_ = proc.Wait()
	wg.Wait()
	require.Greater(t, len(acked), 20, "kill 之前应有并发写入的批次已确认")

	// 3. 重启：已确认的批次都在，没有重复行。
	proc = env.start(t)
	rows = queryAll(t, lc, start, end, "desc")
	checkRows(t, rows, acked)

	// 4. logcenter 自己 Info 及以上的日志经 logsink 写进了存储（logsink 每 2 秒发一批，落盘再 1 秒）。
	require.Eventually(t, func() bool {
		rsp, err := lc.Query(ctx, &logcenterpb.QueryReq{
			StartAt: start, EndAt: time.Now().Add(time.Minute).UnixMilli(),
			Filter: &logcenterpb.Filter{Components: []string{"logcenter"}, Keyword: "日志中心已启动"},
		})
		return err == nil && rsp.GetRetInfo().GetCode() == commonpb.ErrorCode_SUCCESS && len(rsp.GetRows()) > 0
	}, 15*time.Second, 500*time.Millisecond)
	// 按事件名能查到自己的 process_started（执行计划 3.10）：带版本字段，流是部署注入的组件与主机。
	var started []*logcenterpb.LogRow
	require.Eventually(t, func() bool {
		rsp, err := lc.Query(ctx, &logcenterpb.QueryReq{
			StartAt: start, EndAt: time.Now().Add(time.Minute).UnixMilli(),
			Filter: &logcenterpb.Filter{Components: []string{"logcenter"}, Event: "process_started"},
		})
		if err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_SUCCESS {
			return false
		}
		started = rsp.GetRows()
		return len(started) > 0
	}, 15*time.Second, 500*time.Millisecond)
	for _, row := range started {
		require.Equal(t, "process_started", row.GetEvent())
		require.Equal(t, "info", row.GetLevel())
		require.Equal(t, "e2e-host", row.GetHost())
		require.NotEmpty(t, row.GetFields()["version"])
		require.Contains(t, row.GetMessage(), "logcenter 启动（版本 "+row.GetFields()["version"]+"，启动号 "+row.GetBoot()+"）")
	}

	// 5. 正常退出：退出码 0。
	require.NoError(t, proc.Process.Signal(syscall.SIGTERM))
	require.NoError(t, proc.Wait())
}

func batch(boot string, seq uint64, now time.Time) *logshippb.IngestReq {
	req := &logshippb.IngestReq{Component: "e2e", Host: "h1", Boot: boot, BatchSeq: seq}
	for i := range recordsPerBatch {
		level := []string{"info", "warn", "error"}[i%3]
		req.Records = append(req.Records, &logshippb.LogRecord{
			LoggedAt: now.Add(time.Duration(seq*recordsPerBatch+uint64(i)) * time.Millisecond).UnixMilli(),
			Level:    level,
			Message:  fmt.Sprintf("batch %d record %d", seq, i),
			Caller:   "e2e/process_e2e_test.go:1",
			Seq:      seq*1000 + uint64(i),
			Fields:   map[string]string{"batch": fmt.Sprint(seq)},
		})
	}
	return req
}

// queryAll 按方向翻完全部 e2e 的行。
func queryAll(t *testing.T, lc logcenterpb.LogCenterClientProxy, start, end int64, order string) []*logcenterpb.LogRow {
	t.Helper()
	var out []*logcenterpb.LogRow
	cursor := ""
	for {
		rsp, err := lc.Query(t.Context(), &logcenterpb.QueryReq{
			StartAt: start, EndAt: end, Filter: &logcenterpb.Filter{Components: []string{"e2e"}},
			Limit: 333, Cursor: cursor, Order: order,
		})
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
		out = append(out, rsp.GetRows()...)
		if !rsp.GetHasMore() {
			return out
		}
		cursor = rsp.GetNextCursor()
	}
}

func batchKey(boot string, seq uint64) string { return fmt.Sprintf("%s/%d", boot, seq) }

// checkRows 校验：没有重复行；已确认的批次每一行都在；未确认的批次要么整批在、要么整批不在。
func checkRows(t *testing.T, rows []*logcenterpb.LogRow, acked map[string]bool) {
	t.Helper()
	seen := map[string]bool{}
	perBatch := map[string]int{}
	for _, r := range rows {
		key := fmt.Sprintf("%s/%d", r.GetBoot(), r.GetSeq())
		require.False(t, seen[key], "重复行 %s", key)
		seen[key] = true
		perBatch[batchKey(r.GetBoot(), parseUint(t, r.GetFields()["batch"]))]++
	}
	for key := range acked {
		require.Equal(t, recordsPerBatch, perBatch[key], "已确认的批次 %s 不完整", key)
	}
	for key, n := range perBatch {
		require.Equal(t, recordsPerBatch, n, "批次 %s 只写进了一部分", key)
	}
}

func parseUint(t *testing.T, s string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err)
	return v
}

func buildLogCenter(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("MOOX_LOGCENTER_E2E_BINARY"); path != "" {
		return path
	}
	binary := filepath.Join(t.TempDir(), "moox-logcenter")
	out, err := exec.Command("go", "build", "-o", binary, "../cmd/logcenter").CombinedOutput()
	require.NoError(t, err, "build moox-logcenter: %s", out)
	return binary
}

type processEnv struct {
	binary, root                     string
	servicePort, healthPort, metrics int
}

func newProcessEnv(t *testing.T, binary string) *processEnv {
	t.Helper()
	root := t.TempDir()
	env := &processEnv{binary: binary, root: root, servicePort: freePort(t), healthPort: freePort(t), metrics: freePort(t)}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "config"), 0o755))
	app, err := os.ReadFile("../config/app.yaml")
	require.NoError(t, err)
	appText := strings.Replace(string(app), "data_dir: ./data/logcenter", "data_dir: "+filepath.Join(root, "data"), 1)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config", "app.yaml"), []byte(appText), 0o644))
	framework, err := os.ReadFile("../config/trpc_go.yaml")
	require.NoError(t, err)
	text := string(framework)
	for old, port := range map[string]int{"port: 11460": env.servicePort, "port: 11461": env.healthPort, "port: 12980": env.metrics} {
		require.Contains(t, text, old)
		text = strings.Replace(text, old, fmt.Sprintf("port: %d", port), 1)
	}
	text = strings.Replace(text, "log_path: ./logs", "log_path: "+filepath.Join(root, "logs"), 1)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config", "trpc_go.yaml"), []byte(text), 0o644))
	return env
}

func (e *processEnv) start(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(e.binary, "-config", filepath.Join(e.root, "config", "app.yaml"), "-conf", filepath.Join(e.root, "config", "trpc_go.yaml"))
	cmd.Dir = e.root
	cmd.Env = append(os.Environ(), "MOOX_SERVICE_NAME=logcenter", "MOOX_NODE_ID=e2e-host", "MOOX_INSTANCE_ID=", "MOOX_METRICS_EVENTBUS_URL=")
	stderr, err := os.OpenFile(filepath.Join(e.root, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stderr.Close() })
	cmd.Stdout, cmd.Stderr = stderr, stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	url := fmt.Sprintf("http://127.0.0.1:%d/readyz", e.healthPort)
	require.Eventually(t, func() bool {
		rsp, err := http.Get(url)
		if err != nil {
			return false
		}
		_ = rsp.Body.Close()
		return rsp.StatusCode == http.StatusOK
	}, 20*time.Second, 100*time.Millisecond, "logcenter 没有就绪，标准错误见 %s", filepath.Join(e.root, "stderr.log"))
	return cmd
}

func (e *processEnv) client() logcenterpb.LogCenterClientProxy {
	return logcenterpb.NewLogCenterClientProxy(
		client.WithTarget(fmt.Sprintf("ip://127.0.0.1:%d", e.servicePort)),
		client.WithProtocol("trpc"), client.WithNetwork("tcp"), client.WithTimeout(10*time.Second),
	)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
