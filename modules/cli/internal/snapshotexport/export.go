package snapshotexport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/snapshot"
)

// Options 控制一次不可变多频率研究快照导出（支持普通目录或 --final-from 物理双目录切分）。
type Options struct {
	SpaceID       string
	MooXTag       string
	MooXCommitSHA string

	// 本地归档目录、显式数据集目录映射或已准备好的数据集源（远端下载模式使用 ExplicitSources）。
	ArchiveDir      string
	DatasetDirs     map[string]string
	DatasetIDs      []string
	ExplicitSources []DatasetSource

	// 只读元数据来源（三者可组合：MetadataDB 提供完整只读元数据库，TagHistoryPath 可提供/覆盖 JSONL 标签历史，
	// Metadata 可由调用方预先从远端 Storage RPC 拉取）。
	MetadataDB     string
	TagHistoryPath string
	Metadata       *MetadataBundle
	TaskBindings   []snapshot.TaskBinding
	Unrecoverable  []snapshot.UnrecoverableGap
	// 可选外部手数表（--lot-sizes-file JSON/CSV 或内存映射）：用于为纯本地归档或历史退市港股补充/覆写正整数每手股数。
	LotSizesFile string
	LotSizes     map[string]int64
	LotSizesAsOf string

	// 导出时间范围 [From, To)；为空时按实际导出行情自动推导。
	From *time.Time
	To   *time.Time

	// 普通模式：输出至 OutputDir（与 FinalFrom/ResearchDir/FinalDir 互斥）。
	OutputDir string

	// 物理终审切分模式：将 [From, FinalFrom) 写入 ResearchDir，[FinalFrom, To) 写入 FinalDir（0700 权限）。
	// final_id 始终仅由 (space_id, final_from) 确定性推导，不允许外部覆写。
	FinalFrom   *time.Time
	ResearchDir string
	FinalDir    string
	// FinalEncrypt 为真时对终审目录启用纯 Go scrypt + AES-256-GCM 流式加密
	// （导出阶段的外排临时分片、远端临时下载分区与终审输出均零明文落盘；本地 --archive-dir/--dataset-dir 源归档保持原有磁盘形态）。
	// CLI 仅允许通过交互式终端输入口令；严禁经命令行参数或环境变量传入。
	FinalEncrypt    bool
	FinalPassphrase []byte

	// MaxChunkRows 控制流式外排的内存分片行数上限（0 取默认值 200,000）。
	MaxChunkRows int
	// MaxMergeFanIn 控制多趟归并的单趟最大打开分片数（0 取默认值 64）。
	MaxMergeFanIn int
	// Warn 接收非阻断提示信息（如 research-dir 与 final-dir 位于同一父目录）。
	Warn func(msg string)
}

// SnapshotSummary 是单个导出快照目录的结果摘要。
type SnapshotSummary struct {
	Dir              string                           `json:"dir"`
	ManifestPath     string                           `json:"manifest_path"`
	SpaceID          string                           `json:"space_id"`
	From             string                           `json:"from"`
	To               string                           `json:"to"`
	Final            bool                             `json:"final"`
	Encrypted        bool                             `json:"encrypted,omitempty"`
	EnvelopeID       string                           `json:"envelope_id,omitempty"`
	FinalID          string                           `json:"final_id,omitempty"`
	FinalFrom        string                           `json:"final_from,omitempty"`
	ContentSHA256    string                           `json:"content_sha256,omitempty"`
	CiphertextSHA256 string                           `json:"ciphertext_sha256,omitempty"`
	Datasets         int                              `json:"datasets"`
	FilesVerified    int                              `json:"files_verified"`
	TotalRows        int64                            `json:"total_rows"`
	TotalBytes       int64                            `json:"total_bytes"`
	TagPITStatus     map[string]snapshot.TagPITStatus `json:"tag_pit_status"`
}

// Result 是 Export 的顶层输出结构。
type Result struct {
	Mode     string           `json:"mode"` // "single" 或 "final_split"
	Output   *SnapshotSummary `json:"output,omitempty"`
	Research *SnapshotSummary `json:"research,omitempty"`
	Final    *SnapshotSummary `json:"final,omitempty"`
}

// ValidateOptions 在执行任何本地扫描或远端分区下载前完成参数与目标目录预检。
func ValidateOptions(opts Options) error {
	if strings.TrimSpace(opts.SpaceID) == "" {
		return errors.New("--space-id 必填")
	}
	if opts.From != nil && opts.From.Nanosecond() != 0 {
		return fmt.Errorf("--from 不支持亚秒精度（%s），请使用整秒 RFC3339 或日期", opts.From.UTC().Format(time.RFC3339Nano))
	}
	if opts.To != nil && opts.To.Nanosecond() != 0 {
		return fmt.Errorf("--to 不支持亚秒精度（%s），请使用整秒 RFC3339 或日期", opts.To.UTC().Format(time.RFC3339Nano))
	}
	if opts.FinalFrom != nil && opts.FinalFrom.Nanosecond() != 0 {
		return fmt.Errorf("--final-from 不支持亚秒精度（%s），请使用整秒 RFC3339 或日期", opts.FinalFrom.UTC().Format(time.RFC3339Nano))
	}
	if opts.From != nil && opts.To != nil && !opts.To.After(*opts.From) {
		return errors.New("--to 必须晚于 --from")
	}
	for subj, lot := range opts.LotSizes {
		if strings.TrimSpace(subj) == "" || lot <= 0 {
			return fmt.Errorf("外部手数表包含非法条目 %q=%d（subject_id 不能为空且 lot_size 须为正整数）", subj, lot)
		}
	}
	if _, err := normalizeLotSizeAsOfDate(opts.LotSizesAsOf); err != nil {
		return err
	}
	if strings.TrimSpace(opts.LotSizesFile) != "" {
		if _, _, err := LoadLotSizesFile(opts.LotSizesFile); err != nil {
			return err
		}
	}
	finalSplit := isFinalSplit(opts)
	if finalSplit {
		if opts.FinalFrom == nil || strings.TrimSpace(opts.ResearchDir) == "" || strings.TrimSpace(opts.FinalDir) == "" {
			return errors.New("终审切分模式必须同时指定 --final-from、--research-dir 与 --final-dir")
		}
		if strings.TrimSpace(opts.OutputDir) != "" {
			return errors.New("--output 与 --final-from/--research-dir/--final-dir 互斥")
		}
		if opts.From != nil && !opts.FinalFrom.After(*opts.From) {
			return errors.New("--final-from 必须晚于 --from")
		}
		if opts.To != nil && !opts.To.After(*opts.FinalFrom) {
			return errors.New("--final-from 必须早于 --to")
		}
		if err := validateFinalSplitDirs(opts.ResearchDir, opts.FinalDir, nil); err != nil {
			return err
		}
		if err := ensureTargetDirReady(opts.ResearchDir); err != nil {
			return err
		}
		if err := ensureTargetDirReady(opts.FinalDir); err != nil {
			return err
		}
		if opts.FinalEncrypt && len(opts.FinalPassphrase) == 0 {
			return errors.New("启用 --final-encrypt 时终审口令不能为空")
		}
	} else {
		if opts.FinalEncrypt {
			return errors.New("--final-encrypt 仅支持配合 --final-from/--research-dir/--final-dir 终审切分模式使用")
		}
		if strings.TrimSpace(opts.OutputDir) == "" {
			return errors.New("必须指定 --output（或同时指定 --final-from、--research-dir 与 --final-dir）")
		}
		if err := ensureTargetDirReady(opts.OutputDir); err != nil {
			return err
		}
	}
	return nil
}

