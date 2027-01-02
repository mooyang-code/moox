package snapshot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

func TestEncryptedBlobWriterReaderRoundTripAndFailClosed(t *testing.T) {
	key, err := NewRandomKey()
	require.NoError(t, err)
	defer ZeroBytes(key)

	envID, err := NewRandomEnvelopeID()
	require.NoError(t, err)

	// 覆盖空明文、精确整分块倍（4096）以及跨多分块明文。
	for _, tc := range []struct {
		name  string
		plain []byte
	}{
		{name: "empty", plain: []byte{}},
		{name: "exact_chunk", plain: bytes.Repeat([]byte("A"), 4096)},
		{name: "multi_chunk", plain: bytes.Repeat([]byte("MOOX-FINAL-DATA-0123456789ABCDEF!"), 4000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire1, wire2 bytes.Buffer
			w1, err := NewEncryptedBlobWriter(&wire1, key, envID, "blob_0001.enc", 4096)
			require.NoError(t, err)
			_, err = w1.Write(tc.plain)
			require.NoError(t, err)
			sum1, err := w1.Close()
			require.NoError(t, err)

			w2, err := NewEncryptedBlobWriter(&wire2, key, envID, "blob_0001.enc", 4096)
			require.NoError(t, err)
			_, err = w2.Write(tc.plain)
			require.NoError(t, err)
			sum2, err := w2.Close()
			require.NoError(t, err)

			// 每次加密必须使用全新随机 nonce，密文必不相同，明文 SHA-256 严格相同。
			require.Equal(t, sum1.PlainSHA256, sum2.PlainSHA256)
			require.Equal(t, int64(len(tc.plain)), sum1.PlainBytes)
			require.NotEqual(t, sum1.CipherSHA256, sum2.CipherSHA256)
			require.NotEqual(t, wire1.Bytes(), wire2.Bytes())

			rd, err := NewEncryptedBlobReader(bytes.NewReader(wire1.Bytes()), key, envID, "blob_0001.enc")
			require.NoError(t, err)
			got, err := io.ReadAll(rd)
			require.NoError(t, err)
			require.Equal(t, tc.plain, got)
		})
	}

	// 多分块密文做完整攻击矩阵验证。
	plain := bytes.Repeat([]byte("MOOX-FINAL-DATA-0123456789ABCDEF!"), 4000)
	var wireBuf bytes.Buffer
	w, err := NewEncryptedBlobWriter(&wireBuf, key, envID, "blob_0001.enc", 4096)
	require.NoError(t, err)
	_, err = w.Write(plain)
	require.NoError(t, err)
	_, err = w.Close()
	require.NoError(t, err)
	wire := wireBuf.Bytes()

	// 1. 篡改任意密文字节 -> fail-closed。
	tampered := append([]byte(nil), wire...)
	tampered[len(tampered)/2] ^= 0x01
	rdBad, err := NewEncryptedBlobReader(bytes.NewReader(tampered), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdBad)
	require.Error(t, err)

	// 2. 篡改文件头中的 chunkBytes 字段（完整 24 字节头已绑定进 AAD） -> fail-closed。
	hdrTampered := append([]byte(nil), wire...)
	binary.BigEndian.PutUint32(hdrTampered[len(finalBlobMagic):len(finalBlobMagic)+4], 8192)
	rdHdr, err := NewEncryptedBlobReader(bytes.NewReader(hdrTampered), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdHdr)
	require.Error(t, err)

	// 3. 在精确分块边界处截断 -> 必须返回 io.ErrUnexpectedEOF 且绝不能匹配 io.EOF（回归 I1）！
	firstChunkCTLen := int(binary.BigEndian.Uint32(wire[finalHeaderLen+1 : finalHeaderLen+5]))
	chunkBoundaryOffset := finalHeaderLen + 5 + firstChunkCTLen
	chunkTruncated := wire[:chunkBoundaryOffset]
	rdChunkTrunc, err := NewEncryptedBlobReader(bytes.NewReader(chunkTruncated), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdChunkTrunc)
	require.Error(t, err)
	require.True(t, errors.Is(err, io.ErrUnexpectedEOF), "截断必须返回 io.ErrUnexpectedEOF，实际：%v", err)
	require.False(t, errors.Is(err, io.EOF), "截断绝不能包装 io.EOF 导致外排读取误判正常结束")

	// 4. 调换相邻分块顺序 / 重复分块 -> fail-closed（chunkIdx 已纳入 nonce 与 AAD）。
	secondStart := chunkBoundaryOffset
	secondCTLen := int(binary.BigEndian.Uint32(wire[secondStart+1 : secondStart+5]))
	secondEnd := secondStart + 5 + secondCTLen
	swapped := append([]byte(nil), wire[:finalHeaderLen]...)
	swapped = append(swapped, wire[secondStart:secondEnd]...)
	swapped = append(swapped, wire[finalHeaderLen:chunkBoundaryOffset]...)
	swapped = append(swapped, wire[secondEnd:]...)
	rdSwapChunks, err := NewEncryptedBlobReader(bytes.NewReader(swapped), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdSwapChunks)
	require.Error(t, err)

	duplicated := append([]byte(nil), wire[:chunkBoundaryOffset]...)
	duplicated = append(duplicated, wire[finalHeaderLen:chunkBoundaryOffset]...)
	duplicated = append(duplicated, wire[secondStart:]...)
	rdDupChunks, err := NewEncryptedBlobReader(bytes.NewReader(duplicated), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdDupChunks)
	require.Error(t, err)

	// 5. 末尾追加未认证字节 -> fail-closed。
	appended := append(append([]byte(nil), wire...), 0xFF)
	rdApp, err := NewEncryptedBlobReader(bytes.NewReader(appended), key, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdApp)
	require.Error(t, err)

	// 6. 跨 blob 名调包（AAD 绑定 blobName） -> fail-closed。
	rdSwapName, err := NewEncryptedBlobReader(bytes.NewReader(wire), key, envID, "blob_0002.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdSwapName)
	require.Error(t, err)

	// 7. 错误密钥 -> fail-closed。
	wrongKey, err := NewRandomKey()
	require.NoError(t, err)
	rdWrong, err := NewEncryptedBlobReader(bytes.NewReader(wire), wrongKey, envID, "blob_0001.enc")
	require.NoError(t, err)
	_, err = io.ReadAll(rdWrong)
	require.Error(t, err)

	// 8. 底层写入报错后 Close 必须返回错误，不得静默关闭。
	failW := &failingWriter{failAfter: 100}
	ewFail, err := NewEncryptedBlobWriter(failW, key, envID, "blob_fail.enc", 4096)
	require.NoError(t, err)
	_, writeErr := ewFail.Write(bytes.Repeat([]byte("X"), 5000))
	require.Error(t, writeErr)
	_, closeErr := ewFail.Close()
	require.Error(t, closeErr)
}

type failingWriter struct {
	written   int
	failAfter int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.written+len(p) > f.failAfter {
		return 0, errors.New("injected disk full")
	}
	f.written += len(p)
	return len(p), nil
}

func TestReadFinalEnvelopeRejectsLeakTamperTrailingAndSymlink(t *testing.T) {
	dir := t.TempDir()
	envID, err := NewRandomEnvelopeID()
	require.NoError(t, err)
	salt, err := NewRandomSalt()
	require.NoError(t, err)
	env := FinalEnvelope{
		SchemaVersion: SchemaVersion,
		Format:        FinalEncryptedFormat,
		EnvelopeID:    envID,
		KDF: FinalKDFParams{
			Name:    FinalKDFName,
			N:       DefaultScryptN,
			R:       DefaultScryptR,
			P:       DefaultScryptP,
			SaltB64: base64.StdEncoding.EncodeToString(salt),
		},
		Cipher:     FinalCipherName,
		ChunkBytes: DefaultFinalChunkBytes,
		Blobs: []EncryptedBlobDigest{
			{Name: FinalBlobIndexName, SHA256: strings.Repeat("a", 64), Bytes: 100},
		},
	}
	envPath := filepath.Join(dir, FinalEnvelopeFileName)
	require.NoError(t, WriteFinalEnvelope(envPath, env, 0o600))
	raw, err := os.ReadFile(envPath)
	require.NoError(t, err)
	// 外层信封 JSON 键集合严格受控，不含行情、标的、时间范围或可枚举的确定性 final_id。
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	for _, forbidden := range []string{"space_id", "final_id", "final_from", "from", "to", "datasets", "files", "tag_pit_status"} {
		_, exists := m[forbidden]
		require.False(t, exists, "外层信封不得泄露 %s", forbidden)
	}
	parsed, err := ReadFinalEnvelope(dir)
	require.NoError(t, err)
	require.Equal(t, envID, parsed.EnvelopeID)

	// 1. 拒绝尾部追加 JSON 内容。
	require.NoError(t, os.WriteFile(envPath, append(append([]byte(nil), raw...), []byte("\n{\"extra\":1}\n")...), 0o600))
	_, err = ReadFinalEnvelope(dir)
	require.ErrorContains(t, err, "非法附加内容")

	// 2. 拒绝超过内存上限的 scrypt 参数（即使仅调用 ReadFinalEnvelope）。
	badEnv := env
	badEnv.KDF.N = 1 << 20
	badEnv.KDF.R = 64 // 8 GiB > 512 MiB
	require.NoError(t, WriteFinalEnvelope(envPath, badEnv, 0o600))
	_, err = ReadFinalEnvelope(dir)
	require.ErrorContains(t, err, "超出安全上限")

	// 3. 拒绝加密目录中混入符号链接（包含 final_envelope.json 自身为符号链接与 blob 为符号链接两种情况）。
	require.NoError(t, WriteFinalEnvelope(envPath, env, 0o600))
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("outside"), 0o600))
	require.NoError(t, os.Symlink(outsideFile, filepath.Join(dir, FinalBlobIndexName)))
	_, err = VerifyDir(dir)
	require.ErrorContains(t, err, "符号链接")

	symEnvDir := t.TempDir()
	require.NoError(t, os.Symlink(envPath, filepath.Join(symEnvDir, FinalEnvelopeFileName)))
	_, err = ReadFinalEnvelope(symEnvDir)
	require.ErrorContains(t, err, "符号链接")

	// 4. DecryptFinalDirContext 拒绝输出目录位于源目录内部，且在已取消 ctx 下零明文残留。
	_, err = DecryptFinalDir(dir, []byte("passphrase-1234"), filepath.Join(dir, "nested_out"))
	require.ErrorContains(t, err, "位于其内部")

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	outParent := t.TempDir()
	_, err = DecryptFinalDirContext(cancelCtx, dir, []byte("passphrase-1234"), filepath.Join(outParent, "out"))
	require.ErrorIs(t, err, context.Canceled)
	leftovers, readErr := os.ReadDir(outParent)
	require.NoError(t, readErr)
	require.Empty(t, leftovers, "取消解密不得残留 .moox-decrypt-stage-* 明文目录")
}

