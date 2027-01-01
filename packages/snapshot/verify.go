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
	Dir           string `json:"dir"`
	SchemaVersion int    `json:"schema_version"`
	SpaceID       string `json:"space_id"`
	Sealed        bool   `json:"sealed"`
	SealID        string `json:"seal_id,omitempty"`
	From          string `json:"from"`
	To            string `json:"to"`
	FilesVerified int    `json:"files_verified"`
	TotalRows     int64  `json:"total_rows"`
	TotalBytes    int64  `json:"total_bytes"`
}

// VerifyDir 校验快照目录的 manifest.json、核心文件集合、逐文件 SHA-256、字节数与 Parquet 行数。
func VerifyDir(dir string) (VerifyResult, error) {
	manifest, err := ReadManifest(dir)
	if err != nil {
		return VerifyResult{}, err
	}
	fromT, err := time.Parse(time.RFC3339, manifest.From)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("manifest.json 的 from %q 无效：%w", manifest.From, err)
	}
	toT, err := time.Parse(time.RFC3339, manifest.To)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("manifest.json 的 to %q 无效：%w", manifest.To, err)
	}
	if !toT.After(fromT) {
		return VerifyResult{}, fmt.Errorf("manifest.json 的 to(%s) 必须晚于 from(%s)", manifest.To, manifest.From)
	}
	if manifest.Sealed {
		if strings.TrimSpace(manifest.SealFrom) == "" {
			return VerifyResult{}, errors.New("封存快照 manifest.json 缺少 seal_from")
		}
		sealT, err := time.Parse(time.RFC3339, manifest.SealFrom)
		if err != nil {
			return VerifyResult{}, fmt.Errorf("封存快照 manifest.json 的 seal_from %q 无效：%w", manifest.SealFrom, err)
		}
		if sealT.UTC().Format(time.RFC3339) != manifest.SealFrom {
			return VerifyResult{}, fmt.Errorf("封存快照 manifest.json 的 seal_from %q 须为规范 UTC RFC3339 格式", manifest.SealFrom)
		}
		if manifest.SealFrom != manifest.From {
			return VerifyResult{}, fmt.Errorf("封存快照 manifest.json 的 seal_from(%s) 须与 from(%s) 一致", manifest.SealFrom, manifest.From)
		}
		if strings.TrimSpace(manifest.SealID) == "" {
			return VerifyResult{}, errors.New("封存快照 manifest.json 缺少 seal_id")
		}
		wantSealID := ComputeSealID(manifest.SpaceID, manifest.SealFrom)
		if manifest.SealID != wantSealID {
			return VerifyResult{}, fmt.Errorf("封存快照 seal_id 不匹配：期望 %s，实际 %s", wantSealID, manifest.SealID)
		}
	} else {
		if strings.TrimSpace(manifest.SealID) != "" {
			return VerifyResult{}, fmt.Errorf("非封存快照 manifest.json 不得携带 seal_id（实际 %q）", manifest.SealID)
		}
		if strings.TrimSpace(manifest.SealFrom) != "" {
			sealT, err := time.Parse(time.RFC3339, manifest.SealFrom)
			if err != nil || sealT.UTC().Format(time.RFC3339) != manifest.SealFrom {
				return VerifyResult{}, fmt.Errorf("manifest.json 的 seal_from %q 须为规范 UTC RFC3339 格式", manifest.SealFrom)
			}
			if manifest.SealFrom != manifest.To {
				return VerifyResult{}, fmt.Errorf("研究快照 manifest.json 的 seal_from(%s) 须与 to(%s) 一致", manifest.SealFrom, manifest.To)
			}
		}
	}
	if strings.TrimSpace(manifest.ContentSHA256) == "" {
		return VerifyResult{}, errors.New("manifest.json 缺少 content_sha256")
	}
	wantContent := ComputeContentSHA256(manifest.Files)
	if !strings.EqualFold(manifest.ContentSHA256, wantContent) {
		return VerifyResult{}, fmt.Errorf("manifest.json 的 content_sha256 不匹配：期望 %s，实际 %s", wantContent, manifest.ContentSHA256)
	}

	listed := make(map[string]FileDigest, len(manifest.Files))
	for _, f := range manifest.Files {
		if f.Path == "" || filepath.Base(f.Path) != f.Path || strings.ContainsAny(f.Path, `/\`) {
			return VerifyResult{}, fmt.Errorf("manifest.json 包含非法文件路径 %q", f.Path)
		}
		if _, dup := listed[f.Path]; dup {
			return VerifyResult{}, fmt.Errorf("manifest.json 重复列出文件 %q", f.Path)
		}
		listed[f.Path] = f
	}
	for _, reqFile := range []string{UniverseFileName, TradableFileName, TagsPITFileName} {
		if _, ok := listed[reqFile]; !ok {
			return VerifyResult{}, fmt.Errorf("manifest.json 缺少核心文件 %s", reqFile)
		}
	}
	for _, ds := range manifest.Datasets {
		f, ok := listed[ds.File]
		if !ok {
			return VerifyResult{}, fmt.Errorf("manifest.json 的数据集 (%s, %s) 引用文件 %s 未列入 files", ds.DatasetID, ds.Bar, ds.File)
		}
		if f.Rows != ds.Rows {
			return VerifyResult{}, fmt.Errorf("文件 %s 在 datasets 中行数=%d 与 files 中行数=%d 不一致", ds.File, ds.Rows, f.Rows)
		}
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
		Sealed:        manifest.Sealed,
		SealID:        manifest.SealID,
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