func isFinalSplit(opts Options) bool {
	return opts.FinalFrom != nil || strings.TrimSpace(opts.ResearchDir) != "" || strings.TrimSpace(opts.FinalDir) != ""
}

// Export 执行不可变多频率研究快照导出并自动完成 SHA-256 自检，全部通过后原子落盘。
func Export(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateOptions(opts); err != nil {
		return Result{}, err
	}
	spaceID := strings.TrimSpace(opts.SpaceID)
	finalSplit := isFinalSplit(opts)
	if finalSplit {
		// 发出同父目录非阻断告警（ValidateOptions 中不重复触发告警）。
		_ = validateFinalSplitDirs(opts.ResearchDir, opts.FinalDir, opts.Warn)
	}

	meta, err := resolveMetadataBundle(ctx, spaceID, opts)
	if err != nil {
		return Result{}, err
	}
	extLots, extLotsAsOf, err := resolveExternalLotSizes(opts)
	if err != nil {
		return Result{}, err
	}

	sources := append([]DatasetSource(nil), opts.ExplicitSources...)
	if len(sources) == 0 {
		sources, err = DiscoverLocalDatasetSources(spaceID, opts.ArchiveDir, opts.DatasetDirs, opts.DatasetIDs, meta, opts.From, opts.To)
		if err != nil {
			return Result{}, err
		}
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].DatasetID != sources[j].DatasetID {
			return sources[i].DatasetID < sources[j].DatasetID
		}
		return sources[i].Bar < sources[j].Bar
	})
	for i := 1; i < len(sources); i++ {
		if sources[i].DatasetID == sources[i-1].DatasetID && sources[i].Bar == sources[i-1].Bar {
			return Result{}, fmt.Errorf("存在重复导出数据集 (%s, %s)", sources[i].DatasetID, sources[i].Bar)
		}
	}

	// 终审切分前先检查 --final-from 对全部数据集周期边界的对齐性，杜绝跨终审边界 K 线泄漏未来 OHLCV。
	if finalSplit {
		finalUTC := opts.FinalFrom.UTC()
		for _, src := range sources {
			parsedBar, err := frequency.ParseBar(src.Bar)
			if err != nil {
				return Result{}, fmt.Errorf("数据集 %s 频率 %q 无效：%w", src.DatasetID, src.Bar, err)
			}
			if src.Alignment == "session" {
				switch parsedBar.Base {
				case frequency.Day1, frequency.Week1, frequency.Month1:
					if !parsedBar.Aligned(finalUTC) {
						return Result{}, fmt.Errorf("数据集 %s(%s, alignment=session) 的周期边界与 --final-from(%s) 不对齐，拒绝切分防跨边界 K 线泄漏未来行情",
							src.DatasetID, src.Bar, finalUTC.Format(time.RFC3339))
					}
				}
			} else if !parsedBar.Aligned(finalUTC) {
				return Result{}, fmt.Errorf("数据集 %s(%s) 的周期边界与 --final-from(%s) 不对齐，拒绝切分防跨边界 K 线泄漏未来行情",
					src.DatasetID, src.Bar, finalUTC.Format(time.RFC3339))
			}
		}
	}

	var fromMSPtr, toMSPtr, finalFromMSPtr *int64
	if opts.From != nil {
		v := opts.From.UTC().UnixMilli()
		fromMSPtr = &v
	}
	if opts.To != nil {
		v := opts.To.UTC().UnixMilli()
		toMSPtr = &v
	}
	if opts.FinalFrom != nil {
		v := opts.FinalFrom.UTC().UnixMilli()
		finalFromMSPtr = &v
	}

	mooxTag := strings.TrimSpace(opts.MooXTag)
	if mooxTag == "" {
		mooxTag = "dev"
	}
	mooxCommit := strings.TrimSpace(opts.MooXCommitSHA)
	if mooxCommit == "" {
		mooxCommit = "dev"
	}

	primaryTarget := opts.OutputDir
	if finalSplit {
		primaryTarget = opts.ResearchDir
	}
	primaryStage, err := createStageDir(primaryTarget, 0o755)
	if err != nil {
		return Result{}, err
	}
	primaryCommitted := false
	defer func() {
		if !primaryCommitted {
			_ = os.RemoveAll(primaryStage)
		}
	}()

	var finalStage string
	var finalEnc *finalEncryptSink
	finalCommitted := false
	if finalSplit {
		finalStage, err = createStageDir(opts.FinalDir, 0o700)
		if err != nil {
			return Result{}, err
		}
		defer func() {
			if !finalCommitted {
				_ = os.RemoveAll(finalStage)
			}
		}()
		if opts.FinalEncrypt {
			finalRFC := opts.FinalFrom.UTC().Format(time.RFC3339)
			finalID := snapshot.ComputeFinalID(spaceID, finalRFC)
			finalEnc, err = newFinalEncryptSink(finalStage, finalID, opts.FinalPassphrase)
			if err != nil {
				return Result{}, err
			}
			defer finalEnc.close()
		}
	}

	primaryDatasets := make([]snapshot.DatasetManifest, 0, len(sources))
	primaryFiles := make([]snapshot.FileDigest, 0, len(sources)+3)
	primaryGaps := make([]snapshot.DatasetGapSummary, 0, len(sources))
	primaryBarFirst := make(map[snapshot.MarketSubject]int64)

	var finalDatasets []snapshot.DatasetManifest
	var finalFiles []snapshot.FileDigest
	var finalGaps []snapshot.DatasetGapSummary
	fullBarFirst := make(map[snapshot.MarketSubject]int64)

	var minBarMS, maxBarEndMS int64
	hasAnyBar := false
	updateRange := func(ds snapshot.DatasetManifest) error {
		if ds.Rows == 0 || ds.FirstBarStart == "" || ds.LastBarStart == "" {
			return nil
		}
		firstT, err := time.Parse(time.RFC3339, ds.FirstBarStart)
		if err != nil {
			return err
		}
		lastT, err := time.Parse(time.RFC3339, ds.LastBarStart)
		if err != nil {
			return err
		}
		parsedBar, err := frequency.ParseBar(ds.Bar)
		if err != nil {
			return err
		}
		endMS := barEndMillis(parsedBar, ds.Alignment, lastT.UTC().UnixMilli())
		startMS := firstT.UTC().UnixMilli()
		if !hasAnyBar {
			hasAnyBar = true
			minBarMS = startMS
			maxBarEndMS = endMS
			return nil
		}
		if startMS < minBarMS {
			minBarMS = startMS
		}
		if endMS > maxBarEndMS {
			maxBarEndMS = endMS
		}
		return nil
	}

	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		fileName, err := snapshot.BarsFileName(src.DatasetID, src.Bar)
		if err != nil {
			return Result{}, err
		}
		primaryPath := filepath.Join(primaryStage, fileName)
		var finalPath string
		if finalSplit {
			finalPath = filepath.Join(finalStage, fileName)
		}
		out, err := streamDatasetToParquet(
			ctx,
			src,
			primaryPath, 0o644,
			finalFromMSPtr, finalPath, 0o600,
			finalEnc, fileName,
			fromMSPtr, toMSPtr,
			opts.MaxChunkRows,
			opts.MaxMergeFanIn,
		)
		if err != nil {
			return Result{}, err
		}
		primaryDatasets = append(primaryDatasets, out.Primary.Dataset)
		primaryFiles = append(primaryFiles, out.Primary.Digest)
		primaryGaps = append(primaryGaps, out.Primary.Gap)
		if err := updateRange(out.Primary.Dataset); err != nil {
			return Result{}, err
		}
		for subj, ms := range out.Primary.FirstBySubject {
			key := snapshot.MarketSubject{Market: src.MarketType, SubjectID: subj}
			if prev, ok := primaryBarFirst[key]; !ok || ms < prev {
				primaryBarFirst[key] = ms
			}
		}
		for subj, ms := range out.FullFirstBySubject {
			key := snapshot.MarketSubject{Market: src.MarketType, SubjectID: subj}
			if prev, ok := fullBarFirst[key]; !ok || ms < prev {
				fullBarFirst[key] = ms
			}
		}
		if out.Final != nil {
			finalDatasets = append(finalDatasets, out.Final.Dataset)
			finalFiles = append(finalFiles, out.Final.Digest)
			finalGaps = append(finalGaps, out.Final.Gap)
			if err := updateRange(out.Final.Dataset); err != nil {
				return Result{}, err
			}
		}
	}

	if !hasAnyBar && (opts.From == nil || opts.To == nil) {
		return Result{}, errors.New("所选数据集在指定范围内没有任何行情行，且未同时指定 --from 与 --to")
	}

	effectiveFromMS := minBarMS
	if fromMSPtr != nil {
		effectiveFromMS = *fromMSPtr
	}
	effectiveToMS := maxBarEndMS
	if toMSPtr != nil {
		effectiveToMS = *toMSPtr
	}
	if effectiveToMS <= effectiveFromMS {
		return Result{}, fmt.Errorf("快照终点 %s 必须晚于起点 %s",
			time.UnixMilli(effectiveToMS).UTC().Format(time.RFC3339),
			time.UnixMilli(effectiveFromMS).UTC().Format(time.RFC3339))
	}
	if finalSplit {
		if *finalFromMSPtr <= effectiveFromMS || *finalFromMSPtr >= effectiveToMS {
			return Result{}, fmt.Errorf("--final-from(%s) 必须严格落在快照范围 (%s, %s) 之内",
				time.UnixMilli(*finalFromMSPtr).UTC().Format(time.RFC3339),
				time.UnixMilli(effectiveFromMS).UTC().Format(time.RFC3339),
				time.UnixMilli(effectiveToMS).UTC().Format(time.RFC3339))
		}
	}

	allTagMarkets := buildAllTagMarkets(meta, sources)

	// 过滤掉 >= effectiveToMS 的 PIT 事件（保证快照严格截止 effectiveToMS）。
	fullTagsPIT := make([]snapshot.TagPITRow, 0, len(meta.TagHistory))
	for _, ev := range meta.TagHistory {
		if ev.EffectiveAt < effectiveToMS {
			fullTagsPIT = append(fullTagsPIT, ev)
		}
	}

	if !finalSplit {
		knownTags := collectKnownTagIDs(meta, sources, fullTagsPIT, effectiveToMS, opts.To != nil)
		authTagMarkets := buildAuthoritativeTradableTagMarkets(meta, sources, allTagMarkets, knownTags, opts.To != nil)
		memberDelistedAt := collectMemberDelistedFallback(meta, authTagMarkets, effectiveToMS)
		tradRows := snapshot.BuildTradableIntervals(authTagMarkets, fullTagsPIT, fullBarFirst)
		tradRows = snapshot.ApplyMemberDelistedFallback(tradRows, memberDelistedAt, fullTagsPIT, authTagMarkets, effectiveToMS)
		tradRows = clipTradableEnd(tradRows, effectiveToMS)
		uniRows := buildUniverseRows(meta, extLots, fullTagsPIT, fullBarFirst, allTagMarkets, authTagMarkets, tradRows, effectiveToMS, false)
		lotSource, lotAsOf := summarizeUniverseLotSizes(uniRows, meta, extLots, extLotsAsOf)
		tagStatus := snapshot.EvaluateTagPITStatus(knownTags, fullTagsPIT, effectiveFromMS, meta.HasHistorySource)
		unrec := clipUnrecoverable(opts.Unrecoverable, effectiveFromMS, effectiveToMS)

		summary, err := finalizeSnapshotDir(finalizeInput{
			stageDir:      primaryStage,
			targetDir:     opts.OutputDir,
			dirPerm:       0o755,
			filePerm:      0o644,
			spaceID:       spaceID,
			mooxTag:       mooxTag,
			mooxCommit:    mooxCommit,
			fromMS:        effectiveFromMS,
			toMS:          effectiveToMS,
			isFinal:       false,
			lotSizeSource: lotSource,
			lotSizeAsOf:   lotAsOf,
			datasets:      primaryDatasets,
			barFiles:      primaryFiles,
			gaps:          primaryGaps,
			unrecoverable: unrec,
			taskBindings:  opts.TaskBindings,
			tagStatus:     tagStatus,
			universe:      uniRows,
			tradable:      tradRows,
			tagsPIT:       fullTagsPIT,
		})
		if err != nil {
			return Result{}, err
		}
		primaryCommitted = true
		return Result{Mode: "single", Output: &summary}, nil
	}

	finalMS := *finalFromMSPtr
	finalRFC3339 := time.UnixMilli(finalMS).UTC().Format(time.RFC3339)

	// 1. 研究段：严格按 finalFromMS 截断，零终审段信息泄漏（包含仅基于终审前可见标签计算权威标签集，防终审后新建 auto 标签反向改变研究段）。
	researchTagsPIT := snapshot.ClipTagsPITForResearch(fullTagsPIT, finalMS)
	researchTagIDs := collectKnownTagIDs(meta, sources, researchTagsPIT, finalMS, true)
	researchAuthTagMarkets := buildAuthoritativeTradableTagMarkets(meta, sources, allTagMarkets, researchTagIDs, true)
	researchMemberDelisted := collectMemberDelistedFallback(meta, researchAuthTagMarkets, finalMS)
	researchTrad := snapshot.BuildTradableIntervals(researchAuthTagMarkets, researchTagsPIT, primaryBarFirst)
	researchTrad = snapshot.ApplyMemberDelistedFallback(researchTrad, researchMemberDelisted, researchTagsPIT, researchAuthTagMarkets, finalMS)
	researchTrad = snapshot.ClipTradableForResearch(researchTrad, finalMS)
	researchUni := buildUniverseRows(meta, extLots, researchTagsPIT, primaryBarFirst, allTagMarkets, researchAuthTagMarkets, researchTrad, finalMS, true)
	researchUni = snapshot.ClipUniverseForResearch(researchUni, finalMS, primaryBarFirst, researchTagsPIT, allTagMarkets)
	researchLotSource, researchLotAsOf := summarizeUniverseLotSizes(researchUni, meta, extLots, extLotsAsOf)
	researchTagStatus := snapshot.EvaluateTagPITStatus(researchTagIDs, researchTagsPIT, effectiveFromMS, meta.HasHistorySource)
	researchUnrec := clipUnrecoverable(opts.Unrecoverable, effectiveFromMS, finalMS)

	// 2. 终审段：[finalFrom, to) 行情 + 完整截至 toMS 的 universe/tradable/tags_pit（供 snapshot decrypt / MooLab 终审无缝暖机还原）。
	finalTagIDs := collectKnownTagIDs(meta, sources, fullTagsPIT, effectiveToMS, opts.To != nil)
	finalAuthTagMarkets := buildAuthoritativeTradableTagMarkets(meta, sources, allTagMarkets, finalTagIDs, opts.To != nil)
	finalMemberDelisted := collectMemberDelistedFallback(meta, finalAuthTagMarkets, effectiveToMS)
	finalTrad := snapshot.BuildTradableIntervals(finalAuthTagMarkets, fullTagsPIT, fullBarFirst)
	finalTrad = snapshot.ApplyMemberDelistedFallback(finalTrad, finalMemberDelisted, fullTagsPIT, finalAuthTagMarkets, effectiveToMS)
	finalTrad = clipTradableEnd(finalTrad, effectiveToMS)
	finalUni := buildUniverseRows(meta, extLots, fullTagsPIT, fullBarFirst, allTagMarkets, finalAuthTagMarkets, finalTrad, effectiveToMS, false)
	finalLotSource, finalLotAsOf := summarizeUniverseLotSizes(finalUni, meta, extLots, extLotsAsOf)
	finalTagStatus := snapshot.EvaluateTagPITStatus(finalTagIDs, fullTagsPIT, finalMS, meta.HasHistorySource)
	finalUnrec := clipUnrecoverable(opts.Unrecoverable, finalMS, effectiveToMS)

	researchSummary, err := finalizeSnapshotStage(finalizeInput{
		stageDir:      primaryStage,
		targetDir:     opts.ResearchDir,
		dirPerm:       0o755,
		filePerm:      0o644,
		spaceID:       spaceID,
		mooxTag:       mooxTag,
		mooxCommit:    mooxCommit,
		fromMS:        effectiveFromMS,
		toMS:          finalMS,
		isFinal:       false,
		finalFrom:     finalRFC3339,
		lotSizeSource: researchLotSource,
		lotSizeAsOf:   researchLotAsOf,
		datasets:      primaryDatasets,
		barFiles:      primaryFiles,
		gaps:          primaryGaps,
		unrecoverable: researchUnrec,
		taskBindings:  opts.TaskBindings,
		tagStatus:     researchTagStatus,
		universe:      researchUni,
		tradable:      researchTrad,
		tagsPIT:       researchTagsPIT,
	})
	if err != nil {
		return Result{}, err
	}

	finalSummary, err := finalizeSnapshotStage(finalizeInput{
		stageDir:        finalStage,
		targetDir:       opts.FinalDir,
		dirPerm:         0o700,
		filePerm:        0o600,
		spaceID:         spaceID,
		mooxTag:         mooxTag,
		mooxCommit:      mooxCommit,
		fromMS:          finalMS,
		toMS:            effectiveToMS,
		isFinal:         true,
		finalFrom:       finalRFC3339,
		lotSizeSource:   finalLotSource,
		lotSizeAsOf:     finalLotAsOf,
		finalEnc:        finalEnc,
		finalPassphrase: opts.FinalPassphrase,
		datasets:        finalDatasets,
		barFiles:        finalFiles,
		gaps:            finalGaps,
		unrecoverable:   finalUnrec,
		taskBindings:    opts.TaskBindings,
		tagStatus:       finalTagStatus,
		universe:        finalUni,
		tradable:        finalTrad,
		tagsPIT:         fullTagsPIT,
	})
	if err != nil {
		return Result{}, err
	}

	// 双目录提交：若终审目录提交失败，立即回滚刚刚提交的研究目录，避免留下半成品阻断重跑。
	researchPreExistedEmpty := dirExistsEmpty(opts.ResearchDir)
	if err := commitStageDir(primaryStage, opts.ResearchDir, 0o755); err != nil {
		return Result{}, err
	}
	primaryCommitted = true
	if err := commitStageDir(finalStage, opts.FinalDir, 0o700); err != nil {
		rollbackErr := os.RemoveAll(opts.ResearchDir)
		if rollbackErr == nil && researchPreExistedEmpty {
			_ = os.MkdirAll(opts.ResearchDir, 0o755)
		}
		if rollbackErr != nil {
			return Result{}, fmt.Errorf("提交终审目录失败（%w），且回滚研究目录 %s 失败（%v）", err, opts.ResearchDir, rollbackErr)
		}
		return Result{}, fmt.Errorf("提交终审目录失败（已回滚研究目录 %s）：%w", opts.ResearchDir, err)
	}
	finalCommitted = true

	return Result{
		Mode:     "final_split",
		Research: &researchSummary,
		Final:    &finalSummary,
	}, nil
}