func buildEncryptedFinalFixture(t *testing.T, passphrase []byte) (encDir, plainDir string, manifest Manifest) {
	t.Helper()
	encDir = t.TempDir()
	plainDir = t.TempDir()

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := t0.Add(2 * time.Hour) // 跳过 t1=01:00 测试 FillGaps
	tEnd := t0.Add(3 * time.Hour)

	cols := []ColumnSchema{
		{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "volume", Type: ColumnTypeDouble, Fill: panel.FillZero},
	}
	barRows := []BarRow{
		{BarStart: t0.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 50000}, {Float: 120}}},
		{BarStart: t0.UnixMilli(), SubjectID: "ETH-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 3000}, {Float: 80}}},
		{BarStart: t2.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 50500}, {Float: 150}}},
		{BarStart: t2.UnixMilli(), SubjectID: "ETH-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 3050}, {Float: 90}}},
	}
	uniRows := []UniverseRow{
		{SubjectID: "BTC-USDT", Market: "swap", ListedAt: ptrInt64(t0.UnixMilli()), FirstBarStart: ptrInt64(t0.UnixMilli())},
		{SubjectID: "ETH-USDT", Market: "swap", ListedAt: ptrInt64(t0.UnixMilli()), FirstBarStart: ptrInt64(t0.UnixMilli())},
	}
	tradRows := []TradableRow{
		{Market: "swap", SubjectID: "BTC-USDT", EffectiveFrom: t0.UnixMilli(), Tradable: true, MarketAvailable: true, TradingStatus: "trading", Source: "tag_history"},
		{Market: "swap", SubjectID: "ETH-USDT", EffectiveFrom: t0.UnixMilli(), Tradable: true, MarketAvailable: true, TradingStatus: "trading", Source: "tag_history"},
	}
	pitRows := []TagPITRow{
		{CID: 1, TagID: "binance_swap", EffectiveAt: t0.UnixMilli(), EventType: "anchor", Source: "derived", EvidenceHash: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		{CID: 2, TagID: "binance_swap", SubjectID: "BTC-USDT", EffectiveAt: t0.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}

	// 1. 先写出明文对照目录。
	bwPlain, err := NewBarsWriter(filepath.Join(plainDir, "bars_swap_1h.parquet"), cols, 0o600)
	require.NoError(t, err)
	for _, r := range barRows {
		require.NoError(t, bwPlain.WriteRow(r))
	}
	bd, err := bwPlain.Close()
	require.NoError(t, err)
	ud, err := WriteUniverse(filepath.Join(plainDir, UniverseFileName), uniRows, 0o600)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(plainDir, TradableFileName), tradRows, 0o600)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(plainDir, TagsPITFileName), pitRows, 0o600)
	require.NoError(t, err)

	files := []FileDigest{bd, ud, td, pd}
	finalFrom := t0.Format(time.RFC3339)
	finalID := ComputeFinalID("crypto", finalFrom)
	manifest = Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "abcdef0",
		SpaceID:       "crypto",
		Final:         true,
		FinalID:       finalID,
		FinalFrom:     finalFrom,
		ContentSHA256: ComputeContentSHA256(files),
		From:          finalFrom,
		To:            tEnd.Format(time.RFC3339),
		Datasets: []DatasetManifest{{
			DatasetID:      "swap",
			Bar:            "1h",
			File:           bd.Path,
			MarketType:     "swap",
			Alignment:      "epoch_utc",
			SubjectTags:    []string{"binance_swap"},
			HasCloseColumn: true,
			Columns:        cols,
			Rows:           bd.Rows,
			FirstBarStart:  t0.Format(time.RFC3339),
			LastBarStart:   t2.Format(time.RFC3339),
		}},
		TagPITStatus: EvaluateTagPITStatus([]string{"binance_swap"}, pitRows, t0.UnixMilli(), true),
		Files:        files,
	}
	require.NoError(t, WriteManifest(filepath.Join(plainDir, ManifestFileName), manifest, 0o600))
	_, err = VerifyDir(plainDir)
	require.NoError(t, err)

	// 2. 用合法低成本 scrypt 参数（N=16384）加密所有文件写出加密终审目录。
	envID, err := NewRandomEnvelopeID()
	require.NoError(t, err)
	salt, err := NewRandomSalt()
	require.NoError(t, err)
	const testScryptN = 16384
	key, err := DeriveFinalKey(passphrase, salt, testScryptN, DefaultScryptR, DefaultScryptP)
	require.NoError(t, err)
	defer ZeroBytes(key)

	var blobs []EncryptedBlobDigest
	var entries []EncryptedBlobEntry
	logicalNames := []string{ManifestFileName, bd.Path, UniverseFileName, TradableFileName, TagsPITFileName}
	for i, logical := range logicalNames {
		blobName := fmt.Sprintf("blob_%04d.enc", i+1)
		raw, err := os.ReadFile(filepath.Join(plainDir, logical))
		require.NoError(t, err)
		ew, err := CreateEncryptedBlobFile(filepath.Join(encDir, blobName), key, envID, blobName, DefaultFinalChunkBytes, 0o600)
		require.NoError(t, err)
		_, err = ew.Write(raw)
		require.NoError(t, err)
		sum, err := ew.Close()
		require.NoError(t, err)
		blobs = append(blobs, EncryptedBlobDigest{Name: sum.BlobName, SHA256: sum.CipherSHA256, Bytes: sum.CipherBytes})
		entries = append(entries, EncryptedBlobEntry{BlobName: sum.BlobName, LogicalPath: logical, PlainSHA256: sum.PlainSHA256, PlainBytes: sum.PlainBytes})
	}

	idxRaw, err := json.Marshal(EncryptedBlobIndex{
		SchemaVersion: SchemaVersion,
		EnvelopeID:    envID,
		FinalID:       finalID,
		Entries:       entries,
	})
	require.NoError(t, err)
	ewIdx, err := CreateEncryptedBlobFile(filepath.Join(encDir, FinalBlobIndexName), key, envID, FinalBlobIndexName, DefaultFinalChunkBytes, 0o600)
	require.NoError(t, err)
	_, err = ewIdx.Write(idxRaw)
	require.NoError(t, err)
	idxSum, err := ewIdx.Close()
	require.NoError(t, err)
	blobs = append(blobs, EncryptedBlobDigest{Name: idxSum.BlobName, SHA256: idxSum.CipherSHA256, Bytes: idxSum.CipherBytes})

	env := FinalEnvelope{
		SchemaVersion: SchemaVersion,
		Format:        FinalEncryptedFormat,
		EnvelopeID:    envID,
		KDF: FinalKDFParams{
			Name:    FinalKDFName,
			N:       testScryptN,
			R:       DefaultScryptR,
			P:       DefaultScryptP,
			SaltB64: base64.StdEncoding.EncodeToString(salt),
		},
		Cipher:     FinalCipherName,
		ChunkBytes: DefaultFinalChunkBytes,
		Blobs:      blobs,
	}
	require.NoError(t, WriteFinalEnvelope(filepath.Join(encDir, FinalEnvelopeFileName), env, 0o600))
	return encDir, plainDir, manifest
}

