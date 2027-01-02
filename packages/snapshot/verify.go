package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
)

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
// 供明文快照 VerifyDir 与加密终审内层自检 VerifyEncryptedFinalDir 共同调用。
func validateManifestSemantics(manifest Manifest) (map[string]FileDigest, error) {
	fromT, err := time.Parse(time.RFC3339, manifest.From)
	if err != nil {
		return nil, fmt.Errorf("manifest.json 的 from %q 无效：%w", manifest.From, err)
	}
	toT, err := time.Parse(time.RFC3339, manifest.To)
	if err != nil {
		return nil, fmt.Errorf("manifest.json 的 to %q 无效：%w", manifest.To, err)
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
	for _, ds := range manifest.Datasets {
		f, ok := listed[ds.File]
		if !ok {
			return nil, fmt.Errorf("manifest.json 的数据集 (%s, %s) 引用文件 %s 未列入 files", ds.DatasetID, ds.Bar, ds.File)
		}
		if f.Rows != ds.Rows {
			return nil, fmt.Errorf("文件 %s 在 datasets 中行数=%d 与 files 中行数=%d 不一致", ds.File, ds.Rows, f.Rows)
		}
	}
	return listed, nil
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
		full := filepath.Join(dir, f.Path)
		actualSHA, actualBytes, actualRows, err := verifyParquetFile(full)
		if err != nil {
			return VerifyResult{}, fmt.Errorf("校验文件 %s 失败：%w", f.Path, err)
		}
		if actualBytes != f.Bytes {
			return VerifyResult{}, fmt.Errorf("文件 %s 大小不符：期望 %d 字节，实际 %d 字节", f.Path, f.Bytes, actualBytes)
		}
		if !strings.EqualFold(actualSHA, f.SHA256) {
			return VerifyResult{}, fmt.Errorf("文件 %s SHA-256 校验失败：期望 %s，实际 %s", f.Path, f.SHA256, actualSHA)
		}
		if actualRows != f.Rows {
			return VerifyResult{}, fmt.Errorf("文件 %s 行数不符：期望 %d，实际 %d", f.Path, f.Rows, actualRows)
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

func verifyParquetFile(path string) (shaHex string, size int64, rows int64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", 0, 0, err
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