type finalizeInput struct {
	stageDir        string
	targetDir       string
	dirPerm         os.FileMode
	filePerm        os.FileMode
	spaceID         string
	mooxTag         string
	mooxCommit      string
	fromMS          int64
	toMS            int64
	isFinal         bool
	finalFrom       string
	lotSizeSource   string
	lotSizeAsOf     string
	finalEnc        *finalEncryptSink
	finalPassphrase []byte
	datasets        []snapshot.DatasetManifest
	barFiles        []snapshot.FileDigest
	gaps            []snapshot.DatasetGapSummary
	unrecoverable   []snapshot.UnrecoverableGap
	taskBindings    []snapshot.TaskBinding
	tagStatus       map[string]snapshot.TagPITStatus
	universe        []snapshot.UniverseRow
	tradable        []snapshot.TradableRow
	tagsPIT         []snapshot.TagPITRow
}

func finalizeSnapshotDir(in finalizeInput) (SnapshotSummary, error) {
	summary, err := finalizeSnapshotStage(in)
	if err != nil {
		return SnapshotSummary{}, err
	}
	if err := commitStageDir(in.stageDir, in.targetDir, in.dirPerm); err != nil {
		return SnapshotSummary{}, err
	}
	return summary, nil
}

func finalizeSnapshotStage(in finalizeInput) (SnapshotSummary, error) {
	if in.finalEnc != nil {
		return finalizeEncryptedFinalStage(in)
	}
	uniDigest, err := snapshot.WriteUniverse(filepath.Join(in.stageDir, snapshot.UniverseFileName), in.universe, in.filePerm)
	if err != nil {
		return SnapshotSummary{}, err
	}
	tradDigest, err := snapshot.WriteTradable(filepath.Join(in.stageDir, snapshot.TradableFileName), in.tradable, in.filePerm)
	if err != nil {
		return SnapshotSummary{}, err
	}
	pitDigest, err := snapshot.WriteTagsPIT(filepath.Join(in.stageDir, snapshot.TagsPITFileName), in.tagsPIT, in.filePerm)
	if err != nil {
		return SnapshotSummary{}, err
	}

	files := make([]snapshot.FileDigest, 0, len(in.barFiles)+3)
	files = append(files, in.barFiles...)
	files = append(files, uniDigest, tradDigest, pitDigest)

	finalID := ""
	if in.isFinal {
		finalID = snapshot.ComputeFinalID(in.spaceID, in.finalFrom)
	}
	contentSHA := snapshot.ComputeContentSHA256(files)

	m := snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		MooXTag:       in.mooxTag,
		MooXCommitSHA: in.mooxCommit,
		SpaceID:       in.spaceID,
		Final:         in.isFinal,
		FinalID:       finalID,
		FinalFrom:     in.finalFrom,
		ContentSHA256: contentSHA,
		LotSizeSource: in.lotSizeSource,
		LotSizeAsOf:   in.lotSizeAsOf,
		From:          time.UnixMilli(in.fromMS).UTC().Format(time.RFC3339),
		To:            time.UnixMilli(in.toMS).UTC().Format(time.RFC3339),
		Datasets:      in.datasets,
		TaskBindings:  in.taskBindings,
		TagPITStatus:  in.tagStatus,
		GapsSummary: snapshot.GapsSummary{
			Datasets:      in.gaps,
			Unrecoverable: in.unrecoverable,
		},
		Files: files,
	}
	if err := snapshot.WriteManifest(filepath.Join(in.stageDir, snapshot.ManifestFileName), m, in.filePerm); err != nil {
		return SnapshotSummary{}, err
	}
	if err := os.Chmod(in.stageDir, in.dirPerm); err != nil {
		return SnapshotSummary{}, fmt.Errorf("设置快照目录权限失败：%w", err)
	}
	verified, err := snapshot.VerifyDir(in.stageDir)
	if err != nil {
		return SnapshotSummary{}, fmt.Errorf("快照落盘前自检失败：%w", err)
	}
	return SnapshotSummary{
		Dir:           in.targetDir,
		ManifestPath:  filepath.Join(in.targetDir, snapshot.ManifestFileName),
		SpaceID:       in.spaceID,
		From:          m.From,
		To:            m.To,
		Final:         m.Final,
		FinalID:       m.FinalID,
		FinalFrom:     m.FinalFrom,
		ContentSHA256: m.ContentSHA256,
		Datasets:      len(m.Datasets),
		FilesVerified: verified.FilesVerified,
		TotalRows:     verified.TotalRows,
		TotalBytes:    verified.TotalBytes,
		TagPITStatus:  m.TagPITStatus,
	}, nil
}