func TestFinalArchiveReaderZeroPlaintextDiskIOPanelParityAndCloseZeroing(t *testing.T) {
	passphrase := []byte("final-reader-test-passphrase-2026")
	encDir, plainDir, wantManifest := buildEncryptedFinalFixture(t, passphrase)

	// 锁定 encDir 为只读并把 TMPDIR 指向独立空目录，确认全过程零磁盘明文临时文件写入。
	emptyTmp := t.TempDir()
	t.Setenv("TMPDIR", emptyTmp)
	require.NoError(t, os.Chmod(encDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(encDir, 0o700) })

	reader, err := OpenEncryptedFinalReader(encDir, passphrase)
	require.NoError(t, err)
	defer reader.Close()

	// 1. Manifest 返回深拷贝，外部修改不得污染内部清单。
	gotManifest := reader.Manifest()
	require.Equal(t, wantManifest.FinalID, gotManifest.FinalID)
	require.Equal(t, wantManifest.ContentSHA256, gotManifest.ContentSHA256)
	gotManifest.Datasets[0].DatasetID = "tampered"
	gotManifest.TagPITStatus["injected"] = TagPITStatus{PointInTimeComplete: true}
	require.Equal(t, "swap", reader.Manifest().Datasets[0].DatasetID)
	require.NotContains(t, reader.Manifest().TagPITStatus, "injected")

	// 2. ReadFile 返回独立拷贝，修改返回切片不得污染内部缓冲。
	wantUniRaw, err := os.ReadFile(filepath.Join(plainDir, UniverseFileName))
	require.NoError(t, err)
	gotUniRaw1, err := reader.ReadFile(UniverseFileName)
	require.NoError(t, err)
	require.Equal(t, wantUniRaw, gotUniRaw1)
	for i := range gotUniRaw1 {
		gotUniRaw1[i] ^= 0xff
	}
	gotUniRaw2, err := reader.ReadFile(UniverseFileName)
	require.NoError(t, err)
	require.Equal(t, wantUniRaw, gotUniRaw2)

	_, err = reader.ReadFile(ManifestFileName)
	require.NoError(t, err)
	_, err = reader.ReadFile("../secret")
	require.Error(t, err)
	_, err = reader.ReadFile("not_found.parquet")
	require.Error(t, err)

	// 3. OpenParquet 直接基于内存打开 Parquet，并拒绝非 Parquet 或未登记路径。
	pf, size, err := reader.OpenParquet(UniverseFileName)
	require.NoError(t, err)
	require.Equal(t, int64(len(wantUniRaw)), size)
	require.Equal(t, int64(2), pf.NumRows())
	uniReader := parquet.NewGenericReader[UniverseRow](pf)
	buf := make([]UniverseRow, 2)
	n, err := uniReader.Read(buf)
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.Equal(t, 2, n)
	require.Equal(t, "BTC-USDT", buf[0].SubjectID)
	require.NoError(t, uniReader.Close())

	_, _, err = reader.OpenParquet(ManifestFileName)
	require.ErrorContains(t, err, "非法 Parquet")
	_, _, err = reader.OpenParquet("unknown.parquet")
	require.ErrorContains(t, err, "不存在 Parquet")
	_, _, err = reader.OpenParquet("../bars_swap_1h.parquet")
	require.ErrorContains(t, err, "非法 Parquet")

	// 4. LoadDatasetPanel 与明文磁盘 LoadDatasetPanel 结果逐值一致。
	opts := PanelLoadOptions{
		Columns:  []string{"close", "volume", panel.FilledColumn},
		Pad:      2,
		FillGaps: true,
	}
	plainPanel, err := LoadDatasetPanel(plainDir, "swap", "1h", opts)
	require.NoError(t, err)
	memPanel, err := reader.LoadDatasetPanel("swap", "1h", opts)
	require.NoError(t, err)
	require.Equal(t, plainPanel.Times, memPanel.Times)
	require.Equal(t, plainPanel.Dataset, memPanel.Dataset)
	require.Equal(t, plainPanel.Built.Panel.Series(), memPanel.Built.Panel.Series())
	require.Len(t, memPanel.Times, 3)
	pad := plainPanel.Built.Pad
	for s := 0; s < len(plainPanel.Built.Panel.Series()); s++ {
		for ti := 0; ti < len(plainPanel.Times); ti++ {
			require.Equal(t, plainPanel.Built.IsReal(s, ti), memPanel.Built.IsReal(s, ti))
			require.Equal(t, plainPanel.Built.Panel.Present(s, pad+ti), memPanel.Built.Panel.Present(s, pad+ti))
			for c := 0; c < len(opts.Columns); c++ {
				wantV := plainPanel.Built.Panel.Value(c, s, pad+ti)
				gotV := memPanel.Built.Panel.Value(c, s, pad+ti)
				if math.IsNaN(wantV) {
					require.True(t, math.IsNaN(gotV))
				} else {
					require.Equal(t, wantV, gotV)
				}
			}
		}
		// 确认内部缺口 ti=1 在内存中按 manifest 的 fill 规则正确填充。
		require.True(t, memPanel.Built.IsReal(s, 0))
		require.False(t, memPanel.Built.IsReal(s, 1))
		require.True(t, memPanel.Built.Panel.Present(s, pad+1))
		require.True(t, memPanel.Built.IsReal(s, 2))
	}

	// 5. 多协程并发只读访问无竞态。
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = reader.Manifest()
			b, rerr := reader.ReadFile(TagsPITFileName)
			require.NoError(t, rerr)
			require.NotEmpty(t, b)
			_, _, perr := reader.OpenParquet("bars_swap_1h.parquet")
			require.NoError(t, perr)
			_, lerr := reader.LoadDatasetPanel("swap", "1h", opts)
			require.NoError(t, lerr)
		}()
	}
	wg.Wait()

	// 确认 TMPDIR 零临时文件落盘。
	tmpEntries, err := os.ReadDir(emptyTmp)
	require.NoError(t, err)
	require.Empty(t, tmpEntries, "内存终审读取不得在磁盘创建任何临时文件")

	// 6. Close 原地清零全部内存明文缓冲，且幂等安全；关闭后所有读取（含已打开的 *parquet.File 懒读页）均返回已关闭错误。
	pfAfterClose, _, err := reader.OpenParquet(UniverseFileName)
	require.NoError(t, err)
	pfBarsAfterClose, _, err := reader.OpenParquet("bars_swap_1h.parquet")
	require.NoError(t, err)

	captured := make([][]byte, 0, len(reader.files))
	for _, buf := range reader.files {
		captured = append(captured, buf)
	}
	require.NotEmpty(t, captured)

	reader.Close()
	reader.Close() // 幂等
	for idx, buf := range captured {
		for i, b := range buf {
			require.Zero(t, b, "Close 后第 %d 个内存缓冲偏移 %d 未清零", idx, i)
		}
	}
	require.Empty(t, reader.Manifest().SpaceID)
	_, err = reader.ReadFile(ManifestFileName)
	require.ErrorContains(t, err, "已关闭")
	_, _, err = reader.OpenParquet(UniverseFileName)
	require.ErrorContains(t, err, "已关闭")
	_, err = reader.LoadDatasetPanel("swap", "1h", opts)
	require.ErrorContains(t, err, "已关闭")

	// P0-1 回归：关闭后继续读取先前 OpenParquet 返回的 *parquet.File 必须明确报已关闭，绝不能读出清零字节。
	closedUniReader := parquet.NewGenericReader[UniverseRow](pfAfterClose)
	_, err = closedUniReader.Read(make([]UniverseRow, 2))
	require.Error(t, err)
	require.True(t, errors.Is(err, errFinalReaderClosed) || strings.Contains(err.Error(), "已关闭"), "实际错误：%v", err)
	_ = closedUniReader.Close()

	_, err = readBarsFromParquetFile(pfBarsAfterClose, "bars_swap_1h.parquet", nil, func(BarRow) error { return nil })
	require.Error(t, err)
	require.True(t, errors.Is(err, errFinalReaderClosed) || strings.Contains(err.Error(), "已关闭"), "实际错误：%v", err)
}

