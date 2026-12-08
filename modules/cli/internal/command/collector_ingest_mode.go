package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/spf13/cobra"
)

type ingestModeFlags struct {
	File      string
	SpaceID   string
	DatasetID string
	Ingest    string
	Yes       bool
	Wait      time.Duration
}

var (
	ingestModeGetFlags ingestModeFlags
	ingestModeSetFlags ingestModeFlags
)

var collectorIngestModeCmd = &cobra.Command{Use: "ingest-mode", Short: "查看与切换 K 线任务的采集方式（stream 推送 / scf 云函数拉取 / local 本地拉取）"}

var collectorIngestModeGetCmd = &cobra.Command{
	Use:   "get",
	Short: "查看各 K 线任务的采集方式、交接中的生效周期与 collector-stream 实例状态",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runIngestModeGet(cmd.Context(), cmd.OutOrStdout(), ingestModeGetFlags)
	},
}

var collectorIngestModeSetCmd = &cobra.Command{
	Use:   "set",
	Short: "切换采集方式（按生效周期交接；不带 --dataset-id 表示空间全部 K 线任务；默认只预览，--yes 才执行）",
	Long: "--ingest 取 stream（collector-stream 接收推送，补采走它的本地执行端）、scf（云函数定时拉取与补采）或 local（collector-stream 本地定时拉取与补采）。\n" +
		"切到 stream 或 local 要求 collector-stream 在线。没有强制开关：collector-stream 只是旧执行端且心跳超时（180 秒）时，交接计划不等它确认；\n" +
		"Collector 启动不满 180 秒时仍会等。\n" +
		"不带 --yes 时只打印当前状态；带 --yes 时保存并等待对账生成交接计划，打印每个数据集按频率选用的生效周期 P。",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runIngestModeSet(cmd.Context(), cmd.OutOrStdout(), ingestModeSetFlags)
	},
}

func init() {
	collectorCmd.AddCommand(collectorIngestModeCmd)
	collectorIngestModeCmd.AddCommand(collectorIngestModeGetCmd, collectorIngestModeSetCmd)
	for _, item := range []struct {
		cmd   *cobra.Command
		flags *ingestModeFlags
	}{{collectorIngestModeGetCmd, &ingestModeGetFlags}, {collectorIngestModeSetCmd, &ingestModeSetFlags}} {
		item.cmd.Flags().StringVar(&item.flags.File, "file", defaultSetupFile, "部署配置文件；用于解析操作员 SSH 网关")
		item.cmd.Flags().StringVar(&item.flags.SpaceID, "space-id", "", "空间 ID")
		item.cmd.Flags().StringVar(&item.flags.DatasetID, "dataset-id", "", "只处理写这个数据集的任务；留空表示空间全部 K 线任务")
	}
	collectorIngestModeSetCmd.Flags().StringVar(&ingestModeSetFlags.Ingest, "ingest", "", "stream、scf 或 local")
	collectorIngestModeSetCmd.Flags().BoolVar(&ingestModeSetFlags.Yes, "yes", false, "确认切换")
	collectorIngestModeSetCmd.Flags().DurationVar(&ingestModeSetFlags.Wait, "wait", 3*time.Minute, "等待交接计划生成并打印生效周期的最长时间；0 表示不等")
}

type ingestModeSnapshot struct {
	modes  []*collectorpb.IngestMode
	stream *collectorpb.StreamWorkerStatus
}

func (s ingestModeSnapshot) GetModes() []*collectorpb.IngestMode        { return s.modes }
func (s ingestModeSnapshot) GetStream() *collectorpb.StreamWorkerStatus { return s.stream }

func getIngestMode(ctx context.Context, invoke func(context.Context, string, string, any, any) error, spaceID, datasetID string) (ingestModeSnapshot, error) {
	rsp := &collectorpb.GetCollectorStatusRsp{}
	if err := invoke(ctx, "trpc.moox.collector.CollectMgr", "GetCollectorStatus", &collectorpb.GetCollectorStatusReq{SpaceId: spaceID}, rsp); err != nil {
		return ingestModeSnapshot{}, fmt.Errorf("get collector status: %w", err)
	}
	if err := collectorRetError("get collector status", rsp.GetRetInfo()); err != nil {
		return ingestModeSnapshot{}, err
	}
	datasetID = strings.TrimSpace(datasetID)
	modes := rsp.GetIngestModes()
	if datasetID != "" {
		filtered := make([]*collectorpb.IngestMode, 0, len(modes))
		for _, mode := range modes {
			if mode.GetDatasetId() == datasetID {
				filtered = append(filtered, mode)
			}
		}
		modes = filtered
	}
	return ingestModeSnapshot{modes: modes, stream: rsp.GetStream()}, nil
}