func finalizeEncryptedFinalStage(in finalizeInput) (SnapshotSummary, error) {
	writeEncryptedParquet := func(logicalName string, fn func(w *snapshot.EncryptedBlobWriter) (snapshot.FileDigest, error)) (snapshot.FileDigest, error) {
		_, bw, err := in.finalEnc.openBlob(logicalName)
		if err != nil {
			return snapshot.FileDigest{}, err
		}
		digest, err := fn(bw)
		if err != nil {
			bw.Abort()
			return snapshot.FileDigest{}, err
		}
		sum, err := bw.Close()
		if err != nil {
			return snapshot.FileDigest{}, err
		}
		in.finalEnc.recordBlob(logicalName, sum)
		return digest, nil
	}

	uniDigest, err := writeEncryptedParquet(snapshot.UniverseFileName, func(w *snapshot.EncryptedBlobWriter) (snapshot.FileDigest, error) {
		return snapshot.WriteUniverseTo(w, in.universe)
	})
	if err != nil {
		return SnapshotSummary{}, err
	}
	tradDigest, err := writeEncryptedParquet(snapshot.TradableFileName, func(w *snapshot.EncryptedBlobWriter) (snapshot.FileDigest, error) {
		return snapshot.WriteTradableTo(w, in.tradable)
	})
	if err != nil {
		return SnapshotSummary{}, err
	}
	pitDigest, err := writeEncryptedParquet(snapshot.TagsPITFileName, func(w *snapshot.EncryptedBlobWriter) (snapshot.FileDigest, error) {
		return snapshot.WriteTagsPITTo(w, in.tagsPIT)
	})
	if err != nil {
		return SnapshotSummary{}, err
	}

	files := make([]snapshot.FileDigest, 0, len(in.barFiles)+3)
	files = append(files, in.barFiles...)
	files = append(files, uniDigest, tradDigest, pitDigest)

	finalID := snapshot.ComputeFinalID(in.spaceID, in.finalFrom)
	contentSHA := snapshot.ComputeContentSHA256(files)
	m := snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		MooXTag:       in.mooxTag,
		MooXCommitSHA: in.mooxCommit,
		SpaceID:       in.spaceID,
		Final:         true,
		FinalID:       finalID,
		FinalFrom:     in.finalFrom,
		ContentSHA256: contentSHA,
		LotSizeSource: in.lotSizeSource,
		LotSizeAsOf:   in.lotSizeAsOf,
		From:          time.UnixMilli(in.fromMS).UTC().Format(time.RFC3339),
		To:            time.UnixMilli(in.toMS).UTC().Format(time.RFC3339),
		Datasets:      in.datasets,
		TaskBindings:  in.taskBindings,
		TagPITStatus:  in.tagStatus,
		GapsSummary: snapshot.GapsSummary{
			Datasets:      in.gaps,
			Unrecoverable: in.unrecoverable,
		},
		Files: files,
	}
	mRaw, err := snapshot.MarshalManifest(m)
	if err != nil {
		return SnapshotSummary{}, err
	}
	defer snapshot.ZeroBytes(mRaw)
	if err := in.finalEnc.writeBytes(snapshot.ManifestFileName, mRaw); err != nil {
		return SnapshotSummary{}, err
	}
	env, err := in.finalEnc.finalizeEnvelope()
	if err != nil {
		return SnapshotSummary{}, err
	}
	if err := os.Chmod(in.stageDir, in.dirPerm); err != nil {
		return SnapshotSummary{}, fmt.Errorf("设置加密终审目录权限失败：%w", err)
	}
	// 纯内存验证密文完整性与全部文件明文 SHA-256，绝不在磁盘留下任何明文临时文件。
	verified, err := snapshot.VerifyEncryptedFinalDir(in.stageDir, in.finalPassphrase)
	if err != nil {
		return SnapshotSummary{}, fmt.Errorf("加密终审落盘前自检失败：%w", err)
	}
	return SnapshotSummary{
		Dir:              in.targetDir,
		ManifestPath:     filepath.Join(in.targetDir, snapshot.FinalEnvelopeFileName),
		SpaceID:          in.spaceID,
		From:             m.From,
		To:               m.To,
		Final:            true,
		Encrypted:        true,
		EnvelopeID:       env.EnvelopeID,
		FinalID:          m.FinalID,
		FinalFrom:        m.FinalFrom,
		ContentSHA256:    m.ContentSHA256,
		CiphertextSHA256: env.CiphertextSHA256,
		Datasets:         len(m.Datasets),
		FilesVerified:    verified.FilesVerified,
		TotalRows:        verified.TotalRows,
		TotalBytes:       verified.TotalBytes,
		TagPITStatus:     m.TagPITStatus,
	}, nil
}

