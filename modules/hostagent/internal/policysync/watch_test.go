package policysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/notification"
	"github.com/stretchr/testify/require"
)

// watchHarness 是直推判断的测试台：可控时钟、记下推送的消息；拉取结果由每次 Observe 直接给出。
type watchHarness struct {
	watch *Watch
	clock time.Time
	sent  []notification.Message
	local bool
}

func newWatchHarness() *watchHarness {
	h := &watchHarness{clock: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	h.watch = &Watch{host: "storage", local: func() bool { return h.local }, now: func() time.Time { return h.clock },
		send: func(_ context.Context, message notification.Message) error {
			h.sent = append(h.sent, message)
			return nil
		}}
	return h
}

// startedMs 是测试里 Monitor 的启动时刻（毫秒）。
var startedMs = time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC).UnixMilli()

func (h *watchHarness) tick(startedAt int64, err error) {
	h.watch.Observe(context.Background(), startedAt, err)
	h.clock = h.clock.Add(time.Minute)
}

func (h *watchHarness) titles() []string {
	out := make([]string, 0, len(h.sent))
	for _, message := range h.sent {
		out = append(out, message.Title)
	}
	return out
}

// 非控制机上连续 3 次拉取失败推送“控制机或 Monitor 不可达”（只推一次），之后第一次成功推一条恢复；控制机上不推。
func TestWatchPushesUnreachableAfterThreeFailuresAndRecovers(t *testing.T) {
	h := newWatchHarness()
	down := errors.New("dial control:11003: connection refused")
	h.tick(startedMs, nil)
	h.tick(0, down)
	h.tick(0, down)
	require.Empty(t, h.sent, "两次失败还不推送")
	h.tick(0, down)
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）"}, h.titles())
	require.Equal(t, notification.SeverityCritical, h.sent[0].Severity)
	require.Contains(t, h.sent[0].Body, "connection refused")
	h.tick(0, down)
	require.Len(t, h.sent, 1, "持续失败不重复推送")
	h.tick(startedMs, nil)
	require.Len(t, h.sent, 2)
	require.Equal(t, "【MooX】控制机与 Monitor 已恢复可达（由 storage 观测）", h.sent[1].Title)
	require.Equal(t, notification.SeverityInfo, h.sent[1].Severity)
	require.Equal(t, h.sent[0].Key, h.sent[1].Key, "恢复与告警是同一个对象")

	control := newWatchHarness()
	control.local = true
	for i := 0; i < 5; i++ {
		control.tick(0, down)
	}
	require.Empty(t, control.sent, "本机部署了 Monitor 时不推送")
}

// 10 分钟内 Monitor 的启动时间变了 3 次推送“Monitor 反复重启”（每次拉起后都能应答，连续失败发现不了）；
// 窗口里的变化少于 3 次后推一条恢复。第一次看到的启动时间不算变化。
func TestWatchPushesMonitorRestartLoopAndRecovers(t *testing.T) {
	h := newWatchHarness()
	h.tick(startedMs+1, nil)
	h.tick(startedMs+2, nil)
	h.tick(startedMs+2, nil)
	h.tick(startedMs+3, nil)
	require.Empty(t, h.sent, "10 分钟内变了 2 次还不推送")
	h.tick(startedMs+4, nil)
	require.Equal(t, []string{"【MooX】Monitor 反复重启（由 storage 观测）"}, h.titles())
	require.Contains(t, h.sent[0].Body, "变了 3 次")
	require.Contains(t, h.sent[0].Body, "连续部署控制机三次也会出现这一条")
	for i := 0; i < 7; i++ {
		h.tick(startedMs+4, nil)
	}
	require.Len(t, h.sent, 1, "还在窗口里，不推恢复")
	h.tick(startedMs+4, nil)
	require.Len(t, h.sent, 2)
	require.Equal(t, "【MooX】Monitor 不再反复重启（由 storage 观测）", h.sent[1].Title)
}

// “Monitor 反复重启”之后 Monitor 停死（拉取一直失败）：窗口滑过 10 分钟也不推“不再反复重启”，
// 期间只按连续失败推“不可达”；之后第一次拉取成功才推两条恢复。
func TestWatchDoesNotRecoverMonitorRestartWhileUnreachable(t *testing.T) {
	h := newWatchHarness()
	for i := int64(1); i <= 4; i++ {
		h.tick(startedMs+i, nil)
	}
	require.Equal(t, []string{"【MooX】Monitor 反复重启（由 storage 观测）"}, h.titles())
	down := errors.New("dial control:11003: connection refused")
	for i := 0; i < int(RestartWindow/time.Minute)+5; i++ {
		h.tick(0, down)
	}
	require.Equal(t, []string{"【MooX】Monitor 反复重启（由 storage 观测）", "【MooX】控制机或 Monitor 不可达（由 storage 观测）"}, h.titles(),
		"失联期间窗口滑过也不推“不再反复重启”")
	h.tick(startedMs+4, nil)
	require.Equal(t, []string{
		"【MooX】Monitor 反复重启（由 storage 观测）",
		"【MooX】控制机或 Monitor 不可达（由 storage 观测）",
		"【MooX】控制机与 Monitor 已恢复可达（由 storage 观测）",
		"【MooX】Monitor 不再反复重启（由 storage 观测）",
	}, h.titles(), "恢复应答后两条恢复各推一次")
}

