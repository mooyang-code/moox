package snapshot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