func resolveMetadataBundle(ctx context.Context, spaceID string, opts Options) (*MetadataBundle, error) {
	var bundle *MetadataBundle
	switch {
	case opts.Metadata != nil:
		bundle = opts.Metadata
	case strings.TrimSpace(opts.MetadataDB) != "":
		var err error
		bundle, err = LoadMetadataFromSQLite(ctx, opts.MetadataDB, spaceID)
		if err != nil {
			return nil, err
		}
	default:
		bundle = NewEmptyMetadataBundle(spaceID)
	}
	if strings.TrimSpace(opts.TagHistoryPath) != "" {
		rows, err := LoadTagHistoryJSONL(opts.TagHistoryPath, spaceID)
		if err != nil {
			return nil, err
		}
		bundle.TagHistory = rows
		bundle.HasHistorySource = true
	}
	return bundle, nil
}

func resolveExternalLotSizes(opts Options) (map[string]int64, string, error) {
	if len(opts.LotSizes) == 0 && strings.TrimSpace(opts.LotSizesFile) == "" {
		return nil, "", nil
	}
	merged := make(map[string]int64, len(opts.LotSizes))
	asOf, err := normalizeLotSizeAsOfDate(opts.LotSizesAsOf)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(opts.LotSizesFile) != "" {
		fromFile, fileAsOf, err := LoadLotSizesFile(opts.LotSizesFile)
		if err != nil {
			return nil, "", err
		}
		for k, v := range fromFile {
			merged[strings.ToUpper(strings.TrimSpace(k))] = v
		}
		if asOf == "" {
			asOf = fileAsOf
		}
	}
	for k, v := range opts.LotSizes {
		merged[strings.ToUpper(strings.TrimSpace(k))] = v
	}
	return merged, asOf, nil
}