func ingestModeView(rsp interface {
	GetModes() []*collectorpb.IngestMode
	GetStream() *collectorpb.StreamWorkerStatus
}) map[string]any {
	modes := make([]map[string]any, 0, len(rsp.GetModes()))
	for _, mode := range rsp.GetModes() {
		item := map[string]any{
			"dataset_id": mode.GetDatasetId(),
			"task_id":    mode.GetTaskId(),
			"ingest":     mode.GetIngest(),
			"enabled":    mode.GetEnabled(),
		}
		if len(mode.GetEffectivePeriods()) > 0 {
			item["effective_periods"] = mode.GetEffectivePeriods()
		}
		modes = append(modes, item)
	}
	view := map[string]any{"modes": modes}
	if stream := rsp.GetStream(); stream != nil {
		view["stream"] = map[string]any{"instance_id": stream.GetInstanceId(), "online": stream.GetOnline(), "heartbeat_at": stream.GetHeartbeatAt(),
			"applied_plan": stream.GetAppliedPlanId(), "connections": len(stream.GetConns()), "version": stream.GetVersion()}
	} else {
		view["stream"] = "没有 collector-stream 实例的心跳"
	}
	return view
}

func runIngestModeGet(ctx context.Context, out io.Writer, flags ingestModeFlags) error {
	if strings.TrimSpace(flags.SpaceID) == "" {
		return errors.New("--space-id is required")
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	rsp, err := getIngestMode(ctx, gateway.Invoke, flags.SpaceID, flags.DatasetID)
	if err != nil {
		return err
	}
	return printJSON(out, ingestModeView(rsp))
}

func runIngestModeSet(ctx context.Context, out io.Writer, flags ingestModeFlags) error {
	if strings.TrimSpace(flags.SpaceID) == "" {
		return errors.New("--space-id is required")
	}
	ingest := strings.ToLower(strings.TrimSpace(flags.Ingest))
	if ingest != "stream" && ingest != "scf" && ingest != "local" {
		return errors.New("--ingest 必须是 stream、scf 或 local")
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	if !flags.Yes {
		current, err := getIngestMode(ctx, gateway.Invoke, flags.SpaceID, flags.DatasetID)
		if err != nil {
			return err
		}
		view := ingestModeView(current)
		view["next"] = map[string]any{"ingest": ingest}
		if err := printJSON(out, view); err != nil {
			return err
		}
		return errors.New("确认后加 --yes 执行切换（建议在分钟第 20～40 秒执行）")
	}
	rsp := &collectorpb.SetIngestModeRsp{}
	request := &collectorpb.SetIngestModeReq{SpaceId: flags.SpaceID, DatasetId: flags.DatasetID, Ingest: ingest}
	if err := gateway.Invoke(ctx, "trpc.moox.collector.CollectMgr", "SetIngestMode", request, rsp); err != nil {
		return fmt.Errorf("set ingest mode: %w", err)
	}
	if err := collectorRetError("set ingest mode", rsp.GetRetInfo()); err != nil {
		return formatIngestModeSetError(err, rsp.GetStream())
	}
	// 等对账（每分钟一轮）生成交接计划，打印每个数据集按频率选用的生效周期 P。
	deadline := time.Now().Add(flags.Wait)
	latest := rsp
	for flags.Wait > 0 && time.Now().Before(deadline) {
		current, err := getIngestMode(ctx, gateway.Invoke, flags.SpaceID, flags.DatasetID)
		if err != nil {
			return err
		}
		pending := false
		for _, item := range current.GetModes() {
			if item.GetEnabled() && item.GetIngest() == ingest && len(item.GetEffectivePeriods()) == 0 {
				pending = true
			}
		}
		view := ingestModeView(current)
		if !pending {
			view["status"] = "交接计划已生成"
			return printJSON(out, view)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	view := ingestModeView(latest)
	view["status"] = "已保存；交接计划尚未出现（数据集的执行端可能没有变化，或对账还没跑到），用 ingest-mode get 查看"
	return printJSON(out, view)
}

func formatIngestModeSetError(err error, stream *collectorpb.StreamWorkerStatus) error {
	if err == nil || stream == nil {
		return err
	}
	heartbeat := "-"
	if stream.GetHeartbeatAt() > 0 {
		heartbeat = time.UnixMilli(stream.GetHeartbeatAt()).UTC().Format(time.RFC3339)
	}
	return fmt.Errorf("%w（collector-stream %s 最近心跳 %s）", err, stream.GetInstanceId(), heartbeat)
}
