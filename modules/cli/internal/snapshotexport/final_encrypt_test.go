package snapshotexport

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/snapshot"
)

func TestExportFinalEncryptZeroPlaintextAndRoundTrip(t *testing.T) {
	archRoot := t.TempDir()
	dsDir := filepath.Join(archRoot, "crypto", "bars", "swap_1h")
	require.NoError(t, os.MkdirAll(filepath.Join(dsDir, "2025"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "swap_1h",
		"frequency": "1h",
		"dataset": {"alignment": "utc", "subject_tags": ["binance_swap"], "attributes": {"market_type": "swap"}},
		"columns": [
			{"name": "open", "type": "double"},
			{"name": "close", "type": "double"},
			{"name": "volume", "type": "double"}
		]
	}`), 0o644))

	// 写入跨越 final_from（2025-01-02T00:00:00Z）前后共 20 行，并把 MaxChunkRows 设为 3 以强制触发多趟加密外排归并。
	var csvBuilder strings.Builder
	csvBuilder.WriteString("data_time,subject_id,series_tag,open,close,volume\n")
	t0 := time.Date(2025, 1, 1, 18, 0, 0, 0, time.UTC)
	for i := 0; i < 12; i++ {
		ts := t0.Add(time.Duration(i) * time.Hour).Format(time.RFC3339)
		csvBuilder.WriteString(ts + ",BTC-USDT,swap,50000,50100,1000\n")
		csvBuilder.WriteString(ts + ",SECRET-FINAL-COIN,swap,10,11,50\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "2025", "202501.csv"), []byte(csvBuilder.String()), 0o644))

	finalFrom := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	passphrase := []byte("m2b-strong-test-passphrase-!@#")

	// 1. 先导出一次未加密基线用于明文 SHA-256 对照。
	plainResearch := filepath.Join(t.TempDir(), "res_plain")
	plainFinal := filepath.Join(t.TempDir(), "final_plain")
	plainRes, err := Export(context.Background(), Options{
		SpaceID:       "crypto",
		MooXTag:       "v1.2.3",
		MooXCommitSHA: "abcdef1",
		ArchiveDir:    archRoot,
		FinalFrom:     &finalFrom,
		ResearchDir:   plainResearch,
		FinalDir:      plainFinal,
		MaxChunkRows:  3,
		MaxMergeFanIn: 2,
	})
	require.NoError(t, err)

	// 2. 连续两次加密导出（同一输入、同一口令）：
	//    - 研究段明文必须逐字节相同；
	//    - 两次加密终审段必须生成不同随机盐与不同密文；
	//    - 终审目录内绝无明文 .parquet 或 manifest.json，且 final_envelope.json 不含标的/数据集名；
	//    - 解密还原后与未加密基线的明文 ContentSHA256 逐位一致。
	encResearch1 := filepath.Join(t.TempDir(), "res_enc_1")
	encFinal1 := filepath.Join(t.TempDir(), "final_enc_1")
	encRes1, err := Export(context.Background(), Options{
		SpaceID:         "crypto",
		MooXTag:         "v1.2.3",
		MooXCommitSHA:   "abcdef1",
		ArchiveDir:      archRoot,
		FinalFrom:       &finalFrom,
		ResearchDir:     encResearch1,
		FinalDir:        encFinal1,
		FinalEncrypt:    true,
		FinalPassphrase: passphrase,
		MaxChunkRows:    3,
		MaxMergeFanIn:   2,
	})
	require.NoError(t, err)
	require.True(t, encRes1.Final.Encrypted)
	require.Equal(t, plainRes.Research.ContentSHA256, encRes1.Research.ContentSHA256)
	require.Equal(t, plainRes.Final.FinalID, encRes1.Final.FinalID)
	require.Equal(t, plainRes.Final.ContentSHA256, encRes1.Final.ContentSHA256)

	encResearch2 := filepath.Join(t.TempDir(), "res_enc_2")
	encFinal2 := filepath.Join(t.TempDir(), "final_enc_2")
	encRes2, err := Export(context.Background(), Options{
		SpaceID:         "crypto",
		MooXTag:         "v1.2.3",
		MooXCommitSHA:   "abcdef1",
		ArchiveDir:      archRoot,
		FinalFrom:       &finalFrom,
		ResearchDir:     encResearch2,
		FinalDir:        encFinal2,
		FinalEncrypt:    true,
		FinalPassphrase: passphrase,
		MaxChunkRows:    3,
		MaxMergeFanIn:   2,
	})
	require.NoError(t, err)
	require.Equal(t, encRes1.Research.ContentSHA256, encRes2.Research.ContentSHA256)
	require.Equal(t, encRes1.Final.FinalID, encRes2.Final.FinalID)
	require.NotEqual(t, encRes1.Final.CiphertextSHA256, encRes2.Final.CiphertextSHA256, "每次加密必须生成全新随机盐与随机 nonce")

	env1, err := snapshot.ReadFinalEnvelope(encFinal1)
	require.NoError(t, err)
	env2, err := snapshot.ReadFinalEnvelope(encFinal2)
	require.NoError(t, err)
	require.NotEqual(t, env1.KDF.SaltB64, env2.KDF.SaltB64, "两次加密禁止复用盐值")

	// 核验终审目录无明文残留，且外层明文信封不泄露任何标的/数据集/行情信息。
	entries, err := os.ReadDir(encFinal1)
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		require.False(t, strings.HasSuffix(name, ".parquet"), "加密终审目录不得含明文 Parquet：%s", name)
		require.NotEqual(t, snapshot.ManifestFileName, name, "加密终审目录不得含明文 manifest.json")
	}
	envRaw, err := os.ReadFile(filepath.Join(encFinal1, snapshot.FinalEnvelopeFileName))
	require.NoError(t, err)
	require.NotContains(t, string(envRaw), "SECRET-FINAL-COIN")
	require.NotContains(t, string(envRaw), "BTC-USDT")
	require.NotContains(t, string(envRaw), "swap_1h")
	require.NotContains(t, string(envRaw), plainRes.Final.FinalID, "外层信封不得泄露确定性 final_id")
	var envMap map[string]any
	require.NoError(t, json.Unmarshal(envRaw, &envMap))
	require.Equal(t, env1.EnvelopeID, envMap["envelope_id"])
	require.NotEqual(t, env1.EnvelopeID, env2.EnvelopeID, "两次导出必须生成全新随机 envelope_id")
	_, hasFinalID := envMap["final_id"]
	require.False(t, hasFinalID)

	// 3. 免口令 VerifyDir 校验外层信封与密文 SHA-256 通过（不暴露确定性 final_id，仅返回随机 envelope_id）。
	vOuter, err := snapshot.VerifyDir(encFinal1)
	require.NoError(t, err)
	require.True(t, vOuter.Final)
	require.True(t, vOuter.Encrypted)
	require.Equal(t, env1.EnvelopeID, vOuter.EnvelopeID)
	require.Empty(t, vOuter.FinalID)

	// 4. 正确口令纯内存核验与完整解密还原均通过，且还原明文与未加密导出逐位一致。
	vMem, err := snapshot.VerifyEncryptedFinalDir(encFinal1, passphrase)
	require.NoError(t, err)
	require.Equal(t, plainRes.Final.TotalRows, vMem.TotalRows)

	decryptedDir := filepath.Join(t.TempDir(), "decrypted_plain")
	vDec, err := snapshot.DecryptFinalDir(encFinal1, passphrase, decryptedDir)
	require.NoError(t, err)
	require.Equal(t, plainRes.Final.FinalID, vDec.FinalID)
	mPlain, err := snapshot.ReadManifest(plainFinal)
	require.NoError(t, err)
	mDec, err := snapshot.ReadManifest(decryptedDir)
	require.NoError(t, err)
	require.Equal(t, mPlain.ContentSHA256, mDec.ContentSHA256)
	require.Equal(t, mPlain.Files, mDec.Files)

	// 5. 错误口令 -> fail-closed 拒绝。
	_, err = snapshot.VerifyEncryptedFinalDir(encFinal1, []byte("wrong-passphrase"))
	require.Error(t, err)
	_, err = snapshot.DecryptFinalDir(encFinal1, []byte("wrong-passphrase"), filepath.Join(t.TempDir(), "bad_out"))
	require.Error(t, err)

	// 6. 篡改任意密文字节 -> 免口令 VerifyDir 与带口令解密均 fail-closed 拒绝。
	blobPath := filepath.Join(encFinal1, "blob_0001.enc")
	blobBytes, err := os.ReadFile(blobPath)
	require.NoError(t, err)
	blobBytes[len(blobBytes)-1] ^= 0x80
	require.NoError(t, os.WriteFile(blobPath, blobBytes, 0o600))
	_, err = snapshot.VerifyDir(encFinal1)
	require.Error(t, err)
	_, err = snapshot.VerifyEncryptedFinalDir(encFinal1, passphrase)
	require.Error(t, err)

	// 7. 缺少终审模式或空口令参数校验拒绝。
	require.Error(t, ValidateOptions(Options{
		SpaceID:      "crypto",
		OutputDir:    filepath.Join(t.TempDir(), "single"),
		FinalEncrypt: true,
	}))
	require.Error(t, ValidateOptions(Options{
		SpaceID:      "crypto",
		FinalFrom:    &finalFrom,
		ResearchDir:  filepath.Join(t.TempDir(), "r"),
		FinalDir:     filepath.Join(t.TempDir(), "f"),
		FinalEncrypt: true,
	}))
}

// TestEncryptedSpillTruncationFailsClosed 回归 I1：加密外排分片在分块边界处被截断时，
// mergeEncryptedRuns 必须明确报错，绝不得静默丢行返回 err=nil。
func TestEncryptedSpillTruncationFailsClosed(t *testing.T) {
	key, err := snapshot.NewRandomKey()
	require.NoError(t, err)
	defer snapshot.ZeroBytes(key)

	cols := []snapshot.ColumnSchema{{Name: "close", Type: snapshot.ColumnTypeDouble}}
	spillPath := filepath.Join(t.TempDir(), "run_000000.enc")
	ew, err := createEncryptedSpillWriter(spillPath, key, filepath.Base(spillPath), cols)
	require.NoError(t, err)

	const totalRows = 3000
	baseTS := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i := 0; i < totalRows; i++ {
		require.NoError(t, ew.WriteRow(snapshot.BarRow{
			BarStart:  baseTS + int64(i)*3600_000,
			SubjectID: "BTC-USDT",
			SeriesTag: "swap",
			Values:    []snapshot.BarValue{{Float: 50000 + float64(i)}},
		}))
	}
	require.NoError(t, ew.Close())

	// 在第一个加密分块末尾精确截断，模拟磁盘写断或分片截断。
	raw, err := os.ReadFile(spillPath)
	require.NoError(t, err)
	const headerLen = 8 + 4 + 12
	firstChunkCTLen := int(uint32(raw[headerLen+1])<<24 | uint32(raw[headerLen+2])<<16 | uint32(raw[headerLen+3])<<8 | uint32(raw[headerLen+4]))
	boundary := headerLen + 5 + firstChunkCTLen
	require.Less(t, boundary, len(raw), "测试需要跨多个加密分片")
	require.NoError(t, os.WriteFile(spillPath, raw[:boundary], 0o600))

	gotRows := 0
	mergeErr := mergeEncryptedRuns(context.Background(), []string{spillPath}, key, cols, func(snapshot.BarRow) error {
		gotRows++
		return nil
	})
	require.Error(t, mergeErr, "分块边界截断必须触发错误，不能静默丢行（已读 %d/%d 行）", gotRows, totalRows)
}