// 拉取的结果交给直推判断：响应里的 Monitor 启动时间传过去，失败时传错误。
func TestSyncerHandsFetchResultToWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-agent", "host-policy.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	var fetchErr error
	syncer, err := New(path, func(context.Context, *monitorpb.SyncHostAgentReq) (*monitorpb.SyncHostAgentRsp, error) {
		return &monitorpb.SyncHostAgentRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, MonitorStartedAt: startedMs}, fetchErr
	})
	require.NoError(t, err)
	var seen []string
	h := newWatchHarness()
	h.watch.send = func(_ context.Context, message notification.Message) error {
		seen = append(seen, message.Title)
		return nil
	}
	syncer.SetWatch(h.watch)
	_, err = syncer.SyncOnce(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, startedMs, h.watch.lastStart)
	fetchErr = errors.New("gateway unavailable")
	for i := 0; i < UnreachableAfter; i++ {
		_, _ = syncer.SyncOnce(t.Context(), nil)
	}
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）"}, seen)
}

// “不可达”没有送达（全新安装时渠道还没缓存）就不推“已恢复”：用户不能收到一条从没告警过的恢复。
func TestWatchRecoversOnlyAfterTheAlertWasDelivered(t *testing.T) {
	h := newWatchHarness()
	deliver := false
	h.watch.send = func(_ context.Context, message notification.Message) error {
		if !deliver {
			return errors.New("主机策略缓存里没有告警渠道")
		}
		h.sent = append(h.sent, message)
		return nil
	}
	down := errors.New("dial control:11003: connection refused")
	for i := 0; i < UnreachableAfter; i++ {
		h.tick(0, down)
	}
	deliver = true
	h.tick(startedMs, nil)
	require.Empty(t, h.sent, "告警没送达，恢复也不推")
	for i := 0; i < UnreachableAfter; i++ {
		h.tick(0, down)
	}
	h.tick(startedMs, nil)
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）", "【MooX】控制机与 Monitor 已恢复可达（由 storage 观测）"}, h.titles())
}

// flakySend 让推送按 deliver 决定成败，每次尝试都记下标题；送达的另记一份。
func (h *watchHarness) flakySend(deliver *bool, attempts *[]string) {
	h.watch.send = func(_ context.Context, message notification.Message) error {
		*attempts = append(*attempts, message.Title)
		if !*deliver {
			return errors.New("全部渠道推送失败：wecom：timeout")
		}
		h.sent = append(h.sent, message)
		return nil
	}
}

// 第 3 次失败时的“不可达”没送达：之后每分钟重推，送达后不再推；恢复同样没送达就在下一次成功时重推，送达后不再推。
func TestWatchRetriesUnreachableAndRecoveryUntilDelivered(t *testing.T) {
	h := newWatchHarness()
	deliver := false
	var attempts []string
	h.flakySend(&deliver, &attempts)
	down := errors.New("dial control:11003: connection refused")
	for i := 0; i < UnreachableAfter; i++ {
		h.tick(0, down)
	}
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）"}, attempts, "第 3 次失败推送一次")
	require.Empty(t, h.sent)
	deliver = true
	h.tick(0, down)
	require.Len(t, attempts, 2, "第 3 次推送失败后，第 4 次失败重推")
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）"}, h.titles())
	require.Contains(t, h.sent[0].Body, "连续 4 次")
	h.tick(0, down)
	require.Len(t, attempts, 2, "送达后持续失败不再推")

	deliver = false
	h.tick(startedMs, nil)
	require.Len(t, attempts, 3, "恢复推送一次")
	require.Len(t, h.sent, 1)
	deliver = true
	h.tick(startedMs, nil)
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）", "【MooX】控制机与 Monitor 已恢复可达（由 storage 观测）"}, h.titles(),
		"恢复没送达，下一次成功时重推")
	h.tick(startedMs, nil)
	require.Len(t, attempts, 4, "恢复送达后不再推")
}

// 恢复没送达时又开始失败：用户还没收到恢复，失败满 3 次也不再重复告警；之后成功时推恢复。
func TestWatchKeepsTheAlertUntilTheRecoveryIsDelivered(t *testing.T) {
	h := newWatchHarness()
	deliver := true
	var attempts []string
	h.flakySend(&deliver, &attempts)
	down := errors.New("dial control:11003: connection refused")
	for i := 0; i < UnreachableAfter; i++ {
		h.tick(0, down)
	}
	deliver = false
	h.tick(startedMs, nil)
	require.Len(t, attempts, 2, "恢复推送失败")
	for i := 0; i < UnreachableAfter+1; i++ {
		h.tick(0, down)
	}
	require.Len(t, attempts, 2, "失败期间不推恢复，也不重复告警")
	deliver = true
	h.tick(startedMs, nil)
	require.Equal(t, []string{"【MooX】控制机或 Monitor 不可达（由 storage 观测）", "【MooX】控制机与 Monitor 已恢复可达（由 storage 观测）"}, h.titles())
}

