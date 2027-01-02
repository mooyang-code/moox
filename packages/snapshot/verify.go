package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/mooyang-code/moox/packages/frequency"
)

const subsetMetadataFileName = ".moolab_subset.json"

// DatasetKey 唯一标识快照中的一份 (dataset_id, bar) 行情数据集。
type DatasetKey struct {
	DatasetID string `json:"dataset_id"`
	Bar       string `json:"bar"`
}

// SubsetVerifyResult 汇总子集快照目录的校验结果（用于从节点按需同步部分周期的场景）。
type SubsetVerifyResult struct {
	VerifyResult
	ManifestSHA256  string       `json:"manifest_sha256"`
	VerifiedSets    []DatasetKey `json:"verified_sets"`
	MissingOptional []DatasetKey `json:"missing_optional,omitempty"`
}

// VerifyResult 汇总快照目录校验结果。
type VerifyResult struct {
	Dir              string `json:"dir"`
	SchemaVersion    int    `json:"schema_version"`
	SpaceID          string `json:"space_id,omitempty"`
	Final            bool   `json:"final"`
	Encrypted        bool   `json:"encrypted,omitempty"`
	EnvelopeID       string `json:"envelope_id,omitempty"`
	FinalID          string `json:"final_id,omitempty"`
	CiphertextSHA256 string `json:"ciphertext_sha256,omitempty"`
	From             string `json:"from,omitempty"`
	To               string `json:"to,omitempty"`
	FilesVerified    int    `json:"files_verified"`
	TotalRows        int64  `json:"total_rows"`
	TotalBytes       int64  `json:"total_bytes"`
}

func isSafeFlatFileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	return filepath.Base(name) == name && !strings.ContainsAny(name, `/\`)
}

// validateManifestSemantics 校验 manifest.json 的时间区间、终审身份、摘要、文件列表与数据集行数一致性，
// 供明文快照 VerifyDir、ReadManifestWithDigest、VerifySubset 与加密终审内层自检共同调用。
func validateManifestSemantics(manifest Manifest) (map[string]FileDigest, error) {
	fromT, err := time.Parse(time.RFC3339, manifest.From)
	if err != nil {
		return nil, fmt.Errorf("manifest.json 的 from %q 无效：%w", manifest.From, err)
	}
	if fromT.UTC().Format(time.RFC3339) != manifest.From {
		return nil, fmt.Errorf("manifest.json 的 from %q 须为规范 UTC RFC3339 格式", manifest.From)
	}
	toT, err := time.Parse(time.RFC3339, manifest.To)
	if err != nil {
		return nil, fmt.Errorf("manifest.json 的 to %q 无效：%w", manifest.To, err)
	}
	if toT.UTC().Format(time.RFC3339) != manifest.To {
		return nil, fmt.Errorf("manifest.json 的 to %q 须为规范 UTC RFC3339 格式", manifest.To)
	}
	if !toT.After(fromT) {
		return nil, fmt.Errorf("manifest.json 的 to(%s) 必须晚于 from(%s)", manifest.To, manifest.From)
	}
	if manifest.Final {
		if strings.TrimSpace(manifest.FinalFrom) == "" {
			return nil, errors.New("终审快照 manifest.json 缺少 final_from")
		}
		finalT, err := time.Parse(time.RFC3339, manifest.FinalFrom)
		if err != nil {
			return nil, fmt.Errorf("终审快照 manifest.json 的 final_from %q 无效：%w", manifest.FinalFrom, err)
		}
		if finalT.UTC().Format(time.RFC3339) != manifest.FinalFrom {
			return nil, fmt.Errorf("终审快照 manifest.json 的 final_from %q 须为规范 UTC RFC3339 格式", manifest.FinalFrom)
		}
		if manifest.FinalFrom != manifest.From {
			return nil, fmt.Errorf("终审快照 manifest.json 的 final_from(%s) 须与 from(%s) 一致", manifest.FinalFrom, manifest.From)
		}
		if strings.TrimSpace(manifest.FinalID) == "" {
			return nil, errors.New("终审快照 manifest.json 缺少 final_id")
		}
		wantFinalID := ComputeFinalID(manifest.SpaceID, manifest.FinalFrom)
		if manifest.FinalID != wantFinalID {
			return nil, fmt.Errorf("终审快照 final_id 不匹配：期望 %s，实际 %s", wantFinalID, manifest.FinalID)
		}
	} else {
		if strings.TrimSpace(manifest.FinalID) != "" {
			return nil, fmt.Errorf("非终审快照 manifest.json 不得携带 final_id（实际 %q）", manifest.FinalID)
		}
		if strings.TrimSpace(manifest.FinalFrom) != "" {
			finalT, err := time.Parse(time.RFC3339, manifest.FinalFrom)
			if err != nil || finalT.UTC().Format(time.RFC3339) != manifest.FinalFrom {
				return nil, fmt.Errorf("manifest.json 的 final_from %q 须为规范 UTC RFC3339 格式", manifest.FinalFrom)
			}
			if manifest.FinalFrom != manifest.To {
				return nil, fmt.Errorf("研究快照 manifest.json 的 final_from(%s) 须与 to(%s) 一致", manifest.FinalFrom, manifest.To)
			}
		}
	}
	if strings.TrimSpace(manifest.ContentSHA256) == "" {
		return nil, errors.New("manifest.json 缺少 content_sha256")
	}
	wantContent := ComputeContentSHA256(manifest.Files)
	if !strings.EqualFold(manifest.ContentSHA256, wantContent) {
		return nil, fmt.Errorf("manifest.json 的 content_sha256 不匹配：期望 %s，实际 %s", wantContent, manifest.ContentSHA256)
	}

	listed := make(map[string]FileDigest, len(manifest.Files))
	for _, f := range manifest.Files {
		if !isSafeFlatFileName(f.Path) || f.Path == ManifestFileName || f.Path == FinalEnvelopeFileName {
			return nil, fmt.Errorf("manifest.json 包含非法文件路径 %q", f.Path)
		}
		if f.Rows < 0 {
			return nil, fmt.Errorf("manifest.json 文件 %s 行数非法：%d", f.Path, f.Rows)
		}
		if f.Bytes <= 0 {
			return nil, fmt.Errorf("manifest.json 文件 %s 字节数非法：%d", f.Path, f.Bytes)
		}
		if !isValidSHA256Hex(f.SHA256) {
			return nil, fmt.Errorf("manifest.json 文件 %s 的 sha256 格式非法：%q", f.Path, f.SHA256)
		}
		if _, dup := listed[f.Path]; dup {
			return nil, fmt.Errorf("manifest.json 重复列出文件 %q", f.Path)
		}
		listed[f.Path] = f
	}
	for _, reqFile := range []string{UniverseFileName, TradableFileName, TagsPITFileName} {
		if _, ok := listed[reqFile]; !ok {
			return nil, fmt.Errorf("manifest.json 缺少核心文件 %s", reqFile)
		}
	}
	seenDatasets := make(map[DatasetKey]bool, len(manifest.Datasets))
	seenDatasetFiles := make(map[string]bool, len(manifest.Datasets))
	for _, ds := range manifest.Datasets {
		if strings.TrimSpace(ds.DatasetID) == "" || strings.TrimSpace(ds.Bar) == "" {
			return nil, fmt.Errorf("manifest.json 包含空 dataset_id 或 bar：(%q, %q)", ds.DatasetID, ds.Bar)
		}
		key := DatasetKey{DatasetID: ds.DatasetID, Bar: ds.Bar}
		if seenDatasets[key] {
			return nil, fmt.Errorf("manifest.json 重复声明数据集 (%s, %s)", ds.DatasetID, ds.Bar)
		}
		seenDatasets[key] = true
		if ds.File == UniverseFileName || ds.File == TradableFileName || ds.File == TagsPITFileName {
			return nil, fmt.Errorf("manifest.json 的数据集 (%s, %s) 不得引用核心元数据文件 %s", ds.DatasetID, ds.Bar, ds.File)
		}
		if seenDatasetFiles[ds.File] {
			return nil, fmt.Errorf("manifest.json 多个数据集重复引用文件 %s", ds.File)
		}
		seenDatasetFiles[ds.File] = true
		f, ok := listed[ds.File]
		if !ok {
			return nil, fmt.Errorf("manifest.json 的数据集 (%s, %s) 引用文件 %s 未列入 files", ds.DatasetID, ds.Bar, ds.File)
		}
		if f.Rows != ds.Rows {
			return nil, fmt.Errorf("文件 %s 在 datasets 中行数=%d 与 files 中行数=%d 不一致", ds.File, ds.Rows, f.Rows)
		}
	}
	if len(listed) != len(manifest.Datasets)+3 {
		return nil, fmt.Errorf("manifest.json 的 files 数量(%d)与核心文件及数据集总数(%d)不一致", len(listed), len(manifest.Datasets)+3)
	}
	return listed, nil
}

// ReadManifestWithDigest 读取并校验快照目录中的 manifest.json，返回解析后的清单以及原始字节的
// "sha256:<hex>" 完整身份摘要（完整锁定 Schema、列 fill 规则、PIT 状态与全部文件哈希）。
func ReadManifestWithDigest(dir string) (Manifest, string, error) {
	m, digest, _, err := readManifestWithDigestAndListed(dir)
	return m, digest, err
}

func readManifestWithDigestAndListed(dir string) (Manifest, string, map[string]FileDigest, error) {
	if IsEncryptedFinalDir(dir) {
		return Manifest{}, "", nil, fmt.Errorf("目录 %s 是加密终审快照目录，不含明文 %s", dir, ManifestFileName)
	}
	m, raw, err := readManifestRaw(dir)
	if err != nil {
		return Manifest{}, "", nil, err
	}
	listed, err := validateManifestSemantics(m)
	if err != nil {
		return Manifest{}, "", nil, fmt.Errorf("校验 %s 失败：%w", filepath.Join(dir, ManifestFileName), err)
	}
	sum := sha256.Sum256(raw)
	return m, "sha256:" + hex.EncodeToString(sum[:]), listed, nil
}

// VerifyDir 校验快照目录的完整性：
//   - 明文快照：校验 manifest.json、核心文件集合、逐文件 SHA-256、字节数与 Parquet 行数；
//   - 加密终审快照（存在 final_envelope.json）：免口令校验外层信封、全部密文块 SHA-256 与字节数，并拒绝任何明文或未登记文件混入。
func VerifyDir(dir string) (VerifyResult, error) {
	if IsEncryptedFinalDir(dir) {
		_, res, err := verifyEncryptedEnvelope(dir)
		return res, err
	}
	manifest, err := ReadManifest(dir)
	if err != nil {
		return VerifyResult{}, err
	}
	listed, err := validateManifestSemantics(manifest)
	if err != nil {
		return VerifyResult{}, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("读取快照目录 %s 失败：%w", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == ManifestFileName {
			continue
		}
		if strings.HasSuffix(strings.ToLower(name), ".parquet") {
			if _, ok := listed[name]; !ok {
				return VerifyResult{}, fmt.Errorf("快照目录存在未登记的 Parquet 文件 %s", name)
			}
		}
	}

	var totalRows, totalBytes int64
	for _, f := range manifest.Files {
		actualBytes, actualRows, err := verifyFileDigest(dir, f)
		if err != nil {
			return VerifyResult{}, err
		}
		totalRows += actualRows
		totalBytes += actualBytes
	}

	return VerifyResult{
		Dir:           dir,
		SchemaVersion: manifest.SchemaVersion,
		SpaceID:       manifest.SpaceID,
		Final:         manifest.Final,
		FinalID:       manifest.FinalID,
		From:          manifest.From,
		To:            manifest.To,
		FilesVerified: len(manifest.Files),
		TotalRows:     totalRows,
		TotalBytes:    totalBytes,
	}, nil
}

// VerifySubset 校验按需同步的明文子集快照目录：
//   - 校验原版 manifest.json 语义完整性并计算原始字节 SHA-256；
//   - 强制校验 universe.parquet / tradable.parquet / tags_pit.parquet 三个基础文件以及 required 指定的行情文件；
//   - 允许未列入 required 的其他已登记 bars_*.parquet 缺席并记入 MissingOptional（若已落盘则一并核验其完整性并记入 VerifiedSets）；
//   - 目录扫描采用严格白名单：拒绝任何符号链接、子目录与非普通文件，仅允许 manifest.json、.moolab_subset.json、
//     已登记数据文件及对应 <base>.part 下载暂存文件，严格拒绝任何未登记文件或陌生 .parquet 文件。
func VerifySubset(dir string, required []DatasetKey) (SubsetVerifyResult, error) {
	manifest, manifestSHA, listed, err := readManifestWithDigestAndListed(dir)
	if err != nil {
		return SubsetVerifyResult{}, err
	}

	datasets := append([]DatasetManifest(nil), manifest.Datasets...)
	sort.Slice(datasets, func(i, j int) bool {
		if datasets[i].DatasetID != datasets[j].DatasetID {
			return datasets[i].DatasetID < datasets[j].DatasetID
		}
		return datasets[i].Bar < datasets[j].Bar
	})
	datasetByKey := make(map[DatasetKey]DatasetManifest, len(datasets))
	for _, ds := range datasets {
		datasetByKey[DatasetKey{DatasetID: ds.DatasetID, Bar: ds.Bar}] = ds
	}

	requiredSet := make(map[DatasetKey]bool, len(required))
	for _, key := range required {
		if strings.TrimSpace(key.DatasetID) == "" || strings.TrimSpace(key.Bar) == "" {
			return SubsetVerifyResult{}, fmt.Errorf("required 数据集标识不能为空：(%q, %q)", key.DatasetID, key.Bar)
		}
		if _, ok := datasetByKey[key]; !ok {
			return SubsetVerifyResult{}, fmt.Errorf("快照清单中不存在所需数据集 (%s, %s)", key.DatasetID, key.Bar)
		}
		requiredSet[key] = true
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return SubsetVerifyResult{}, fmt.Errorf("读取快照目录 %s 失败：%w", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			return SubsetVerifyResult{}, fmt.Errorf("子集快照目录存在非法符号链接 %s", name)
		}
		if entry.IsDir() {
			return SubsetVerifyResult{}, fmt.Errorf("子集快照目录存在非法子目录 %s", name)
		}
		if !entry.Type().IsRegular() {
			return SubsetVerifyResult{}, fmt.Errorf("子集快照目录存在非普通文件 %s", name)
		}
		if name == ManifestFileName || name == subsetMetadataFileName {
			continue
		}
		if name == FinalEnvelopeFileName {
			return SubsetVerifyResult{}, fmt.Errorf("快照目录包含加密终审信封 %s，拒绝作为子集快照校验", name)
		}
		if strings.HasSuffix(name, ".part") {
			base := strings.TrimSuffix(name, ".part")
			if base == subsetMetadataFileName {
				continue
			}
			if _, ok := listed[base]; ok {
				continue
			}
			return SubsetVerifyResult{}, fmt.Errorf("子集快照目录存在未登记的暂存文件 %s", name)
		}
		if _, ok := listed[name]; !ok {
			if strings.HasSuffix(strings.ToLower(name), ".parquet") {
				return SubsetVerifyResult{}, fmt.Errorf("快照目录存在未登记的 Parquet 文件 %s", name)
			}
			return SubsetVerifyResult{}, fmt.Errorf("子集快照目录存在未登记文件 %s", name)
		}
	}

	var filesVerified int
	var totalRows, totalBytes int64
	coreFiles := []string{UniverseFileName, TradableFileName, TagsPITFileName}
	for _, name := range coreFiles {
		actualBytes, actualRows, err := verifyFileDigest(dir, listed[name])
		if err != nil {
			return SubsetVerifyResult{}, err
		}
		filesVerified++
		totalRows += actualRows
		totalBytes += actualBytes
	}

	verifiedSets := make([]DatasetKey, 0, len(requiredSet))
	var missingOptional []DatasetKey
	for _, ds := range datasets {
		key := DatasetKey{DatasetID: ds.DatasetID, Bar: ds.Bar}
		fd := listed[ds.File]
		if !requiredSet[key] {
			full := filepath.Join(dir, fd.Path)
			if _, err := os.Lstat(full); errors.Is(err, os.ErrNotExist) {
				missingOptional = append(missingOptional, key)
				continue
			}
		}
		actualBytes, actualRows, err := verifyFileDigest(dir, fd)
		if err != nil {
			return SubsetVerifyResult{}, err
		}
		filesVerified++
		totalRows += actualRows
		totalBytes += actualBytes
		verifiedSets = append(verifiedSets, key)
	}

	return SubsetVerifyResult{
		VerifyResult: VerifyResult{
			Dir:           dir,
			SchemaVersion: manifest.SchemaVersion,
			SpaceID:       manifest.SpaceID,
			Final:         manifest.Final,
			FinalID:       manifest.FinalID,
			From:          manifest.From,
			To:            manifest.To,
			FilesVerified: filesVerified,
			TotalRows:     totalRows,
			TotalBytes:    totalBytes,
		},
		ManifestSHA256:  manifestSHA,
		VerifiedSets:    verifiedSets,
		MissingOptional: missingOptional,
	}, nil
}

func verifyFileDigest(dir string, f FileDigest) (actualBytes int64, actualRows int64, err error) {
	full := filepath.Join(dir, f.Path)
	actualSHA, bytesCount, rowsCount, err := verifyParquetFile(full)
	if err != nil {
		return 0, 0, fmt.Errorf("校验文件 %s 失败：%w", f.Path, err)
	}
	if bytesCount != f.Bytes {
		return 0, 0, fmt.Errorf("文件 %s 大小不符：期望 %d 字节，实际 %d 字节", f.Path, f.Bytes, bytesCount)
	}
	if !strings.EqualFold(actualSHA, f.SHA256) {
		return 0, 0, fmt.Errorf("文件 %s SHA-256 校验失败：期望 %s，实际 %s", f.Path, f.SHA256, actualSHA)
	}
	if rowsCount != f.Rows {
		return 0, 0, fmt.Errorf("文件 %s 行数不符：期望 %d，实际 %d", f.Path, f.Rows, rowsCount)
	}
	return bytesCount, rowsCount, nil
}

func verifyParquetFile(path string) (shaHex string, size int64, rows int64, err error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return "", 0, 0, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", 0, 0, fmt.Errorf("文件 %s 是非法符号链接，拒绝校验", filepath.Base(path))
	}
	if !linfo.Mode().IsRegular() {
		return "", 0, 0, fmt.Errorf("文件 %s 不是普通文件，拒绝校验", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return "", 0, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", 0, 0, err
	}
	if !os.SameFile(linfo, info) {
		return "", 0, 0, fmt.Errorf("文件 %s 在校验期间被替换", filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return "", 0, 0, fmt.Errorf("文件 %s 不是普通文件，拒绝校验", filepath.Base(path))
	}
	hasher := sha256.New()
	n, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, 0, err
	}
	if n != info.Size() {
		return "", 0, 0, fmt.Errorf("文件读取字节数 %d 与大小 %d 不一致", n, info.Size())
	}
	pf, err := parquet.OpenFile(file, info.Size())
	if err != nil {
		return "", 0, 0, fmt.Errorf("Parquet 结构损坏：%w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), info.Size(), pf.NumRows(), nil
}

// ClipDirBefore 从全量明文研究快照 srcDir 按 cutoff（如项目 explore_to）无泄漏裁剪派生纯探索段快照目录 dstDir：
//   - 拒绝终审快照（Final == true）与加密终审目录，并校验 srcDir 完整性及 cutoff 严格落在 (from, to) 内；
//   - 严格过滤行情行 bar_start < cutoff 且 bar_end <= cutoff，杜绝跨越 cutoff 的 K 线泄漏未来行情；
//   - 复用 ClipTagsPITForResearch / ClipTradableForResearch / ClipUniverseForResearch 裁剪元数据并重算确定性 manifest.json；
//   - 原子落盘后自检确认 VerifyDir(dstDir) 通过。
func ClipDirBefore(ctx context.Context, srcDir, dstDir string, cutoff time.Time) (Manifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	srcDir = filepath.Clean(strings.TrimSpace(srcDir))
	dstDir = filepath.Clean(strings.TrimSpace(dstDir))
	if srcDir == "" || srcDir == "." {
		return Manifest{}, errors.New("源快照目录不能为空")
	}
	if dstDir == "" || dstDir == "." {
		return Manifest{}, errors.New("目标快照目录不能为空")
	}
	if pathSameOrInside(srcDir, dstDir) || pathSameOrInside(dstDir, srcDir) {
		return Manifest{}, fmt.Errorf("目标快照目录 %s 不能与源快照目录 %s 相同或互相包含", dstDir, srcDir)
	}
	if cutoff.IsZero() {
		return Manifest{}, errors.New("裁剪截止时间 cutoff 不能为空")
	}
	if cutoff.Nanosecond() != 0 {
		return Manifest{}, fmt.Errorf("裁剪截止时间 cutoff(%s) 不支持亚秒精度，须为整秒时间", cutoff.UTC().Format(time.RFC3339Nano))
	}
	if IsEncryptedFinalDir(srcDir) {
		return Manifest{}, fmt.Errorf("源快照目录 %s 是加密终审快照目录，拒绝裁剪", srcDir)
	}
	if err := ensureClipDstReady(dstDir); err != nil {
		return Manifest{}, err
	}

	srcManifest, err := ReadManifest(srcDir)
	if err != nil {
		return Manifest{}, err
	}
	if srcManifest.Final {
		return Manifest{}, fmt.Errorf("源快照 %s 为终审快照（final=true），拒绝裁剪", srcDir)
	}
	if _, err := VerifyDir(srcDir); err != nil {
		return Manifest{}, fmt.Errorf("源快照目录 %s 完整性校验失败：%w", srcDir, err)
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}

	fromT, err := time.Parse(time.RFC3339, srcManifest.From)
	if err != nil {
		return Manifest{}, fmt.Errorf("源快照 manifest.json 的 from %q 无效：%w", srcManifest.From, err)
	}
	toT, err := time.Parse(time.RFC3339, srcManifest.To)
	if err != nil {
		return Manifest{}, fmt.Errorf("源快照 manifest.json 的 to %q 无效：%w", srcManifest.To, err)
	}
	cutoffUTC := cutoff.UTC()
	if !cutoffUTC.After(fromT) || !cutoffUTC.Before(toT) {
		return Manifest{}, fmt.Errorf("裁剪截止时间 cutoff(%s) 必须严格落在源快照范围 (%s, %s) 之内",
			cutoffUTC.Format(time.RFC3339), srcManifest.From, srcManifest.To)
	}
	fromMS := fromT.UTC().UnixMilli()
	cutoffMS := cutoffUTC.UnixMilli()

	// 读取源元数据表，用于无泄漏裁剪及推断未显式声明 market_type 的市场归属。
	srcUniverse, err := ReadUniverse(filepath.Join(srcDir, UniverseFileName))
	if err != nil {
		return Manifest{}, err
	}
	srcTradable, err := ReadTradable(filepath.Join(srcDir, TradableFileName))
	if err != nil {
		return Manifest{}, err
	}
	srcTagsPIT, err := ReadTagsPIT(filepath.Join(srcDir, TagsPITFileName))
	if err != nil {
		return Manifest{}, err
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}

	// 仅基于严格早于 cutoff 的可交易记录与元数据推断回退市场，严禁扫描 >= cutoff 的未来跨市场上市标的。
	preCutoffTradableKeys := make(map[MarketSubject]bool)
	for _, tr := range srcTradable {
		if tr.EffectiveFrom < cutoffMS {
			preCutoffTradableKeys[MarketSubject{Market: tr.Market, SubjectID: tr.SubjectID}] = true
		}
	}
	preUniMarkets := make(map[string]struct{})
	preSubjMarkets := make(map[string]map[string]struct{})
	for _, u := range srcUniverse {
		hasPreEvidence := (u.FirstBarStart != nil && *u.FirstBarStart < cutoffMS) ||
			preCutoffTradableKeys[MarketSubject{Market: u.Market, SubjectID: u.SubjectID}] ||
			(u.FirstBarStart == nil && u.ListedAt != nil && *u.ListedAt < cutoffMS)
		if !hasPreEvidence {
			continue
		}
		if m := strings.TrimSpace(u.Market); m != "" {
			preUniMarkets[m] = struct{}{}
			if preSubjMarkets[u.SubjectID] == nil {
				preSubjMarkets[u.SubjectID] = make(map[string]struct{})
			}
			preSubjMarkets[u.SubjectID][m] = struct{}{}
		}
	}
	singlePreUniMarket := ""
	if len(preUniMarkets) == 1 {
		for m := range preUniMarkets {
			singlePreUniMarket = m
		}
	}

	// 预先按 cutoff 裁剪 PIT 事件，用于剔除全部事件均在 >= cutoff 的未来新建标签（含 datasets.subject_tags）。
	clippedTagsPIT := ClipTagsPITForResearch(srcTagsPIT, cutoffMS)
	srcTagHasEvents := make(map[string]bool)
	for _, ev := range srcTagsPIT {
		if ev.TagID != "" {
			srcTagHasEvents[ev.TagID] = true
		}
	}
	clippedTagHasEvents := make(map[string]bool)
	for _, ev := range clippedTagsPIT {
		if ev.TagID != "" {
			clippedTagHasEvents[ev.TagID] = true
		}
	}
	isFutureOnlyTag := func(tid string) bool {
		return srcTagHasEvents[tid] && !clippedTagHasEvents[tid]
	}

	parent := filepath.Dir(dstDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("创建目标父目录 %s 失败：%w", parent, err)
	}
	stageDir, err := os.MkdirTemp(parent, ".moox-clip-stage-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("创建裁剪暂存目录失败：%w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := os.Chmod(stageDir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("设置裁剪暂存目录权限失败：%w", err)
	}

	srcDatasets := append([]DatasetManifest(nil), srcManifest.Datasets...)
	sort.Slice(srcDatasets, func(i, j int) bool {
		if srcDatasets[i].DatasetID != srcDatasets[j].DatasetID {
			return srcDatasets[i].DatasetID < srcDatasets[j].DatasetID
		}
		return srcDatasets[i].Bar < srcDatasets[j].Bar
	})

	dstDatasets := make([]DatasetManifest, 0, len(srcDatasets))
	dstFiles := make([]FileDigest, 0, len(srcDatasets)+3)
	dstGaps := make([]DatasetGapSummary, 0, len(srcDatasets))
	clippedBarFirst := make(map[MarketSubject]int64)

	for _, ds := range srcDatasets {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		parsedBar, err := frequency.ParseBar(ds.Bar)
		if err != nil {
			return Manifest{}, fmt.Errorf("数据集 (%s, %s) 频率无效：%w", ds.DatasetID, ds.Bar, err)
		}
		stepMS := parsedBar.Base.Duration().Milliseconds()

		dstBarsPath := filepath.Join(stageDir, ds.File)
		bw, err := NewBarsWriter(dstBarsPath, ds.Columns, 0o644)
		if err != nil {
			return Manifest{}, err
		}
		orderedCols := bw.Columns()
		reqColNames := make([]string, len(orderedCols))
		for i, c := range orderedCols {
			reqColNames[i] = c.Name
		}

		tracker := newClipGapTracker(ds.DatasetID, ds.Bar, ds.Alignment, stepMS)
		var firstBarMS, lastBarMS int64
		hasRows := false
		rowCount := 0
		dsMarket := strings.TrimSpace(ds.MarketType)
		if dsMarket == "" {
			dsMarket = singlePreUniMarket
		}

		srcBarsPath := filepath.Join(srcDir, ds.File)
		_, readErr := ReadBars(srcBarsPath, reqColNames, func(row BarRow) error {
			rowCount++
			if rowCount&1023 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if row.BarStart >= cutoffMS {
				return nil
			}
			barEndMS := barEndMillis(parsedBar, ds.Alignment, row.BarStart)
			if barEndMS <= row.BarStart {
				return fmt.Errorf("数据集 (%s, %s) 在 %d 的 K 线收盘时刻非法", ds.DatasetID, ds.Bar, row.BarStart)
			}
			if barEndMS > cutoffMS {
				return nil
			}
			if err := bw.WriteRow(row); err != nil {
				return err
			}
			if !hasRows {
				hasRows = true
				firstBarMS = row.BarStart
				lastBarMS = row.BarStart
			} else {
				if row.BarStart < firstBarMS {
					firstBarMS = row.BarStart
				}
				if row.BarStart > lastBarMS {
					lastBarMS = row.BarStart
				}
			}
			market := dsMarket
			if market == "" && len(preSubjMarkets[row.SubjectID]) == 1 {
				for m := range preSubjMarkets[row.SubjectID] {
					market = m
				}
			}
			key := MarketSubject{Market: market, SubjectID: row.SubjectID}
			if prev, ok := clippedBarFirst[key]; !ok || row.BarStart < prev {
				clippedBarFirst[key] = row.BarStart
			}
			tracker.observe(row.BarStart, row.SubjectID, row.SeriesTag)
			return nil
		})
		if readErr != nil {
			bw.Abort()
			return Manifest{}, readErr
		}
		digest, err := bw.Close()
		if err != nil {
			return Manifest{}, err
		}

		dstDS := cloneDatasetManifest(ds)
		dstDS.Columns = orderedCols
		dstDS.Rows = digest.Rows
		if len(dstDS.SubjectTags) > 0 {
			filteredTags := make([]string, 0, len(dstDS.SubjectTags))
			for _, tid := range dstDS.SubjectTags {
				if isFutureOnlyTag(tid) {
					continue
				}
				filteredTags = append(filteredTags, tid)
			}
			if len(filteredTags) == 0 {
				dstDS.SubjectTags = nil
			} else {
				dstDS.SubjectTags = filteredTags
			}
		}
		if hasRows {
			dstDS.FirstBarStart = time.UnixMilli(firstBarMS).UTC().Format(time.RFC3339)
			dstDS.LastBarStart = time.UnixMilli(lastBarMS).UTC().Format(time.RFC3339)
		} else {
			dstDS.FirstBarStart = ""
			dstDS.LastBarStart = ""
		}
		dstDatasets = append(dstDatasets, dstDS)
		dstFiles = append(dstFiles, digest)
		dstGaps = append(dstGaps, tracker.summary())
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}

	clippedTradable := clipTradableForClipDir(srcTradable, cutoffMS, clippedBarFirst, len(srcDatasets) > 0)
	tagMarkets := inferTagMarketsForClip(dstDatasets, clippedTagsPIT, singlePreUniMarket, preSubjMarkets)
	clippedUniverse := ClipUniverseForResearch(srcUniverse, cutoffMS, clippedBarFirst, clippedTagsPIT, tagMarkets)

	// 对齐 snapshotexport 口径：基于 clippedTradable 各标的期末连续区间回推 DelistedAt，
	// 防止标的在 < cutoff 退市、>= cutoff 重上市（或二次退市）时 universe.delisted_at 变空泄露未来复活信息。
	orderedTrad := orderTradableRows(clippedTradable)
	lastTradable := make(map[MarketSubject]TradableRow, len(orderedTrad))
	for _, r := range orderedTrad {
		lastTradable[MarketSubject{Market: r.Market, SubjectID: r.SubjectID}] = r
	}
	uniKeys := make(map[MarketSubject]bool, len(clippedUniverse))
	hasAnyLotSize := false
	for i := range clippedUniverse {
		k := MarketSubject{Market: clippedUniverse[i].Market, SubjectID: clippedUniverse[i].SubjectID}
		uniKeys[k] = true
		if lastTr, ok := lastTradable[k]; ok {
			switch {
			case lastTr.TradingStatus == "delisted" && lastTr.EffectiveFrom > 0 && lastTr.EffectiveFrom < cutoffMS:
				v := lastTr.EffectiveFrom
				clippedUniverse[i].DelistedAt = &v
			case lastTr.Source == "tag_history":
				clippedUniverse[i].DelistedAt = nil
			}
		}
		if clippedUniverse[i].LotSize != nil && *clippedUniverse[i].LotSize > 0 {
			hasAnyLotSize = true
		}
	}

	// 清除不在 clippedUniverse 中的孤立幽灵可交易记录（如跨界 K 线剔除后遗留的 tag_member_inactive_at 行）。
	if len(srcUniverse) > 0 {
		filteredTrad := make([]TradableRow, 0, len(clippedTradable))
		for _, r := range clippedTradable {
			if uniKeys[MarketSubject{Market: r.Market, SubjectID: r.SubjectID}] {
				filteredTrad = append(filteredTrad, r)
			}
		}
		clippedTradable = filteredTrad
	}

	uniDigest, err := WriteUniverse(filepath.Join(stageDir, UniverseFileName), clippedUniverse, 0o644)
	if err != nil {
		return Manifest{}, err
	}
	tradDigest, err := WriteTradable(filepath.Join(stageDir, TradableFileName), clippedTradable, 0o644)
	if err != nil {
		return Manifest{}, err
	}
	pitDigest, err := WriteTagsPIT(filepath.Join(stageDir, TagsPITFileName), clippedTagsPIT, 0o644)
	if err != nil {
		return Manifest{}, err
	}
	dstFiles = append(dstFiles, uniDigest, tradDigest, pitDigest)

	clippedTagStatus := recomputeClippedTagPITStatus(srcManifest.TagPITStatus, dstDatasets, srcTagsPIT, clippedTagsPIT, fromMS)
	clippedUnrec := clipUnrecoverableGaps(srcManifest.GapsSummary.Unrecoverable, fromMS, cutoffMS)

	dstManifest := srcManifest
	dstManifest.Final = false
	dstManifest.FinalID = ""
	dstManifest.FinalFrom = ""
	dstManifest.To = cutoffUTC.Format(time.RFC3339)
	if !hasAnyLotSize {
		dstManifest.LotSizeSource = ""
		dstManifest.LotSizeAsOf = ""
	}
	dstManifest.Datasets = dstDatasets
	if srcManifest.TaskBindings != nil {
		dstManifest.TaskBindings = append([]TaskBinding(nil), srcManifest.TaskBindings...)
	}
	dstManifest.TagPITStatus = clippedTagStatus
	dstManifest.GapsSummary = GapsSummary{
		Datasets:      dstGaps,
		Unrecoverable: clippedUnrec,
	}
	dstManifest.Files = dstFiles
	dstManifest.ContentSHA256 = ComputeContentSHA256(dstFiles)
	dstManifest.Normalize()

	if err := WriteManifest(filepath.Join(stageDir, ManifestFileName), dstManifest, 0o644); err != nil {
		return Manifest{}, err
	}
	if err := os.Chmod(stageDir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("设置裁剪快照目录 %s 权限失败：%w", stageDir, err)
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	if _, err := VerifyDir(stageDir); err != nil {
		return Manifest{}, fmt.Errorf("裁剪快照落盘前自检失败：%w", err)
	}

	if info, err := os.Lstat(dstDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return Manifest{}, fmt.Errorf("目标快照路径 %s 是符号链接，拒绝覆盖", dstDir)
		}
		if info.IsDir() {
			if err := os.Remove(dstDir); err != nil {
				return Manifest{}, fmt.Errorf("替换空目标目录 %s 失败：%w", dstDir, err)
			}
		}
	}
	if err := os.Rename(stageDir, dstDir); err != nil {
		return Manifest{}, fmt.Errorf("原子落盘裁剪快照目录 %s 失败：%w", dstDir, err)
	}
	committed = true
	return dstManifest, nil
}

func ensureClipDstReady(dstDir string) error {
	info, err := os.Lstat(dstDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查目标快照目录 %s 失败：%w", dstDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("目标快照路径 %s 不能是符号链接", dstDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("目标快照路径 %s 已存在且不是目录", dstDir)
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		return fmt.Errorf("读取目标快照目录 %s 失败：%w", dstDir, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("目标快照目录 %s 已存在且非空，拒绝覆盖", dstDir)
	}
	return nil
}

func barEndMillis(parsedBar frequency.Bar, alignment string, barStartMS int64) int64 {
	start := time.UnixMilli(barStartMS).UTC()
	if alignment == "session" && parsedBar.Base == frequency.Day1 {
		return start.Add(24 * time.Hour).UnixMilli()
	}
	return parsedBar.End(start).UTC().UnixMilli()
}

// clipTradableForClipDir 复用 ClipTradableForResearch 裁剪可交易区间，并清除因跨越 cutoff 被过滤的行情所遗留的 bars_inferred 区间。
func clipTradableForClipDir(
	rows []TradableRow,
	cutoffMS int64,
	clippedBarFirst map[MarketSubject]int64,
	hasDatasets bool,
) []TradableRow {
	clipped := ClipTradableForResearch(rows, cutoffMS)
	if !hasDatasets {
		return clipped
	}
	out := make([]TradableRow, 0, len(clipped))
	for _, r := range clipped {
		if r.Source == "bars_inferred" {
			barFirst, ok := clippedBarFirst[MarketSubject{Market: r.Market, SubjectID: r.SubjectID}]
			if !ok {
				continue
			}
			if barFirst > r.EffectiveFrom {
				r.EffectiveFrom = barFirst
				if r.EffectiveTo != nil && *r.EffectiveTo <= r.EffectiveFrom {
					continue
				}
			}
		}
		out = append(out, r)
	}
	return out
}

func inferTagMarketsForClip(
	datasets []DatasetManifest,
	clippedPIT []TagPITRow,
	singlePreUniMarket string,
	preSubjMarkets map[string]map[string]struct{},
) map[string]string {
	tagBoundMarkets := make(map[string]map[string]struct{})
	for _, ds := range datasets {
		m := strings.TrimSpace(ds.MarketType)
		if m == "" {
			m = singlePreUniMarket
		}
		if m == "" {
			continue
		}
		for _, tid := range ds.SubjectTags {
			if tagBoundMarkets[tid] == nil {
				tagBoundMarkets[tid] = make(map[string]struct{})
			}
			tagBoundMarkets[tid][m] = struct{}{}
		}
	}

	tagMarkets := make(map[string]string)
	for tid, markets := range tagBoundMarkets {
		// 仅当标签在数据集中明确归属单一市场时才绑定，避免多市场共用标签按遍历次序串市场。
		if len(markets) == 1 {
			for m := range markets {
				tagMarkets[tid] = m
			}
		}
	}
	if singlePreUniMarket != "" {
		for _, ev := range clippedPIT {
			if _, ok := tagMarkets[ev.TagID]; !ok {
				tagMarkets[ev.TagID] = singlePreUniMarket
			}
		}
		return tagMarkets
	}
	// 多市场下仅当某标签在 < cutoff 的 PIT 事件所涉标的严格归属同一市场时才回退推断，绝不猜测。
	cand := make(map[string]map[string]struct{})
	for _, ev := range clippedPIT {
		if _, ok := tagMarkets[ev.TagID]; ok || ev.SubjectID == "" {
			continue
		}
		for m := range preSubjMarkets[ev.SubjectID] {
			if cand[ev.TagID] == nil {
				cand[ev.TagID] = make(map[string]struct{})
			}
			cand[ev.TagID][m] = struct{}{}
		}
	}
	for tid, markets := range cand {
		if len(markets) == 1 {
			for m := range markets {
				tagMarkets[tid] = m
			}
		}
	}
	return tagMarkets
}

func recomputeClippedTagPITStatus(
	srcStatus map[string]TagPITStatus,
	datasets []DatasetManifest,
	srcPIT []TagPITRow,
	clippedPIT []TagPITRow,
	fromMS int64,
) map[string]TagPITStatus {
	hasHistorySource := len(srcPIT) > 0
	if !hasHistorySource && len(srcStatus) > 0 {
		hasHistorySource = true
		for _, st := range srcStatus {
			if st.Reason == "no_tag_history" {
				hasHistorySource = false
				break
			}
		}
	}

	srcHasEvents := make(map[string]bool)
	for _, ev := range srcPIT {
		if ev.TagID != "" {
			srcHasEvents[ev.TagID] = true
		}
	}
	clippedHasEvents := make(map[string]bool)
	tagSet := make(map[string]struct{})
	for _, ev := range clippedPIT {
		if ev.TagID != "" {
			clippedHasEvents[ev.TagID] = true
			tagSet[ev.TagID] = struct{}{}
		}
	}
	for _, ds := range datasets {
		for _, tid := range ds.SubjectTags {
			if tid = strings.TrimSpace(tid); tid != "" && (clippedHasEvents[tid] || !srcHasEvents[tid]) {
				tagSet[tid] = struct{}{}
			}
		}
	}
	for tid := range srcStatus {
		// 仅当标签在 cutoff 之前有事件，或在源快照中本就无事件记录时保留；
		// 若标签的全部事件均发生在 >= cutoff，绝不向探索快照泄漏该未来标签名称。
		if clippedHasEvents[tid] || !srcHasEvents[tid] {
			tagSet[tid] = struct{}{}
		}
	}
	if len(tagSet) == 0 {
		return map[string]TagPITStatus{}
	}
	tagIDs := make([]string, 0, len(tagSet))
	for tid := range tagSet {
		tagIDs = append(tagIDs, tid)
	}
	sort.Strings(tagIDs)
	return EvaluateTagPITStatus(tagIDs, clippedPIT, fromMS, hasHistorySource)
}

func clipUnrecoverableGaps(gaps []UnrecoverableGap, fromMS, toMS int64) []UnrecoverableGap {
	if len(gaps) == 0 {
		return nil
	}
	var out []UnrecoverableGap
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
		out = append(out, UnrecoverableGap{
			DatasetID: g.DatasetID,
			SubjectID: g.SubjectID,
			SeriesTag: g.SeriesTag,
			StartTime: time.UnixMilli(sMS).UTC().Format(time.RFC3339),
			EndTime:   time.UnixMilli(eMS).UTC().Format(time.RFC3339),
		})
	}
	return out
}

type clipSeriesPair struct {
	subject string
	tag     string
}

type clipGapTracker struct {
	datasetID          string
	bar                string
	alignment          string
	stepMS             int64
	lastBySeries       map[clipSeriesPair]int64
	subjectsWithGaps   map[string]struct{}
	realRows           int64
	internalGapRows    int64
	maxConsecutiveGap  int
	firstObservedMS    int64
	lastObservedMS     int64
	lastDistinctBarMS  int64
	distinctBarPeriods int
}

func newClipGapTracker(datasetID, bar, alignment string, stepMS int64) *clipGapTracker {
	return &clipGapTracker{
		datasetID:        datasetID,
		bar:              bar,
		alignment:        alignment,
		stepMS:           stepMS,
		lastBySeries:     make(map[clipSeriesPair]int64),
		subjectsWithGaps: make(map[string]struct{}),
	}
}

func (g *clipGapTracker) observe(barStartMS int64, subjectID, seriesTag string) {
	if g.realRows == 0 {
		g.firstObservedMS = barStartMS
		g.lastObservedMS = barStartMS
		g.lastDistinctBarMS = barStartMS
		g.distinctBarPeriods = 1
	} else {
		if barStartMS > g.lastObservedMS {
			g.lastObservedMS = barStartMS
		}
		if barStartMS != g.lastDistinctBarMS {
			g.lastDistinctBarMS = barStartMS
			g.distinctBarPeriods++
		}
	}
	g.realRows++

	key := clipSeriesPair{subject: subjectID, tag: seriesTag}
	if prev, ok := g.lastBySeries[key]; ok && g.stepMS > 0 && g.alignment != "session" {
		diff := barStartMS - prev
		if diff > g.stepMS && diff%g.stepMS == 0 {
			missed := int(diff/g.stepMS) - 1
			g.internalGapRows += int64(missed)
			if missed > g.maxConsecutiveGap {
				g.maxConsecutiveGap = missed
			}
			g.subjectsWithGaps[subjectID] = struct{}{}
		}
	}
	g.lastBySeries[key] = barStartMS
}

func (g *clipGapTracker) summary() DatasetGapSummary {
	if g.alignment == "session" || g.stepMS <= 0 {
		note := "session_alignment_not_counted"
		if g.alignment != "session" {
			note = "variable_bar_length_not_counted"
		}
		return DatasetGapSummary{
			DatasetID:       g.datasetID,
			Bar:             g.bar,
			SeriesCount:     len(g.lastBySeries),
			RealRows:        g.realRows,
			GapCheckSkipped: true,
			GapCheckNote:    note,
		}
	}
	emptyPeriods := 0
	if g.realRows > 0 && g.stepMS > 0 {
		expected := int((g.lastObservedMS-g.firstObservedMS)/g.stepMS) + 1
		if expected > g.distinctBarPeriods {
			emptyPeriods = expected - g.distinctBarPeriods
		}
	}
	return DatasetGapSummary{
		DatasetID:         g.datasetID,
		Bar:               g.bar,
		SeriesCount:       len(g.lastBySeries),
		RealRows:          g.realRows,
		InternalGapRows:   g.internalGapRows,
		MaxConsecutiveGap: g.maxConsecutiveGap,
		SubjectsWithGaps:  len(g.subjectsWithGaps),
		EmptyGridPeriods:  emptyPeriods,
	}
}