func TestFinalArchiveReaderOpenParquetConcurrentWithCloseNoRace(t *testing.T) {
	passphrase := []byte("concurrent-close-race-passphrase")
	encDir, _, _ := buildEncryptedFinalFixture(t, passphrase)

	for round := 0; round < 5; round++ {
		reader, err := OpenEncryptedFinalReader(encDir, passphrase)
		require.NoError(t, err)

		pfBars, _, err := reader.OpenParquet("bars_swap_1h.parquet")
		require.NoError(t, err)
		pfUni, _, err := reader.OpenParquet(UniverseFileName)
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for iter := 0; iter < 30; iter++ {
					if id%2 == 0 {
						var rows int
						_, rerr := readBarsFromParquetFile(pfBars, "bars_swap_1h.parquet", []string{"close"}, func(BarRow) error {
							rows++
							return nil
						})
						if rerr == nil {
							require.Equal(t, 4, rows)
						} else {
							require.True(t, errors.Is(rerr, errFinalReaderClosed) || strings.Contains(rerr.Error(), "已关闭"), "非预期错误：%v", rerr)
						}
					} else {
						if pf, _, oerr := reader.OpenParquet(UniverseFileName); oerr == nil {
							gr := parquet.NewGenericReader[UniverseRow](pf)
							buf := make([]UniverseRow, 2)
							n, rerr := gr.Read(buf)
							_ = gr.Close()
							if rerr == nil || errors.Is(rerr, io.EOF) {
								require.Equal(t, 2, n)
							} else {
								require.True(t, errors.Is(rerr, errFinalReaderClosed) || strings.Contains(rerr.Error(), "已关闭"), "非预期错误：%v", rerr)
							}
						} else {
							require.True(t, errors.Is(oerr, errFinalReaderClosed) || strings.Contains(oerr.Error(), "已关闭"), "非预期错误：%v", oerr)
						}
						gr2 := parquet.NewGenericReader[UniverseRow](pfUni)
						buf2 := make([]UniverseRow, 2)
						n2, rerr2 := gr2.Read(buf2)
						_ = gr2.Close()
						if rerr2 == nil || errors.Is(rerr2, io.EOF) {
							require.Equal(t, 2, n2)
						} else {
							require.True(t, errors.Is(rerr2, errFinalReaderClosed) || strings.Contains(rerr2.Error(), "已关闭"), "非预期错误：%v", rerr2)
						}
					}
				}
			}(i)
		}

		close(start)
		reader.Close()
		wg.Wait()
	}
}