func summarizeUniverseLotSizes(
	rows []snapshot.UniverseRow,
	meta *MetadataBundle,
	extLots map[string]int64,
	extAsOf string,
) (source, asOf string) {
	var usedMeta, usedExternal bool
	for _, r := range rows {
		if r.LotSize == nil || *r.LotSize <= 0 {
			continue
		}
		normID := strings.ToUpper(strings.TrimSpace(r.SubjectID))
		if len(extLots) > 0 && extLots[normID] > 0 {
			usedExternal = true
			if extAsOf != "" && extAsOf > asOf {
				asOf = extAsOf
			}
			continue
		}
		usedMeta = true
		if meta != nil {
			if sub, ok := meta.Subjects[r.SubjectID]; ok && sub.LotSizeAsOf != "" && sub.LotSizeAsOf > asOf {
				asOf = sub.LotSizeAsOf
			}
		}
	}
	switch {
	case usedMeta && usedExternal:
		source = "storage_metadata+external_file"
	case usedMeta:
		source = "storage_metadata"
	case usedExternal:
		source = "external_file"
	default:
		return "", ""
	}
	return source, asOf
}

// buildAllTagMarkets 仅为具备明确 market_type 属性或已绑定导出数据集的标签建立市场映射；
// 缺少 market_type 的手工观察标签不会凭空制造虚构市场（例如与 swap 并存的 "crypto" 行）。
func buildAllTagMarkets(meta *MetadataBundle, sources []DatasetSource) map[string]string {
	tagMarkets := make(map[string]string)
	if meta != nil {
		for tid, tag := range meta.Tags {
			if tag.MarketType != "" {
				tagMarkets[tid] = tag.MarketType
			}
		}
	}
	for _, src := range sources {
		if src.MarketType == "" {
			continue
		}
		for _, tid := range src.SubjectTags {
			if _, ok := tagMarkets[tid]; !ok {
				tagMarkets[tid] = src.MarketType
			}
		}
	}
	// 无任何元数据标签表时（如纯 --tag-history 场景），若存在唯一导出市场则映射到该市场。
	if meta == nil || len(meta.Tags) == 0 {
		markets := map[string]struct{}{}
		var singleMarket string
		for _, src := range sources {
			if src.MarketType != "" {
				markets[src.MarketType] = struct{}{}
				singleMarket = src.MarketType
			}
		}
		if len(markets) == 1 && meta != nil {
			for _, ev := range meta.TagHistory {
				if _, ok := tagMarkets[ev.TagID]; !ok {
					tagMarkets[ev.TagID] = singleMarket
				}
			}
		}
	}
	return tagMarkets
}

// buildAuthoritativeTradableTagMarkets 按市场维度与可见标签集合（visibleTags）选出驱动 tradable.parquet 与退市判定的权威标签：
//   - 当 restrictToVisible 为真（研究段或显式 --to 截断）时，严格只从 visibleTags 内选候选（含过滤掉终审后才新建的已绑定标签），
//     确保终审后新建的自动标签（无论是否绑定数据集）都不会反向改变研究段；
//   - 按市场维度判断：若该市场存在已绑定且可见的标签，则该市场只采信这些已绑定标签，不影响其他未绑定 subject_tags 的市场；
//   - 同一市场同时存在自动标签（auto）与手工标签（manual）时，排除手工标签（tradingstatus 检测只更新自动标签，手工标签会永久停留在 trading）。
func buildAuthoritativeTradableTagMarkets(
	meta *MetadataBundle,
	sources []DatasetSource,
	allTagMarkets map[string]string,
	visibleTags []string,
	restrictToVisible bool,
) map[string]string {
	visibleSet := make(map[string]bool, len(visibleTags))
	for _, tid := range visibleTags {
		visibleSet[tid] = true
	}
	isVisible := func(tid string) bool {
		if restrictToVisible {
			return visibleSet[tid]
		}
		return len(visibleSet) == 0 || visibleSet[tid]
	}

	boundByMarket := make(map[string]map[string]bool)
	for _, src := range sources {
		for _, tid := range src.SubjectTags {
			if !isVisible(tid) {
				continue
			}
			market := allTagMarkets[tid]
			if market == "" {
				market = src.MarketType
			}
			if market == "" {
				continue
			}
			if boundByMarket[market] == nil {
				boundByMarket[market] = make(map[string]bool)
			}
			boundByMarket[market][tid] = true
		}
	}

	candidates := make(map[string]string)
	for tid, market := range allTagMarkets {
		if !isVisible(tid) {
			continue
		}
		if marketBound := boundByMarket[market]; len(marketBound) > 0 && !marketBound[tid] {
			continue
		}
		candidates[tid] = market
	}
	if len(candidates) == 0 {
		for tid, market := range allTagMarkets {
			if !isVisible(tid) {
				continue
			}
			candidates[tid] = market
		}
	}

	marketHasAuto := make(map[string]bool)
	for tid, market := range candidates {
		isManual := meta != nil && meta.Tags[tid].Mode == "manual"
		if !isManual {
			marketHasAuto[market] = true
		}
	}

	out := make(map[string]string, len(candidates))
	for tid, market := range candidates {
		isManual := meta != nil && meta.Tags[tid].Mode == "manual"
		if isManual && marketHasAuto[market] {
			continue
		}
		out[tid] = market
	}
	return out
}

// collectMemberDelistedFallback 从权威标签当前成员表收集严格早于 windowEndMS 的退市时刻（c_inactive_at），
// 排除仍处于活跃非退市状态的标的，供仅有迁移基线（无派生历史）的过渡期同步修正 tradable 与 universe。
func collectMemberDelistedFallback(meta *MetadataBundle, authTagMarkets map[string]string, windowEndMS int64) map[snapshot.MarketSubject]int64 {
	if meta == nil || len(meta.TagMembers) == 0 {
		return nil
	}
	active := make(map[snapshot.MarketSubject]bool)
	delisted := make(map[snapshot.MarketSubject]int64)
	for _, m := range meta.TagMembers {
		market := authTagMarkets[m.TagID]
		if market == "" {
			continue
		}
		key := snapshot.MarketSubject{Market: market, SubjectID: m.SubjectID}
		if m.Status == "active" && m.TradingStatus != "delisted" {
			active[key] = true
			continue
		}
		if m.TradingStatus == "delisted" && m.InactiveAt > 0 && m.InactiveAt < windowEndMS {
			if prev, ok := delisted[key]; !ok || m.InactiveAt < prev {
				delisted[key] = m.InactiveAt
			}
		}
	}
	for k := range active {
		delete(delisted, k)
	}
	if len(delisted) == 0 {
		return nil
	}
	return delisted
}

