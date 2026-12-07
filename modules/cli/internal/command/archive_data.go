package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	archiveDownloadHeaderTimeout = 90 * time.Second
	archiveRecentTimeout         = 15 * time.Second
	archiveSHA256Header          = "X-Moox-SHA256"
)

func newArchiveDataHTTPClient(gateway commandGateway, hostID string, headerTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			MaxIdleConnsPerHost:   1,
			ResponseHeaderTimeout: headerTimeout,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialArchiveDataPort(ctx, gateway, hostID)
			},
		},
	}
}

func resolveArchiveWorkerHost(file, hostFlag string) (string, error) {
	if host := strings.TrimSpace(hostFlag); host != "" {
		return host, nil
	}
	return archiveImportWorkerHost(file)
}

func parseArchiveDataError(statusCode int, raw []byte) error {
	var failure struct {
		Msg string `json:"msg"`
	}
	_ = json.Unmarshal(raw, &failure)
	message := strings.TrimSpace(failure.Msg)
	if message == "" {
		message = strings.TrimSpace(string(raw))
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	return fmt.Errorf("归档 worker 数据端口返回 HTTP %d：%s", statusCode, message)
}

func newArchivePartitionsDownloadCommand() *cobra.Command {
	var file, hostID, spaceID, datasetID, partition, outputPath string
	var yes bool
	cmd := &cobra.Command{
		Use:   "download",
		Short: "经归档 worker 数据端口流式下载分区文件并校验 SHA-256（本地已存在时默认预览，--yes 才覆盖）",
		Long: "直连或经 control 中转访问 archive-worker 的 11428 数据端口（GET /v1/partition），流式写入同目录临时文件并边写边计算 SHA-256；\n" +
			"响应头带 X-Moox-SHA256 时严格核对一致后才原子替换到 --output；若校验失败或传输中断则自动删除临时文件。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runArchivePartitionDownload(cmd, file, hostID, spaceID, datasetID, partition, outputPath, yes)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件；用于定位 archive-worker 主机并打开操作员网关")
	cmd.Flags().StringVar(&hostID, "host", "", "覆盖 archive-worker 所在主机 ID（默认从 moox.toml [deployments] 解析）")
	cmd.Flags().StringVar(&spaceID, "space-id", "", "空间 ID（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "数据集 ID（必填）")
	cmd.Flags().StringVar(&partition, "partition", "", "分区键，如 2026-10 或 2026-10-15（必填）")
	cmd.Flags().StringVar(&outputPath, "output", "", "本地保存文件路径（必填）")
	cmd.Flags().BoolVar(&yes, "yes", false, "本地文件已存在时确认覆盖")
	_ = cmd.MarkFlagRequired("space-id")
	_ = cmd.MarkFlagRequired("dataset-id")
	_ = cmd.MarkFlagRequired("partition")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func runArchivePartitionDownload(cmd *cobra.Command, file, hostFlag, spaceID, datasetID, partition, outputPath string, yes bool) error {
	spaceID = strings.TrimSpace(spaceID)
	datasetID = strings.TrimSpace(datasetID)
	partition = strings.TrimSpace(partition)
	outputPath = strings.TrimSpace(outputPath)
	if spaceID == "" || datasetID == "" || partition == "" || outputPath == "" {
		return errors.New("--space-id、--dataset-id、--partition 与 --output 均不能为空")
	}
	if info, err := os.Stat(outputPath); err == nil {
		if info.IsDir() {
			return fmt.Errorf("--output %s 是目录，请指定文件路径", outputPath)
		}
		if !yes {
			return writePreview(cmd, map[string]any{
				"action":       "archive_partition_download_overwrite",
				"space_id":     spaceID,
				"dataset_id":   datasetID,
				"partition":    partition,
				"output":       outputPath,
				"local_exists": true,
			})
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	hostID, err := resolveArchiveWorkerHost(file, hostFlag)
	if err != nil {
		return err
	}
	gateway, err := openCommandGateway(cmd.Context(), file, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()

	query := url.Values{}
	query.Set("space", spaceID)
	query.Set("dataset", datasetID)
	query.Set("partition", partition)
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, "http://archive-worker/v1/partition?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	client := newArchiveDataHTTPClient(gateway, hostID, archiveDownloadHeaderTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("访问归档 worker 数据端口下载分区失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return parseArchiveDataError(resp.StatusCode, raw)
	}

	dir := filepath.Dir(outputPath)
	tmpFile, err := os.CreateTemp(dir, ".moox-archive-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%w", err)
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), resp.Body)
	if err != nil {
		return fmt.Errorf("流式写入分区文件失败：%w", err)
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		return fmt.Errorf("分区文件下载不完整：期望 %d 字节，实际收到 %d 字节", resp.ContentLength, written)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	expectedSHA := strings.TrimSpace(resp.Header.Get(archiveSHA256Header))
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		return fmt.Errorf("分区文件 SHA-256 校验失败（响应头 %s，实际 %s），已丢弃临时文件", expectedSHA, actualSHA)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败：%w", err)
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		return fmt.Errorf("原子落盘 %s 失败：%w", outputPath, err)
	}
	committed = true
	return printJSON(cmd.OutOrStdout(), map[string]any{
		"path":       outputPath,
		"space_id":   spaceID,
		"dataset_id": datasetID,
		"partition":  partition,
		"bytes":      written,
		"sha256":     actualSHA,
		"verified":   expectedSHA != "",
	})
}

func newArchiveRecentCommand() *cobra.Command {
	var file, hostID, spaceID, datasetID, subject, before string
	var limit int
	cmd := &cobra.Command{
		Use:          "recent",
		Short:        "经归档 worker 数据端口查看暂存库中指定标的最近若干行",
		Long:         "直连或经 control 中转访问 archive-worker 的 11428 数据端口（GET /v1/recent），查看暂存库里指定标的最近入库的行（15 秒超时）。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runArchiveRecent(cmd, file, hostID, spaceID, datasetID, subject, before, limit)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件；用于定位 archive-worker 主机并打开操作员网关")
	cmd.Flags().StringVar(&hostID, "host", "", "覆盖 archive-worker 所在主机 ID（默认从 moox.toml [deployments] 解析）")
	cmd.Flags().StringVar(&spaceID, "space-id", "", "空间 ID（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "数据集 ID（必填）")
	cmd.Flags().StringVar(&subject, "subject", "", "标的 ID（必填）")
	cmd.Flags().StringVar(&before, "before", "", "只看这个时刻之前的行（RFC3339，可选）")
	cmd.Flags().IntVar(&limit, "limit", 0, "最多返回多少行（可选，留空用服务端默认）")
	_ = cmd.MarkFlagRequired("space-id")
	_ = cmd.MarkFlagRequired("dataset-id")
	_ = cmd.MarkFlagRequired("subject")
	return cmd
}

func runArchiveRecent(cmd *cobra.Command, file, hostFlag, spaceID, datasetID, subject, before string, limit int) error {
	spaceID = strings.TrimSpace(spaceID)
	datasetID = strings.TrimSpace(datasetID)
	subject = strings.TrimSpace(subject)
	before = strings.TrimSpace(before)
	if spaceID == "" || datasetID == "" || subject == "" {
		return errors.New("--space-id、--dataset-id 与 --subject 均不能为空")
	}
	if limit < 0 {
		return errors.New("--limit 不能为负数")
	}
	hostID, err := resolveArchiveWorkerHost(file, hostFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), archiveRecentTimeout)
	defer cancel()
	gateway, err := openCommandGateway(ctx, file, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()

	query := url.Values{}
	query.Set("space", spaceID)
	query.Set("dataset", datasetID)
	query.Set("subject", subject)
	if before != "" {
		query.Set("before", before)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://archive-worker/v1/recent?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	client := newArchiveDataHTTPClient(gateway, hostID, archiveRecentTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("访问归档 worker 数据端口查询最近行失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("读取归档 worker 响应失败：%w", err)
	}
	if resp.StatusCode/100 != 2 {
		return parseArchiveDataError(resp.StatusCode, raw)
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("解析归档 worker 返回的 JSON 失败：%w", err)
	}
	return printJSON(cmd.OutOrStdout(), payload)
}