func TestOpenEncryptedFinalReaderFailClosedAndNilReceiver(t *testing.T) {
	passphrase := []byte("fail-closed-test-passphrase")
	encDir, plainDir, _ := buildEncryptedFinalFixture(t, passphrase)

	// 1. 空参数与非加密目录。
	_, err := OpenEncryptedFinalReader("", passphrase)
	require.Error(t, err)
	_, err = OpenEncryptedFinalReader(encDir, nil)
	require.Error(t, err)
	_, err = OpenEncryptedFinalReader(plainDir, passphrase)
	require.ErrorContains(t, err, "不是加密终审")

	// 2. 错误口令 -> fail-closed。
	_, err = OpenEncryptedFinalReader(encDir, []byte("wrong-passphrase"))
	require.Error(t, err)

	// 3. 篡改任意密文块 1 字节 -> fail-closed。
	blobPath := filepath.Join(encDir, "blob_0001.enc")
	origBlob, err := os.ReadFile(blobPath)
	require.NoError(t, err)
	tampered := append([]byte(nil), origBlob...)
	tampered[len(tampered)-1] ^= 0x01
	require.NoError(t, os.WriteFile(blobPath, tampered, 0o600))
	_, err = OpenEncryptedFinalReader(encDir, passphrase)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(blobPath, origBlob, 0o600))

	// 4. 篡改索引密文块 1 字节 -> fail-closed。
	idxPath := filepath.Join(encDir, FinalBlobIndexName)
	origIdx, err := os.ReadFile(idxPath)
	require.NoError(t, err)
	tamperedIdx := append([]byte(nil), origIdx...)
	tamperedIdx[len(tamperedIdx)/2] ^= 0x02
	require.NoError(t, os.WriteFile(idxPath, tamperedIdx, 0o600))
	_, err = OpenEncryptedFinalReader(encDir, passphrase)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(idxPath, origIdx, 0o600))

	// 5. 混入未登记明文文件 -> fail-closed。
	extraPath := filepath.Join(encDir, "leak.parquet")
	require.NoError(t, os.WriteFile(extraPath, []byte("leak"), 0o600))
	_, err = OpenEncryptedFinalReader(encDir, passphrase)
	require.ErrorContains(t, err, "未登记文件")
	require.NoError(t, os.Remove(extraPath))

	// 6. ClipDirBefore 拒绝加密终审目录，VerifySubset 与 ReadManifestWithDigest 也拒绝加密终审目录。
	_, _, err = ReadManifestWithDigest(encDir)
	require.ErrorContains(t, err, "加密终审")
	_, err = VerifySubset(encDir, nil)
	require.ErrorContains(t, err, "加密终审")
	_, err = ClipDirBefore(context.Background(), encDir, filepath.Join(t.TempDir(), "out"), time.Date(2025, 1, 1, 1, 0, 0, 0, time.UTC))
	require.ErrorContains(t, err, "加密终审")

	// 6.5 恶意索引声明虚高 PlainBytes（大于密文长度）必须在预分配前被拦截防 OOM。
	badIdxDir := t.TempDir()
	envID, err := NewRandomEnvelopeID()
	require.NoError(t, err)
	salt, err := NewRandomSalt()
	require.NoError(t, err)
	key, err := DeriveFinalKey(passphrase, salt, 16384, DefaultScryptR, DefaultScryptP)
	require.NoError(t, err)
	defer ZeroBytes(key)
	ewData, err := CreateEncryptedBlobFile(filepath.Join(badIdxDir, "blob_0001.enc"), key, envID, "blob_0001.enc", DefaultFinalChunkBytes, 0o600)
	require.NoError(t, err)
	_, err = ewData.Write([]byte("tiny"))
	require.NoError(t, err)
	dataSum, err := ewData.Close()
	require.NoError(t, err)
	malIdxRaw, err := json.Marshal(EncryptedBlobIndex{
		SchemaVersion: SchemaVersion,
		EnvelopeID:    envID,
		FinalID:       ComputeFinalID("crypto", "2025-01-01T00:00:00Z"),
		Entries: []EncryptedBlobEntry{{
			BlobName:    "blob_0001.enc",
			LogicalPath: ManifestFileName,
			PlainSHA256: dataSum.PlainSHA256,
			PlainBytes:  1 << 50, // 恶意虚高声明
		}},
	})
	require.NoError(t, err)
	ewMalIdx, err := CreateEncryptedBlobFile(filepath.Join(badIdxDir, FinalBlobIndexName), key, envID, FinalBlobIndexName, DefaultFinalChunkBytes, 0o600)
	require.NoError(t, err)
	_, err = ewMalIdx.Write(malIdxRaw)
	require.NoError(t, err)
	malIdxSum, err := ewMalIdx.Close()
	require.NoError(t, err)
	require.NoError(t, WriteFinalEnvelope(filepath.Join(badIdxDir, FinalEnvelopeFileName), FinalEnvelope{
		SchemaVersion: SchemaVersion,
		Format:        FinalEncryptedFormat,
		EnvelopeID:    envID,
		KDF:           FinalKDFParams{Name: FinalKDFName, N: 16384, R: DefaultScryptR, P: DefaultScryptP, SaltB64: base64.StdEncoding.EncodeToString(salt)},
		Cipher:        FinalCipherName,
		ChunkBytes:    DefaultFinalChunkBytes,
		Blobs: []EncryptedBlobDigest{
			{Name: malIdxSum.BlobName, SHA256: malIdxSum.CipherSHA256, Bytes: malIdxSum.CipherBytes},
			{Name: dataSum.BlobName, SHA256: dataSum.CipherSHA256, Bytes: dataSum.CipherBytes},
		},
	}, 0o600))
	_, err = OpenEncryptedFinalReader(badIdxDir, passphrase)
	require.ErrorContains(t, err, "声明长度非法")

	// 6.6 EncryptedBlobReader.Close 提前退出时必须原地清零已解密的内部缓冲。
	var partialWire bytes.Buffer
	ewPart, err := NewEncryptedBlobWriter(&partialWire, key, envID, "blob_partial.enc", 1024)
	require.NoError(t, err)
	_, err = ewPart.Write(bytes.Repeat([]byte("SENSITIVE-PLAIN"), 200))
	require.NoError(t, err)
	_, err = ewPart.Close()
	require.NoError(t, err)
	rdPart, err := NewEncryptedBlobReader(bytes.NewReader(partialWire.Bytes()), key, envID, "blob_partial.enc")
	require.NoError(t, err)
	head := make([]byte, 8)
	_, err = io.ReadFull(rdPart, head)
	require.NoError(t, err)
	plainCap := rdPart.plain[:cap(rdPart.plain)]
	require.NoError(t, rdPart.Close())
	for i, b := range plainCap {
		require.Zero(t, b, "EncryptedBlobReader.Close 后内部明文缓冲偏移 %d 未清零", i)
	}

	// 7. nil 接收者安全防护。
	var nilReader *FinalArchiveReader
	require.Empty(t, nilReader.Manifest().SpaceID)
	_, err = nilReader.ReadFile(ManifestFileName)
	require.Error(t, err)
	_, _, err = nilReader.OpenParquet(UniverseFileName)
	require.Error(t, err)
	_, err = nilReader.LoadDatasetPanel("swap", "1h", PanelLoadOptions{Columns: []string{"close"}})
	require.Error(t, err)
	nilReader.Close()
}