// collectKnownTagIDs 按时间边界收集应出现在 tag_pit_status 中的标签：
// 截断模式下只包含在 windowEndMS 之前存在历史事件的标签、创建时间 < windowEndMS 的标签，以及未明确创建于
// windowEndMS 之后的导出数据集绑定标签，绝不暴露终审起点之后才新建的标签名称（即使后来被绑定到数据集）。
func collectKnownTagIDs(
	meta *MetadataBundle,
	sources []DatasetSource,
	clippedPIT []snapshot.TagPITRow,
	windowEndMS int64,
	strictCutoff bool,
) []string {
	pitTags := make(map[string]bool)
	set := make(map[string]struct{})
	for _, ev := range clippedPIT {
		if ev.TagID != "" && ev.EffectiveAt < windowEndMS {
			pitTags[ev.TagID] = true
			set[ev.TagID] = struct{}{}
		}
	}
	for _, src := range sources {
		for _, tid := range src.SubjectTags {
			if strictCutoff && !pitTags[tid] && meta != nil {
				if tag, ok := meta.Tags[tid]; ok && tag.CreatedAt >= windowEndMS {
					continue
				}
			}
			set[tid] = struct{}{}
		}
	}
	if meta != nil {
		for tid, tag := range meta.Tags {
			if strictCutoff {
				if tag.CreatedAt > 0 && tag.CreatedAt < windowEndMS {
					set[tid] = struct{}{}
				}
			} else if tag.CreatedAt == 0 || tag.CreatedAt < windowEndMS {
				set[tid] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for tid := range set {
		out = append(out, tid)
	}
	sort.Strings(out)
	return out
}

// buildUniverseRows 组合元数据标的、PIT 历史、实际行情首根与已生成的 tradable 区间构造 universe.parquet：
//   - researchClip 为真时，候选标的严格来自「终审前行情 ∪ 终审前 PIT 事件」，绝不从当前实时 t_subject_tags 新增标的；
//   - 非研究模式下也严格按 windowEndMS 过滤晚于窗口终点上市的标的；
//   - listed_at 取市场维度 PIT 首次 active、首根行情与同市场显式 listed_at 中所有 < windowEndMS 证据的最早值（绝不晚于 first_bar_start）；
//   - delisted_at 与 tradable.parquet 严格同源：取该标的最后一段可交易状态，若当前处于连续退市段（trading_status=="delisted"）
//     则取该退市段的起点 EffectiveFrom（而非最晚一条退市事件，且重上市后再非退市移出时置空）；无权威历史段时回退到同市场显式属性。
func buildUniverseRows(
	meta *MetadataBundle,
	extLots map[string]int64,
	pitRows []snapshot.TagPITRow,
	barFirst map[snapshot.MarketSubject]int64,
	allTagMarkets map[string]string,
	authTagMarkets map[string]string,
	tradRows []snapshot.TradableRow,
	windowEndMS int64,
	researchClip bool,
) []snapshot.UniverseRow {
	type pitSummary struct {
		earliestActive int64
		hasActive      bool
		hasAuthEvent   bool
	}
	pitByMS := make(map[snapshot.MarketSubject]*pitSummary)
	tagsWithPIT := make(map[string]bool)

	orderedPIT := append([]snapshot.TagPITRow(nil), pitRows...)
	sort.Slice(orderedPIT, func(i, j int) bool { return snapshot.CompareTagPITRow(orderedPIT[i], orderedPIT[j]) < 0 })

	tagHasBaseline := make(map[string]bool)
	for _, ev := range orderedPIT {
		if ev.EffectiveAt >= windowEndMS {
			continue
		}
		tagsWithPIT[ev.TagID] = true
		market := allTagMarkets[ev.TagID]
		if market == "" {
			continue
		}
		isAuth := authTagMarkets[ev.TagID] == market
		if ev.EventType == "anchor" && ev.Source == "baseline" {
			tagHasBaseline[ev.TagID] = true
			continue
		}
		if tagHasBaseline[ev.TagID] && ev.Source != "baseline" && ev.Source != "live_trigger" {
			continue
		}
		if ev.SubjectID == "" {
			continue
		}
		key := snapshot.MarketSubject{Market: market, SubjectID: ev.SubjectID}
		ps := pitByMS[key]
		if ps == nil {
			ps = &pitSummary{}
			pitByMS[key] = ps
		}
		if isAuth {
			ps.hasAuthEvent = true
		}
		if ev.EventType == "active" && ev.TradingStatus != "delisted" {
			if !ps.hasActive || ev.EffectiveAt < ps.earliestActive {
				ps.earliestActive = ev.EffectiveAt
				ps.hasActive = true
			}
		}
	}

	// tradable.parquet 已按 (market, subject_id, effective_from) 升序排列，每个标的的最后一段即期末连续状态。
	lastTradable := make(map[snapshot.MarketSubject]snapshot.TradableRow)
	for _, r := range tradRows {
		k := snapshot.MarketSubject{Market: r.Market, SubjectID: r.SubjectID}
		lastTradable[k] = r
	}

	keys := make(map[snapshot.MarketSubject]struct{})
	for k := range barFirst {
		keys[k] = struct{}{}
	}
	for k := range pitByMS {
		keys[k] = struct{}{}
	}

	// 非研究截断模式下，仅对尚无任何 PIT 历史记录的权威标签，按当前成员表补齐在窗口终点前已存在的标的。
	memberActive := make(map[snapshot.MarketSubject]bool)
	memberDelistedAt := make(map[snapshot.MarketSubject]int64)
	if !researchClip && meta != nil {
		for _, m := range meta.TagMembers {
			market := authTagMarkets[m.TagID]
			if market == "" {
				continue
			}
			key := snapshot.MarketSubject{Market: market, SubjectID: m.SubjectID}
			if m.Status == "active" && m.TradingStatus != "delisted" {
				memberActive[key] = true
			}
			if m.TradingStatus == "delisted" && m.InactiveAt > 0 && m.InactiveAt < windowEndMS {
				if prev, ok := memberDelistedAt[key]; !ok || m.InactiveAt < prev {
					memberDelistedAt[key] = m.InactiveAt
				}
			}
			if tagsWithPIT[m.TagID] {
				continue
			}
			if sub, ok := meta.Subjects[m.SubjectID]; ok {
				if sub.ListedAt != nil && *sub.ListedAt >= windowEndMS {
					continue
				}
				if sub.ListedAt == nil && sub.CreatedAt >= windowEndMS {
					if _, hasBar := barFirst[key]; !hasBar {
						continue
					}
				}
			}
			keys[key] = struct{}{}
		}
	}

	sortedKeys := make([]snapshot.MarketSubject, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Slice(sortedKeys, func(i, j int) bool {
		if sortedKeys[i].Market != sortedKeys[j].Market {
			return sortedKeys[i].Market < sortedKeys[j].Market
		}
		return sortedKeys[i].SubjectID < sortedKeys[j].SubjectID
	})

	rows := make([]snapshot.UniverseRow, 0, len(sortedKeys))
	for _, key := range sortedKeys {
		var sub MetadataSubject
		var hasSub bool
		if meta != nil {
			sub, hasSub = meta.Subjects[key.SubjectID]
		}
		subMatchesMarket := hasSub && subjectMatchesUniverseMarket(sub, key.Market)
		ps := pitByMS[key]
		firstBar, hasBar := barFirst[key]

		// listed_at 取所有有效 < windowEndMS 证据的最早值（确保基线锚点晚于行情起点时 listed_at 不晚于 first_bar_start）。
		var listedAt *int64
		considerListed := func(ms int64) {
			if ms <= 0 || ms >= windowEndMS {
				return
			}
			if listedAt == nil || ms < *listedAt {
				v := ms
				listedAt = &v
			}
		}
		if ps != nil && ps.hasActive {
			considerListed(ps.earliestActive)
		}
		if hasBar {
			considerListed(firstBar)
		}
		if subMatchesMarket && sub.ListedAt != nil {
			considerListed(*sub.ListedAt)
		}
		if listedAt == nil && !researchClip && subMatchesMarket && sub.CreatedAt > 0 {
			considerListed(sub.CreatedAt)
		}

		// delisted_at 与 tradable.parquet 严格对齐：以期末连续退市段起点为准；无权威历史时回退到显式属性或成员表。
		var delistedAt *int64
		lastTr, hasLastTr := lastTradable[key]
		switch {
		case hasLastTr && lastTr.TradingStatus == "delisted" && lastTr.EffectiveFrom > 0 && lastTr.EffectiveFrom < windowEndMS:
			v := lastTr.EffectiveFrom
			delistedAt = &v
		case hasLastTr && lastTr.Source == "tag_history":
			// 权威标签历史明确表明期末非退市（trading / suspended / 非退市 inactive）。
			delistedAt = nil
		case subMatchesMarket && sub.DelistedAt != nil && *sub.DelistedAt > 0 && *sub.DelistedAt < windowEndMS:
			if ps == nil || !ps.hasAuthEvent {
				v := *sub.DelistedAt
				delistedAt = &v
			}
		case !researchClip && (ps == nil || !ps.hasAuthEvent) && !memberActive[key] && memberDelistedAt[key] > 0:
			v := memberDelistedAt[key]
			delistedAt = &v
		}

		var firstBarPtr *int64
		if hasBar {
			v := firstBar
			firstBarPtr = &v
		}

		var lotSizePtr *int64
		normID := strings.ToUpper(strings.TrimSpace(key.SubjectID))
		if len(extLots) > 0 && extLots[normID] > 0 {
			v := extLots[normID]
			lotSizePtr = &v
		} else if subMatchesMarket && sub.LotSize != nil && *sub.LotSize > 0 {
			v := *sub.LotSize
			lotSizePtr = &v
		}

		rows = append(rows, snapshot.UniverseRow{
			SubjectID:     key.SubjectID,
			Market:        key.Market,
			ListedAt:      listedAt,
			DelistedAt:    delistedAt,
			FirstBarStart: firstBarPtr,
			LotSize:       lotSizePtr,
		})
	}
	return rows
}

// subjectMatchesUniverseMarket 判断 t_subjects 标的属性归属的市场是否与快照 universe 行市场匹配：
//   - Crypto 空间下严格区分 "spot" 与 "swap"，杜绝跨市场属性串用；
//   - 股票空间下 Collector 写入的 attributes["market"] 为交易所 MIC（如 "XHKG"、"XSHG"、"XSHE"、"XBSE"、"XNAS"、"XNYS"、"XASE"）
//     且 subject_type="stock"，与快照规范市场 "equity" 同属股票现货市场。
func subjectMatchesUniverseMarket(sub MetadataSubject, universeMarket string) bool {
	m := strings.ToUpper(strings.TrimSpace(sub.Market))
	u := strings.ToUpper(strings.TrimSpace(universeMarket))
	if m == "" || m == u {
		return true
	}
	if u == "EQUITY" {
		if m == "SPOT" || m == "SWAP" {
			return false
		}
		if sub.SubjectType == "stock" || sub.SubjectType == "equity" {
			return true
		}
		switch m {
		case "XHKG", "XSHG", "XSHE", "XBSE", "XNAS", "XNYS", "XASE", "ARCX", "BATS", "IEXG", "CN", "HK", "US":
			return true
		}
	}
	return false
}

func clipTradableEnd(rows []snapshot.TradableRow, toMS int64) []snapshot.TradableRow {
	out := make([]snapshot.TradableRow, 0, len(rows))
	for _, r := range rows {
		if r.EffectiveFrom >= toMS {
			continue
		}
		copied := r
		if copied.EffectiveTo != nil && *copied.EffectiveTo >= toMS {
			copied.EffectiveTo = nil
		}
		out = append(out, copied)
	}
	return out
}

func clipUnrecoverable(gaps []snapshot.UnrecoverableGap, fromMS, toMS int64) []snapshot.UnrecoverableGap {
	if len(gaps) == 0 {
		return nil
	}
	var out []snapshot.UnrecoverableGap
	for _, g := range gaps {
		s, err1 := time.Parse(time.RFC3339, g.StartTime)
		e, err2 := time.Parse(time.RFC3339, g.EndTime)
		if err1 != nil || err2 != nil {
			continue
		}
		sMS, eMS := s.UTC().UnixMilli(), e.UTC().UnixMilli()
		if eMS <= fromMS || sMS >= toMS {
			continue
		}
		if sMS < fromMS {
			sMS = fromMS
		}
		if eMS > toMS {
			eMS = toMS
		}
		if eMS <= sMS {
			continue
		}
		out = append(out, snapshot.UnrecoverableGap{
			DatasetID: g.DatasetID,
			SubjectID: g.SubjectID,
			SeriesTag: g.SeriesTag,
			StartTime: time.UnixMilli(sMS).UTC().Format(time.RFC3339),
			EndTime:   time.UnixMilli(eMS).UTC().Format(time.RFC3339),
		})
	}
	return out
}

func validateFinalSplitDirs(researchDir, finalDir string, warn func(string)) error {
	rAbs, err := canonicalPath(researchDir)
	if err != nil {
		return fmt.Errorf("解析 --research-dir 失败：%w", err)
	}
	fAbs, err := canonicalPath(finalDir)
	if err != nil {
		return fmt.Errorf("解析 --final-dir 失败：%w", err)
	}
	if rAbs == fAbs {
		return errors.New("--research-dir 与 --final-dir 不能指向同一个目录")
	}
	if isSubPath(rAbs, fAbs) || isSubPath(fAbs, rAbs) {
		return fmt.Errorf("--research-dir(%s) 与 --final-dir(%s) 不能互相包含，请使用两个独立路径", rAbs, fAbs)
	}
	if filepath.Dir(rAbs) == filepath.Dir(fAbs) && warn != nil {
		warn("提示：--research-dir 与 --final-dir 位于同一父目录，建议分置于不同父目录并单独隔离终审目录权限")
	}
	return nil
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(p))
	if err != nil {
		return "", err
	}
	cur := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSubPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func ensureTargetDirReady(dir string) error {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	info, err := os.Lstat(cleanDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查目标目录 %s 失败：%w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("目标路径 %s 不能是符号链接", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("目标路径 %s 已存在且不是目录", dir)
	}
	entries, err := os.ReadDir(cleanDir)
	if err != nil {
		return fmt.Errorf("读取目标目录 %s 失败：%w", dir, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("目标快照目录 %s 已存在且非空（快照不可变，拒绝覆盖）", dir)
	}
	return nil
}

func dirExistsEmpty(dir string) bool {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	info, err := os.Lstat(cleanDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	entries, err := os.ReadDir(cleanDir)
	return err == nil && len(entries) == 0
}

func createStageDir(targetDir string, perm os.FileMode) (string, error) {
	parent := filepath.Dir(filepath.Clean(strings.TrimSpace(targetDir)))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("创建父目录 %s 失败：%w", parent, err)
	}
	stage, err := os.MkdirTemp(parent, ".moox-snapshot-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建暂存快照目录失败：%w", err)
	}
	if err := os.Chmod(stage, perm); err != nil {
		_ = os.RemoveAll(stage)
		return "", fmt.Errorf("设置暂存快照目录权限失败：%w", err)
	}
	return stage, nil
}

func commitStageDir(stageDir, targetDir string, dirPerm os.FileMode) error {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetDir))
	if info, err := os.Lstat(cleanTarget); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("目标路径 %s 不能是符号链接", targetDir)
		}
		if info.IsDir() {
			if err := os.Remove(cleanTarget); err != nil {
				return fmt.Errorf("替换空目标目录 %s 失败：%w", targetDir, err)
			}
		}
	}
	if err := os.Rename(stageDir, cleanTarget); err != nil {
		return fmt.Errorf("原子落盘快照目录 %s 失败：%w", targetDir, err)
	}
	if err := os.Chmod(cleanTarget, dirPerm); err != nil {
		return fmt.Errorf("设置目标快照目录 %s 权限失败：%w", targetDir, err)
	}
	return nil
}