// “Monitor 反复重启”没送达：窗口里的变化仍不少于 3 次时下一分钟重推，送达后不再推。
func TestWatchRetriesMonitorRestartUntilDelivered(t *testing.T) {
	h := newWatchHarness()
	deliver := false
	var attempts []string
	h.flakySend(&deliver, &attempts)
	for i := int64(1); i <= 4; i++ {
		h.tick(startedMs+i, nil)
	}
	require.Equal(t, []string{"【MooX】Monitor 反复重启（由 storage 观测）"}, attempts)
	require.Empty(t, h.sent)
	deliver = true
	h.tick(startedMs+4, nil)
	require.Equal(t, []string{"【MooX】Monitor 反复重启（由 storage 观测）"}, h.titles(), "下一分钟重推并送达")
	h.tick(startedMs+4, nil)
	require.Len(t, attempts, 2, "送达后不再推")
}

// 本机写主机策略缓存失败时 Monitor 是可达的：不算拉取失败，不推“不可达”。
func TestSyncerLocalWriteFailureIsNotUnreachable(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(blocked, []byte("x"), 0o600))
	syncer, err := New(filepath.Join(blocked, "host-policy.json"), func(context.Context, *monitorpb.SyncHostAgentReq) (*monitorpb.SyncHostAgentRsp, error) {
		return &monitorpb.SyncHostAgentRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, MonitorStartedAt: startedMs}, nil
	})
	require.NoError(t, err)
	h := newWatchHarness()
	syncer.SetWatch(h.watch)
	for i := 0; i < UnreachableAfter+1; i++ {
		_, err = syncer.SyncOnce(t.Context(), nil)
		require.Error(t, err, "写缓存失败照样报错")
	}
	require.Empty(t, h.sent)
	require.Equal(t, startedMs, h.watch.lastStart)
}

type funcSender func(context.Context, notification.Message) error

func (f funcSender) Send(ctx context.Context, message notification.Message) error {
	return f(ctx, message)
}

// sendToPolicyChannels 必须遍历全部渠道发送，不能在首个渠道成功后提前返回；至少一个渠道送达即返回 nil，全失败返回错误并脱敏 URL。
func TestSendToPolicyChannelsDeliversToAllChannels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-policy.json")
	channels := []Channel{
		{Type: "wecom", WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k1"},
		{Type: "feishu", WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/k2", Secret: "sec-2"},
		{Type: "webhook", WebhookURL: "https://alerts.example.com/hook/k3"},
	}
	require.NoError(t, WritePolicy(path, Policy{
		Version:              1,
		FetchedAt:            time.Now().UTC(),
		NotificationChannels: channels,
	}))
	msg := notification.Message{Title: "控制机不可达", Body: "连续 3 次失败"}

	// 1. 全部渠道成功：3 个渠道全部收到消息，绝不在首个成功后提前返回。
	var delivered []string
	err := sendToPolicyChannels(context.Background(), path, msg, func(cfg notification.ChannelConfig) (notification.Sender, error) {
		return funcSender(func(_ context.Context, m notification.Message) error {
			require.Equal(t, msg.Title, m.Title)
			delivered = append(delivered, string(cfg.Type))
			return nil
		}), nil
	}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"wecom", "feishu", "webhook"}, delivered)

	// 2. 部分渠道失败：仍继续发给剩余渠道，至少一个送达即返回 nil，并记录脱敏日志。
	delivered = nil
	var logs []string
	err = sendToPolicyChannels(context.Background(), path, msg, func(cfg notification.ChannelConfig) (notification.Sender, error) {
		return funcSender(func(context.Context, notification.Message) error {
			if cfg.Type == notification.ChannelTypeFeishu {
				return fmt.Errorf("post %s: 500", cfg.WebhookURL)
			}
			delivered = append(delivered, string(cfg.Type))
			return nil
		}), nil
	}, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	require.NoError(t, err)
	require.Equal(t, []string{"wecom", "webhook"}, delivered)
	require.Len(t, logs, 1)
	require.Contains(t, logs[0], "2/3")
	require.Contains(t, logs[0], "<webhook>")
	require.NotContains(t, logs[0], "hook/k2")

	// 3. 全部渠道失败：遍历全部渠道后返回聚合错误，且脱敏 WebhookURL。
	var attempted []string
	err = sendToPolicyChannels(context.Background(), path, msg, func(cfg notification.ChannelConfig) (notification.Sender, error) {
		return funcSender(func(context.Context, notification.Message) error {
			attempted = append(attempted, string(cfg.Type))
			return fmt.Errorf("failed %s", cfg.WebhookURL)
		}), nil
	}, nil)
	require.Error(t, err)
	require.Equal(t, []string{"wecom", "feishu", "webhook"}, attempted)
	require.Contains(t, err.Error(), "全部渠道推送失败")
	require.NotContains(t, err.Error(), "key=k1")
	require.NotContains(t, err.Error(), "hook/k2")
	require.NotContains(t, err.Error(), "hook/k3")
}
