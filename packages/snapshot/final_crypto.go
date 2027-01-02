package snapshot

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/parquet-go/parquet-go"
	"golang.org/x/crypto/scrypt"
)

const (
	// FinalEnvelopeFileName 是加密终审目录内唯一的外层明文摘要文件名；
	// 仅包含随机 envelope_id、schema_version、KDF 参数与密文 SHA-256，不含任何行情、时间范围、数据集或标的名
	// （真正的确定性 final_id 仅存放在加密后的 blob_0000.enc 与内层 manifest.json 中，防止枚举反推 space_id 与 final_from）。
	// 注：目录内密文块数量等于「数据集数 + 4」（manifest、universe、tradable、tags_pit、index）且密文块大小近似反映数据量。
	FinalEnvelopeFileName = "final_envelope.json"
	// FinalEncryptedFormat 标识加密终审快照的格式协议版本。
	FinalEncryptedFormat = "moox-final-encrypted-v1"
	// FinalBlobIndexName 是加密后的逻辑文件清单块名称（明文永不落盘）。
	FinalBlobIndexName = "blob_0000.enc"
	// FinalCipherName 标识分块认证加密算法。
	FinalCipherName = "aes-256-gcm-chunked"
	// FinalKDFName 标识口令派生函数。
	FinalKDFName = "scrypt"

	// DefaultScryptN、DefaultScryptR、DefaultScryptP 是纯 Go scrypt 的默认参数（N=2^17，约 128 MiB 内存成本）。
	DefaultScryptN = 1 << 17
	DefaultScryptR = 8
	DefaultScryptP = 1

	// maxScryptMemoryBytes 限制解密时允许的 scrypt 内存申请上限（512 MiB），防止恶意信封触发 OOM。
	maxScryptMemoryBytes uint64 = 512 << 20

	// DefaultFinalChunkBytes 是每个 AES-256-GCM 密文块的明文上限（64 KiB）。
	DefaultFinalChunkBytes = 64 * 1024

	// maxFinalEnvelopeBytes 限制外层明文信封文件大小上限（16 MiB），防恶意超大文件触发 OOM。
	maxFinalEnvelopeBytes int64 = 16 * 1024 * 1024

	finalKeyLen           = 32
	finalSaltLen          = 32
	finalEnvelopeIDLen    = 16
	finalBaseNonceLen     = 12
	finalBlobMagic        = "MOOXENC1"
	finalHeaderLen        = len(finalBlobMagic) + 4 + finalBaseNonceLen
	minEncryptedBlobBytes = int64(finalHeaderLen) + 5 + 16
)

var errFinalReaderClosed = errors.New("加密终审读取器已关闭，禁止继续读取")

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// FinalKDFParams 记录外层信封中的 scrypt 派生参数（每次加密生成全新的随机盐）。
type FinalKDFParams struct {
	Name    string `json:"name"`
	N       int    `json:"n"`
	R       int    `json:"r"`
	P       int    `json:"p"`
	SaltB64 string `json:"salt_b64"`
}

// EncryptedBlobDigest 记录单个密文块的文件名、密文 SHA-256 与密文字节数。
type EncryptedBlobDigest struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// FinalEnvelope 是加密终审目录唯一的外层明文摘要文件结构（不含行情、数据集名、时间、标的名与确定性 final_id）。
type FinalEnvelope struct {
	SchemaVersion    int                   `json:"schema_version"`
	Format           string                `json:"format"`
	EnvelopeID       string                `json:"envelope_id"`
	KDF              FinalKDFParams        `json:"kdf"`
	Cipher           string                `json:"cipher"`
	ChunkBytes       int                   `json:"chunk_bytes"`
	CiphertextSHA256 string                `json:"ciphertext_sha256"`
	Blobs            []EncryptedBlobDigest `json:"blobs"`
}

// EncryptedBlobEntry 记录密文块与逻辑快照文件名及明文校验摘要的映射（仅存放在加密后的 blob_0000.enc 中）。
type EncryptedBlobEntry struct {
	BlobName    string `json:"blob_name"`
	LogicalPath string `json:"logical_path"`
	PlainSHA256 string `json:"plain_sha256"`
	PlainBytes  int64  `json:"plain_bytes"`
}

// EncryptedBlobIndex 是加密终审目录内部索引结构（仅以密文形式存储在 blob_0000.enc 中，包含真实确定性 final_id）。
type EncryptedBlobIndex struct {
	SchemaVersion int                  `json:"schema_version"`
	EnvelopeID    string               `json:"envelope_id"`
	FinalID       string               `json:"final_id"`
	Entries       []EncryptedBlobEntry `json:"entries"`
}

// EncryptedBlobSummary 汇总单次流式加密写出的明文与密文校验信息。
type EncryptedBlobSummary struct {
	BlobName     string
	PlainSHA256  string
	PlainBytes   int64
	CipherSHA256 string
	CipherBytes  int64
}

// ZeroBytes 尽力原地擦除内存中的口令或密钥字节切片（受 Go 运行时 GC 拷贝与终端缓冲限制，属尽力清理）。
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// NewRandomEnvelopeID 生成全新的随机外层信封标识（与 space_id、final_from 完全无关）。
func NewRandomEnvelopeID() (string, error) {
	buf := make([]byte, finalEnvelopeIDLen)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("生成随机 envelope_id 失败：%w", err)
	}
	return "env:" + hex.EncodeToString(buf), nil
}

// NewRandomSalt 生成 32 字节密码学随机盐（每次加密必须调用，严禁复用）。
func NewRandomSalt() ([]byte, error) {
	salt := make([]byte, finalSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("生成随机盐失败：%w", err)
	}
	return salt, nil
}

// NewRandomKey 生成 32 字节密码学随机密钥（用于外排临时分片与远端临时下载流加密）。
func NewRandomKey() ([]byte, error) {
	key := make([]byte, finalKeyLen)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("生成随机会话密钥失败：%w", err)
	}
	return key, nil
}

func validateScryptParams(n, r, p int) error {
	if n < 16384 || n > (1<<20) || (n&(n-1)) != 0 {
		return fmt.Errorf("scrypt 参数 N=%d 非法（须为 [16384, 1048576] 范围内的 2 的幂）", n)
	}
	if r < 8 || r > 64 {
		return fmt.Errorf("scrypt 参数 r=%d 非法", r)
	}
	if p < 1 || p > 16 {
		return fmt.Errorf("scrypt 参数 p=%d 非法", p)
	}
	mem := uint64(n) * uint64(r) * 128
	if mem > maxScryptMemoryBytes {
		return fmt.Errorf("scrypt 内存参数 N=%d, r=%d 超出安全上限（%d MiB）", n, r, maxScryptMemoryBytes>>20)
	}
	return nil
}

// DeriveFinalKey 使用纯 Go scrypt 从口令与随机盐派生 32 字节 AES-256 密钥，并对 N×r 内存开销施加硬上限。
func DeriveFinalKey(passphrase, salt []byte, n, r, p int) ([]byte, error) {
	if len(passphrase) == 0 {
		return nil, errors.New("终审口令不能为空")
	}
	if len(salt) != finalSaltLen {
		return nil, fmt.Errorf("随机盐长度非法：%d（期望 %d）", len(salt), finalSaltLen)
	}
	if err := validateScryptParams(n, r, p); err != nil {
		return nil, err
	}
	key, err := scrypt.Key(passphrase, salt, n, r, p, finalKeyLen)
	if err != nil {
		return nil, fmt.Errorf("派生终审加密密钥失败：%w", err)
	}
	return key, nil
}

// ComputeCiphertextSHA256 基于全部密文块摘要计算整体密文内容 SHA-256。
func ComputeCiphertextSHA256(blobs []EncryptedBlobDigest) string {
	ordered := append([]EncryptedBlobDigest(nil), blobs...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "moox-final-ciphertext-v1\n")
	for _, b := range ordered {
		_, _ = fmt.Fprintf(h, "%s\t%s\t%d\n", b.Name, b.SHA256, b.Bytes)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// IsEncryptedFinalDir 报告目录是否为加密终审快照目录（包含 final_envelope.json）。
func IsEncryptedFinalDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, FinalEnvelopeFileName))
	return err == nil && !info.IsDir()
}

// WriteFinalEnvelope 规范排序并写出外层明文信封 final_envelope.json。
func WriteFinalEnvelope(path string, env FinalEnvelope, perm os.FileMode) error {
	sort.Slice(env.Blobs, func(i, j int) bool { return env.Blobs[i].Name < env.Blobs[j].Name })
	env.CiphertextSHA256 = ComputeCiphertextSHA256(env.Blobs)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(env); err != nil {
		return fmt.Errorf("编码 %s 失败：%w", FinalEnvelopeFileName, err)
	}
	if err := os.WriteFile(path, buf.Bytes(), perm); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("设置 %s 权限失败：%w", path, err)
	}
	return nil
}

// ReadFinalEnvelope 严格解析并校验 final_envelope.json 结构字段（先用 Lstat 拒绝符号链接/非普通文件/超大文件，再拒绝未知字段与尾部追加内容）。
func ReadFinalEnvelope(dir string) (FinalEnvelope, error) {
	path := filepath.Join(dir, FinalEnvelopeFileName)
	info, err := os.Lstat(path)
	if err != nil {
		return FinalEnvelope{}, fmt.Errorf("访问 %s 失败：%w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return FinalEnvelope{}, fmt.Errorf("%s 是非法符号链接，拒绝读取", path)
	}
	if !info.Mode().IsRegular() {
		return FinalEnvelope{}, fmt.Errorf("%s 不是普通文件，拒绝读取", path)
	}
	if info.Size() > maxFinalEnvelopeBytes {
		return FinalEnvelope{}, fmt.Errorf("%s 文件过大（%d 字节，上限 %d 字节）", path, info.Size(), maxFinalEnvelopeBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return FinalEnvelope{}, fmt.Errorf("读取 %s 失败：%w", path, err)
	}
	var env FinalEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return FinalEnvelope{}, fmt.Errorf("解析 %s 失败：%w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return FinalEnvelope{}, fmt.Errorf("%s 末尾存在非法附加内容", path)
	}
	if env.SchemaVersion != SchemaVersion {
		return FinalEnvelope{}, fmt.Errorf("不支持的加密终审 schema_version=%d（期望 %d）", env.SchemaVersion, SchemaVersion)
	}
	if env.Format != FinalEncryptedFormat {
		return FinalEnvelope{}, fmt.Errorf("不支持的加密终审格式 %q（期望 %s）", env.Format, FinalEncryptedFormat)
	}
	if !strings.HasPrefix(env.EnvelopeID, "env:") || len(env.EnvelopeID) != len("env:")+finalEnvelopeIDLen*2 {
		return FinalEnvelope{}, fmt.Errorf("加密终审 envelope_id 格式非法：%q", env.EnvelopeID)
	}
	if env.KDF.Name != FinalKDFName {
		return FinalEnvelope{}, fmt.Errorf("不支持的 KDF 算法 %q（期望 %s）", env.KDF.Name, FinalKDFName)
	}
	if err := validateScryptParams(env.KDF.N, env.KDF.R, env.KDF.P); err != nil {
		return FinalEnvelope{}, err
	}
	salt, err := base64.StdEncoding.DecodeString(env.KDF.SaltB64)
	if err != nil || len(salt) != finalSaltLen {
		return FinalEnvelope{}, errors.New("加密终审盐值格式或长度非法")
	}
	if env.Cipher != FinalCipherName {
		return FinalEnvelope{}, fmt.Errorf("不支持的加密算法 %q（期望 %s）", env.Cipher, FinalCipherName)
	}
	if env.ChunkBytes < 1024 || env.ChunkBytes > 16*1024*1024 {
		return FinalEnvelope{}, fmt.Errorf("加密终审分块大小非法：%d", env.ChunkBytes)
	}
	if len(env.Blobs) == 0 {
		return FinalEnvelope{}, errors.New("加密终审信封缺少密文块清单")
	}
	wantCipher := ComputeCiphertextSHA256(env.Blobs)
	if !strings.EqualFold(env.CiphertextSHA256, wantCipher) {
		return FinalEnvelope{}, fmt.Errorf("加密终审 ciphertext_sha256 不匹配：期望 %s，实际 %s", wantCipher, env.CiphertextSHA256)
	}
	return env, nil
}

func makeChunkNonce(baseNonce []byte, chunkIdx uint64) []byte {
	var nonce [finalBaseNonceLen]byte
	copy(nonce[:], baseNonce)
	var idxBuf [8]byte
	binary.BigEndian.PutUint64(idxBuf[:], chunkIdx)
	for i := 0; i < 8; i++ {
		nonce[4+i] ^= idxBuf[i]
	}
	return nonce[:]
}

// makeChunkAAD 将完整 24 字节块头（含 magic/chunkBytes/baseNonce）、作用域标识、块名、分块序号与末块标记全部纳入 GCM 认证，
// 确保篡改文件任意 1 字节（包括块头）都会 fail-closed。
func makeChunkAAD(hdr [finalHeaderLen]byte, scopeID, blobName string, chunkIdx uint64, isLastChunk bool) []byte {
	aad := make([]byte, 0, len(FinalEncryptedFormat)+1+len(hdr)+1+len(scopeID)+1+len(blobName)+9)
	aad = append(aad, FinalEncryptedFormat...)
	aad = append(aad, 0)
	aad = append(aad, hdr[:]...)
	aad = append(aad, 0)
	aad = append(aad, scopeID...)
	aad = append(aad, 0)
	aad = append(aad, blobName...)
	var tail [9]byte
	binary.BigEndian.PutUint64(tail[:8], chunkIdx)
	if isLastChunk {
		tail[8] = 1
	}
	aad = append(aad, tail[:]...)
	return aad
}

// EncryptedBlobWriter 将明文流式分块加密为 AES-256-GCM 密文写入底层 io.Writer，
// 同步统计明文与密文的 SHA-256 与字节数，全过程不产生明文临时文件。
type EncryptedBlobWriter struct {
	dst         io.Writer
	file        *os.File
	perm        os.FileMode
	cipherHash  hash.Hash
	cipherBytes int64
	plainHash   hash.Hash
	plainBytes  int64
	aead        cipher.AEAD
	hdr         [finalHeaderLen]byte
	baseNonce   [finalBaseNonceLen]byte
	scopeID     string
	blobName    string
	chunkBytes  int
	buf         []byte
	chunkIdx    uint64
	err         error
	closed      bool
}

// NewEncryptedBlobWriter 在指定 io.Writer 上启动一个新的分块 AES-256-GCM 加密流（生成全新随机 12 字节基础 nonce）。
func NewEncryptedBlobWriter(dst io.Writer, key []byte, scopeID, blobName string, chunkBytes int) (*EncryptedBlobWriter, error) {
	if dst == nil {
		return nil, errors.New("密文输出流不能为空")
	}
	if len(key) != finalKeyLen {
		return nil, fmt.Errorf("AES-256 密钥长度非法：%d", len(key))
	}
	if chunkBytes <= 0 {
		chunkBytes = DefaultFinalChunkBytes
	}
	if chunkBytes < 1024 || chunkBytes > 16*1024*1024 {
		return nil, fmt.Errorf("加密分块大小非法：%d", chunkBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	var baseNonce [finalBaseNonceLen]byte
	if _, err := io.ReadFull(rand.Reader, baseNonce[:]); err != nil {
		return nil, fmt.Errorf("生成随机 nonce 失败：%w", err)
	}
	var hdr [finalHeaderLen]byte
	copy(hdr[:len(finalBlobMagic)], finalBlobMagic)
	binary.BigEndian.PutUint32(hdr[len(finalBlobMagic):len(finalBlobMagic)+4], uint32(chunkBytes))
	copy(hdr[len(finalBlobMagic)+4:], baseNonce[:])

	w := &EncryptedBlobWriter{
		dst:        dst,
		cipherHash: sha256.New(),
		plainHash:  sha256.New(),
		aead:       aead,
		hdr:        hdr,
		baseNonce:  baseNonce,
		scopeID:    scopeID,
		blobName:   blobName,
		chunkBytes: chunkBytes,
		buf:        make([]byte, 0, chunkBytes),
	}
	if err := w.writeCipher(hdr[:]); err != nil {
		return nil, err
	}
	return w, nil
}

// CreateEncryptedBlobFile 直接创建 0600 密文文件并返回流式加密写入器（永不落盘明文）。
func CreateEncryptedBlobFile(path string, key []byte, scopeID, blobName string, chunkBytes int, perm os.FileMode) (*EncryptedBlobWriter, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return nil, fmt.Errorf("创建密文文件 %s 失败：%w", path, err)
	}
	w, err := NewEncryptedBlobWriter(file, key, scopeID, blobName, chunkBytes)
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	w.file = file
	w.perm = perm
	return w, nil
}

func (w *EncryptedBlobWriter) writeCipher(p []byte) error {
	n, err := w.dst.Write(p)
	if n > 0 {
		_, _ = w.cipherHash.Write(p[:n])
		w.cipherBytes += int64(n)
	}
	if err != nil {
		w.err = err
		return err
	}
	if n != len(p) {
		w.err = io.ErrShortWrite
		return io.ErrShortWrite
	}
	return nil
}

func (w *EncryptedBlobWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("加密写入器已关闭")
	}
	if w.err != nil {
		return 0, w.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	_, _ = w.plainHash.Write(p)
	w.plainBytes += int64(len(p))
	written := len(p)
	for len(p) > 0 {
		space := w.chunkBytes - len(w.buf)
		take := min(space, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) == w.chunkBytes {
			if err := w.flushChunk(false); err != nil {
				return 0, err
			}
		}
	}
	return written, nil
}

func (w *EncryptedBlobWriter) flushChunk(isLastChunk bool) error {
	nonce := makeChunkNonce(w.baseNonce[:], w.chunkIdx)
	aad := makeChunkAAD(w.hdr, w.scopeID, w.blobName, w.chunkIdx, isLastChunk)
	ct := w.aead.Seal(nil, nonce, w.buf, aad)
	w.chunkIdx++
	w.buf = w.buf[:0]

	var frameHdr [5]byte
	if isLastChunk {
		frameHdr[0] = 1
	}
	binary.BigEndian.PutUint32(frameHdr[1:5], uint32(len(ct)))
	if err := w.writeCipher(frameHdr[:]); err != nil {
		return err
	}
	return w.writeCipher(ct)
}

// Close 写出末尾认证分块、擦除内部缓冲并关闭底层文件（若由 CreateEncryptedBlobFile 打开）。
func (w *EncryptedBlobWriter) Close() (EncryptedBlobSummary, error) {
	if w.closed {
		return EncryptedBlobSummary{}, errors.New("加密写入器已关闭")
	}
	w.closed = true
	cleanup := func() {
		ZeroBytes(w.buf[:cap(w.buf)])
		if w.file != nil {
			name := w.file.Name()
			_ = w.file.Close()
			_ = os.Remove(name)
		}
	}
	if w.err != nil {
		cleanup()
		return EncryptedBlobSummary{}, w.err
	}
	if err := w.flushChunk(true); err != nil {
		cleanup()
		return EncryptedBlobSummary{}, err
	}
	ZeroBytes(w.buf[:cap(w.buf)])
	if w.file != nil {
		name := w.file.Name()
		if err := w.file.Chmod(w.perm); err != nil {
			cleanup()
			return EncryptedBlobSummary{}, fmt.Errorf("设置密文文件权限失败：%w", err)
		}
		if err := w.file.Close(); err != nil {
			_ = os.Remove(name)
			return EncryptedBlobSummary{}, fmt.Errorf("关闭密文文件失败：%w", err)
		}
	}
	return EncryptedBlobSummary{
		BlobName:     w.blobName,
		PlainSHA256:  hex.EncodeToString(w.plainHash.Sum(nil)),
		PlainBytes:   w.plainBytes,
		CipherSHA256: hex.EncodeToString(w.cipherHash.Sum(nil)),
		CipherBytes:  w.cipherBytes,
	}, nil
}

// Abort 失败时关闭并删除未完成的密文文件。
func (w *EncryptedBlobWriter) Abort() {
	if w == nil || w.closed {
		return
	}
	w.closed = true
	ZeroBytes(w.buf[:cap(w.buf)])
	if w.file != nil {
		name := w.file.Name()
		_ = w.file.Close()
		_ = os.Remove(name)
	}
}

// EncryptedBlobReader 流式验证并解密分块 AES-256-GCM 密文；任何口令错误、字节篡改、截断或追加都会 fail-closed 报错。
type EncryptedBlobReader struct {
	src        io.Reader
	aead       cipher.AEAD
	hdr        [finalHeaderLen]byte
	baseNonce  [finalBaseNonceLen]byte
	scopeID    string
	blobName   string
	chunkBytes int
	chunkIdx   uint64
	ctBuf      []byte
	plain      []byte
	pos        int
	err        error
	eof        bool
}

// NewEncryptedBlobReader 打开一个分块 AES-256-GCM 解密流。
func NewEncryptedBlobReader(src io.Reader, key []byte, scopeID, blobName string) (*EncryptedBlobReader, error) {
	if src == nil {
		return nil, errors.New("密文输入流不能为空")
	}
	if len(key) != finalKeyLen {
		return nil, fmt.Errorf("AES-256 密钥长度非法：%d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	var hdr [finalHeaderLen]byte
	if _, err := io.ReadFull(src, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("密文块 %s 文件头不完整或已截断：%w", blobName, io.ErrUnexpectedEOF)
		}
		return nil, fmt.Errorf("读取密文块 %s 文件头失败：%w", blobName, err)
	}
	if string(hdr[:len(finalBlobMagic)]) != finalBlobMagic {
		return nil, fmt.Errorf("密文块 %s 魔数无效", blobName)
	}
	chunkBytes := int(binary.BigEndian.Uint32(hdr[len(finalBlobMagic) : len(finalBlobMagic)+4]))
	if chunkBytes < 1024 || chunkBytes > 16*1024*1024 {
		return nil, fmt.Errorf("密文块 %s 分块大小非法：%d", blobName, chunkBytes)
	}
	var baseNonce [finalBaseNonceLen]byte
	copy(baseNonce[:], hdr[len(finalBlobMagic)+4:])
	return &EncryptedBlobReader{
		src:        src,
		aead:       aead,
		hdr:        hdr,
		baseNonce:  baseNonce,
		scopeID:    scopeID,
		blobName:   blobName,
		chunkBytes: chunkBytes,
	}, nil
}

func (r *EncryptedBlobReader) Read(p []byte) (int, error) {
	fail := func(err error) (int, error) {
		r.err = err
		ZeroBytes(r.plain[:cap(r.plain)])
		r.plain = r.plain[:0]
		r.pos = 0
		return 0, err
	}
	for {
		if r.err != nil {
			return 0, r.err
		}
		if r.pos < len(r.plain) {
			n := copy(p, r.plain[r.pos:])
			r.pos += n
			if r.pos == len(r.plain) && r.eof {
				ZeroBytes(r.plain[:cap(r.plain)])
				r.plain = r.plain[:0]
				r.pos = 0
			}
			return n, nil
		}
		if r.eof {
			return 0, io.EOF
		}
		var frameHdr [5]byte
		if _, err := io.ReadFull(r.src, frameHdr[:]); err != nil {
			// 在未读到 isLastChunk=1 认证分块前遇到 EOF 属于密文被截断，严禁包装 io.EOF 导致上游误判正常结束！
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fail(fmt.Errorf("密文块 %s 认证失败或被截断：%w", r.blobName, io.ErrUnexpectedEOF))
			}
			return fail(fmt.Errorf("读取密文块 %s 分块头失败：%w", r.blobName, err))
		}
		if frameHdr[0] != 0 && frameHdr[0] != 1 {
			return fail(fmt.Errorf("密文块 %s 分块标记非法：%d", r.blobName, frameHdr[0]))
		}
		isLastChunk := frameHdr[0] == 1
		ctLen := int(binary.BigEndian.Uint32(frameHdr[1:5]))
		maxCT := r.chunkBytes + r.aead.Overhead()
		if ctLen < r.aead.Overhead() || ctLen > maxCT {
			return fail(fmt.Errorf("密文块 %s 分块长度非法：%d", r.blobName, ctLen))
		}
		if cap(r.ctBuf) < ctLen {
			r.ctBuf = make([]byte, ctLen)
		}
		ct := r.ctBuf[:ctLen]
		if _, err := io.ReadFull(r.src, ct); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fail(fmt.Errorf("密文块 %s 内容不完整或被截断：%w", r.blobName, io.ErrUnexpectedEOF))
			}
			return fail(fmt.Errorf("读取密文块 %s 内容失败：%w", r.blobName, err))
		}
		nonce := makeChunkNonce(r.baseNonce[:], r.chunkIdx)
		aad := makeChunkAAD(r.hdr, r.scopeID, r.blobName, r.chunkIdx, isLastChunk)
		plain, err := r.aead.Open(r.plain[:0], nonce, ct, aad)
		if err != nil {
			return fail(fmt.Errorf("密文块 %s 解密认证失败（口令错误或密文已被篡改）", r.blobName))
		}
		r.chunkIdx++
		r.plain = plain
		r.pos = 0
		if isLastChunk {
			// 严禁末尾存在未认证的追加字节（使用 io.ReadFull 规避底层 Reader 返回 0, nil，并区分底层真实 I/O 错误）。
			var trailing [1]byte
			n, err := io.ReadFull(r.src, trailing[:])
			if n > 0 || err == nil {
				return fail(fmt.Errorf("密文块 %s 末尾存在非法附加数据", r.blobName))
			}
			if !errors.Is(err, io.EOF) {
				return fail(fmt.Errorf("校验密文块 %s 末尾数据失败：%w", r.blobName, err))
			}
			if len(r.plain) == 0 {
				// 整分块倍数明文的末尾块长度为 0，立即擦除缓冲容量中残留的前一块明文。
				ZeroBytes(r.plain[:cap(r.plain)])
			}
			r.eof = true
		}
	}
}

// Close 原地擦除解密读取器内部残留的明文与密文分块缓冲（幂等安全，防止提前退出时残留未清零明文）。
func (r *EncryptedBlobReader) Close() error {
	if r == nil {
		return nil
	}
	ZeroBytes(r.plain[:cap(r.plain)])
	r.plain = nil
	ZeroBytes(r.ctBuf[:cap(r.ctBuf)])
	r.ctBuf = nil
	r.pos = 0
	return nil
}

func verifyEncryptedEnvelope(dir string) (FinalEnvelope, VerifyResult, error) {
	env, _, err := validateEncryptedEnvelopeDir(dir)
	if err != nil {
		return FinalEnvelope{}, VerifyResult{}, err
	}

	var totalBytes int64
	for _, b := range env.Blobs {
		full := filepath.Join(dir, b.Name)
		actualSHA, actualBytes, err := sha256File(full)
		if err != nil {
			return FinalEnvelope{}, VerifyResult{}, fmt.Errorf("校验密文块 %s 失败：%w", b.Name, err)
		}
		if actualBytes != b.Bytes {
			return FinalEnvelope{}, VerifyResult{}, fmt.Errorf("密文块 %s 大小不符：期望 %d 字节，实际 %d 字节", b.Name, b.Bytes, actualBytes)
		}
		if !strings.EqualFold(actualSHA, b.SHA256) {
			return FinalEnvelope{}, VerifyResult{}, fmt.Errorf("密文块 %s SHA-256 校验失败：期望 %s，实际 %s", b.Name, b.SHA256, actualSHA)
		}
		totalBytes += actualBytes
	}

	return env, VerifyResult{
		Dir:              dir,
		SchemaVersion:    env.SchemaVersion,
		Final:            true,
		Encrypted:        true,
		EnvelopeID:       env.EnvelopeID,
		CiphertextSHA256: env.CiphertextSHA256,
		FilesVerified:    len(env.Blobs),
		TotalBytes:       totalBytes,
	}, nil
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	if n != info.Size() {
		return "", 0, fmt.Errorf("读取字节数 %d 与文件大小 %d 不一致", n, info.Size())
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), nil
}

func decryptBlobToBytes(path string, key []byte, scopeID, blobName string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd, err := NewEncryptedBlobReader(f, key, scopeID, blobName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rd.Close() }()
	return io.ReadAll(rd)
}

func loadEncryptedIndexAndKey(dir string, passphrase []byte) (FinalEnvelope, EncryptedBlobIndex, []byte, error) {
	env, _, err := verifyEncryptedEnvelope(dir)
	if err != nil {
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, err
	}
	salt, err := base64.StdEncoding.DecodeString(env.KDF.SaltB64)
	if err != nil {
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("解码盐值失败：%w", err)
	}
	key, err := DeriveFinalKey(passphrase, salt, env.KDF.N, env.KDF.R, env.KDF.P)
	if err != nil {
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, err
	}

	idxRaw, err := decryptBlobToBytes(filepath.Join(dir, FinalBlobIndexName), key, env.EnvelopeID, FinalBlobIndexName)
	if err != nil {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, err
	}
	defer ZeroBytes(idxRaw)
	var idx EncryptedBlobIndex
	dec := json.NewDecoder(bytes.NewReader(idxRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("解析加密索引块失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, errors.New("加密索引块末尾存在多余内容")
	}
	if idx.SchemaVersion != SchemaVersion {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引 schema_version=%d 不匹配", idx.SchemaVersion)
	}
	if idx.EnvelopeID != env.EnvelopeID {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引 envelope_id(%s) 与外层信封(%s) 不一致", idx.EnvelopeID, env.EnvelopeID)
	}
	if !strings.HasPrefix(idx.FinalID, "sha256:") || len(idx.FinalID) != len("sha256:")+64 {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引 final_id 格式非法：%q", idx.FinalID)
	}
	blobSet := make(map[string]bool, len(env.Blobs))
	for _, b := range env.Blobs {
		blobSet[b.Name] = true
	}
	seenBlobs := map[string]bool{FinalBlobIndexName: true}
	seenLogical := map[string]bool{}
	for _, e := range idx.Entries {
		if !isSafeFlatFileName(e.BlobName) || !blobSet[e.BlobName] {
			ZeroBytes(key)
			return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引引用了不存在或非法的密文块 %q", e.BlobName)
		}
		if seenBlobs[e.BlobName] {
			ZeroBytes(key)
			return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引重复引用密文块 %q", e.BlobName)
		}
		if !isSafeFlatFileName(e.LogicalPath) || e.LogicalPath == FinalEnvelopeFileName {
			ZeroBytes(key)
			return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引包含非法逻辑文件名 %q", e.LogicalPath)
		}
		if seenLogical[e.LogicalPath] {
			ZeroBytes(key)
			return FinalEnvelope{}, EncryptedBlobIndex{}, nil, fmt.Errorf("加密索引包含重复逻辑文件名 %q", e.LogicalPath)
		}
		seenBlobs[e.BlobName] = true
		seenLogical[e.LogicalPath] = true
	}
	if len(seenBlobs) != len(blobSet) {
		ZeroBytes(key)
		return FinalEnvelope{}, EncryptedBlobIndex{}, nil, errors.New("加密终审目录存在未登记在内部索引中的孤立密文块")
	}
	return env, idx, key, nil
}

// VerifyEncryptedFinalDir 持口令在纯内存中解密认证全部密文块并核验内层 manifest.json 与逐文件明文 SHA-256，
// 整个过程不在磁盘写出任何明文文件。
func VerifyEncryptedFinalDir(dir string, passphrase []byte) (VerifyResult, error) {
	env, idx, key, err := loadEncryptedIndexAndKey(dir, passphrase)
	if err != nil {
		return VerifyResult{}, err
	}
	defer ZeroBytes(key)

	var manifestEntry *EncryptedBlobEntry
	entryByLogical := make(map[string]EncryptedBlobEntry, len(idx.Entries))
	for i := range idx.Entries {
		e := idx.Entries[i]
		entryByLogical[e.LogicalPath] = e
		if e.LogicalPath == ManifestFileName {
			manifestEntry = &idx.Entries[i]
		}
	}
	if manifestEntry == nil {
		return VerifyResult{}, errors.New("加密终审索引缺少 manifest.json")
	}

	mRaw, err := decryptBlobToBytes(filepath.Join(dir, manifestEntry.BlobName), key, env.EnvelopeID, manifestEntry.BlobName)
	if err != nil {
		return VerifyResult{}, err
	}
	defer ZeroBytes(mRaw)
	mSum := sha256.Sum256(mRaw)
	if int64(len(mRaw)) != manifestEntry.PlainBytes || !strings.EqualFold(hex.EncodeToString(mSum[:]), manifestEntry.PlainSHA256) {
		return VerifyResult{}, errors.New("内层 manifest.json 明文摘要校验失败")
	}
	m, err := ParseManifest(mRaw)
	if err != nil {
		return VerifyResult{}, err
	}
	listed, err := validateManifestSemantics(m)
	if err != nil {
		return VerifyResult{}, err
	}
	if !m.Final || m.FinalID != idx.FinalID {
		return VerifyResult{}, fmt.Errorf("内层 manifest.json 终审身份与加密索引不匹配（final=%v, final_id=%s）", m.Final, m.FinalID)
	}

	var totalRows, totalBytes int64
	if len(listed)+1 != len(idx.Entries) {
		return VerifyResult{}, fmt.Errorf("加密终审文件数(%d)与内层 manifest.files(%d) 不一致", len(idx.Entries)-1, len(listed))
	}
	for _, f := range m.Files {
		entry, ok := entryByLogical[f.Path]
		if !ok {
			return VerifyResult{}, fmt.Errorf("加密终审缺少内层 manifest 声明的文件 %s", f.Path)
		}
		blobFile, err := os.Open(filepath.Join(dir, entry.BlobName))
		if err != nil {
			return VerifyResult{}, err
		}
		rd, err := NewEncryptedBlobReader(blobFile, key, env.EnvelopeID, entry.BlobName)
		if err != nil {
			_ = blobFile.Close()
			return VerifyResult{}, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, rd)
		closeErr := blobFile.Close()
		if copyErr != nil {
			return VerifyResult{}, fmt.Errorf("流式校验密文块 %s 失败：%w", entry.BlobName, copyErr)
		}
		if closeErr != nil {
			return VerifyResult{}, closeErr
		}
		actualSHA := hex.EncodeToString(h.Sum(nil))
		if n != entry.PlainBytes || n != f.Bytes || !strings.EqualFold(actualSHA, entry.PlainSHA256) || !strings.EqualFold(actualSHA, f.SHA256) {
			return VerifyResult{}, fmt.Errorf("密文块 %s 对应的 %s 明文 SHA-256 或字节数不匹配", entry.BlobName, f.Path)
		}
		totalRows += f.Rows
		totalBytes += n
	}

	return VerifyResult{
		Dir:              dir,
		SchemaVersion:    m.SchemaVersion,
		SpaceID:          m.SpaceID,
		Final:            true,
		Encrypted:        true,
		EnvelopeID:       env.EnvelopeID,
		FinalID:          m.FinalID,
		CiphertextSHA256: env.CiphertextSHA256,
		From:             m.From,
		To:               m.To,
		FilesVerified:    len(m.Files),
		TotalRows:        totalRows,
		TotalBytes:       totalBytes,
	}, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func pathSameOrInside(parent, candidate string) bool {
	resolve := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		// 若目标路径尚不存在，解析最近存在的祖先目录以穿透 macOS /var -> /private/var 等符号链接。
		cur := abs
		var tail []string
		for {
			if realPath, err := filepath.EvalSymlinks(cur); err == nil {
				for i := len(tail) - 1; i >= 0; i-- {
					realPath = filepath.Join(realPath, tail[i])
				}
				return filepath.Clean(realPath)
			}
			next := filepath.Dir(cur)
			if next == cur {
				return filepath.Clean(abs)
			}
			tail = append(tail, filepath.Base(cur))
			cur = next
		}
	}
	pReal := resolve(parent)
	cReal := resolve(candidate)
	rel, err := filepath.Rel(pReal, cReal)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// DecryptFinalDir 持口令流式解密加密终审快照到目标目录（0700/0600 原子提交），并执行完整的明文快照自检。
func DecryptFinalDir(srcDir string, passphrase []byte, dstDir string) (VerifyResult, error) {
	return DecryptFinalDirContext(context.Background(), srcDir, passphrase, dstDir)
}

// DecryptFinalDirContext 在可取消的 context 控制下流式解密加密终审快照；
// 收到取消信号（如 Ctrl-C）立即中止解密并删除暂存目录，杜绝明文残留。
func DecryptFinalDirContext(ctx context.Context, srcDir string, passphrase []byte, dstDir string) (VerifyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	dstDir = filepath.Clean(strings.TrimSpace(dstDir))
	if dstDir == "" || dstDir == "." {
		return VerifyResult{}, errors.New("解密目标目录不能为空")
	}
	if pathSameOrInside(srcDir, dstDir) {
		return VerifyResult{}, fmt.Errorf("解密目标目录 %s 不能与加密终审目录 %s 相同或位于其内部", dstDir, srcDir)
	}
	if info, err := os.Lstat(dstDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return VerifyResult{}, fmt.Errorf("解密目标路径 %s 是符号链接，拒绝写入", dstDir)
		}
		if !info.IsDir() {
			return VerifyResult{}, fmt.Errorf("解密目标路径 %s 已存在且不是目录", dstDir)
		}
		entries, readErr := os.ReadDir(dstDir)
		if readErr != nil {
			return VerifyResult{}, readErr
		}
		if len(entries) > 0 {
			return VerifyResult{}, fmt.Errorf("解密目标目录 %s 非空，拒绝覆盖", dstDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return VerifyResult{}, err
	}

	env, idx, key, err := loadEncryptedIndexAndKey(srcDir, passphrase)
	if err != nil {
		return VerifyResult{}, err
	}
	defer ZeroBytes(key)
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}

	// 与 VerifyEncryptedFinalDir 保持严格一致：先在内存中校验内层 manifest.json 并核对索引条目集合完全匹配，
	// 避免把未登记的非 .parquet 文件写进解密输出目录。
	var manifestEntry *EncryptedBlobEntry
	for i := range idx.Entries {
		if idx.Entries[i].LogicalPath == ManifestFileName {
			manifestEntry = &idx.Entries[i]
			break
		}
	}
	if manifestEntry == nil {
		return VerifyResult{}, errors.New("加密终审索引缺少 manifest.json")
	}
	mRaw, err := decryptBlobToBytes(filepath.Join(srcDir, manifestEntry.BlobName), key, env.EnvelopeID, manifestEntry.BlobName)
	if err != nil {
		return VerifyResult{}, err
	}
	defer ZeroBytes(mRaw)
	mSum := sha256.Sum256(mRaw)
	if int64(len(mRaw)) != manifestEntry.PlainBytes || !strings.EqualFold(hex.EncodeToString(mSum[:]), manifestEntry.PlainSHA256) {
		return VerifyResult{}, errors.New("内层 manifest.json 明文摘要校验失败")
	}
	m, err := ParseManifest(mRaw)
	if err != nil {
		return VerifyResult{}, err
	}
	listed, err := validateManifestSemantics(m)
	if err != nil {
		return VerifyResult{}, err
	}
	if !m.Final || m.FinalID != idx.FinalID {
		return VerifyResult{}, fmt.Errorf("内层 manifest.json 终审身份与加密索引不匹配（final=%v, final_id=%s）", m.Final, m.FinalID)
	}
	if len(listed)+1 != len(idx.Entries) {
		return VerifyResult{}, fmt.Errorf("加密终审文件数(%d)与内层 manifest.files(%d) 不一致", len(idx.Entries)-1, len(listed))
	}
	for _, e := range idx.Entries {
		if e.LogicalPath == ManifestFileName {
			continue
		}
		if _, ok := listed[e.LogicalPath]; !ok {
			return VerifyResult{}, fmt.Errorf("加密终审索引包含内层 manifest 未声明的文件 %s", e.LogicalPath)
		}
	}

	parent := filepath.Dir(dstDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return VerifyResult{}, fmt.Errorf("创建目标父目录 %s 失败：%w", parent, err)
	}
	stageDir, err := os.MkdirTemp(parent, ".moox-decrypt-stage-*")
	if err != nil {
		return VerifyResult{}, fmt.Errorf("创建解密暂存目录失败：%w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return VerifyResult{}, err
	}

	for _, entry := range idx.Entries {
		if err := ctx.Err(); err != nil {
			return VerifyResult{}, err
		}
		srcFile, err := os.Open(filepath.Join(srcDir, entry.BlobName))
		if err != nil {
			return VerifyResult{}, err
		}
		rd, err := NewEncryptedBlobReader(srcFile, key, env.EnvelopeID, entry.BlobName)
		if err != nil {
			_ = srcFile.Close()
			return VerifyResult{}, err
		}
		outPath := filepath.Join(stageDir, entry.LogicalPath)
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			_ = srcFile.Close()
			return VerifyResult{}, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(outFile, h), ctxReader{ctx: ctx, r: rd})
		outCloseErr := outFile.Close()
		srcCloseErr := srcFile.Close()
		if copyErr != nil {
			return VerifyResult{}, fmt.Errorf("解密写入 %s 失败：%w", entry.LogicalPath, copyErr)
		}
		if outCloseErr != nil {
			return VerifyResult{}, outCloseErr
		}
		if srcCloseErr != nil {
			return VerifyResult{}, srcCloseErr
		}
		actualSHA := hex.EncodeToString(h.Sum(nil))
		if n != entry.PlainBytes || !strings.EqualFold(actualSHA, entry.PlainSHA256) {
			return VerifyResult{}, fmt.Errorf("解密文件 %s 明文摘要校验失败", entry.LogicalPath)
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}

	verified, err := VerifyDir(stageDir)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("解密后的终审快照自检失败：%w", err)
	}
	if !verified.Final || verified.FinalID != idx.FinalID {
		return VerifyResult{}, fmt.Errorf("解密后的 final_id(%s) 与加密索引(%s) 不一致", verified.FinalID, idx.FinalID)
	}

	// 若目标目录预先为空目录则先移除再原子改名（再次使用 Lstat 防止竞态符号链接）。
	if info, err := os.Lstat(dstDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return VerifyResult{}, fmt.Errorf("解密目标路径 %s 是符号链接，拒绝覆盖", dstDir)
		}
		if info.IsDir() {
			if err := os.Remove(dstDir); err != nil {
				return VerifyResult{}, err
			}
		}
	}
	if err := os.Rename(stageDir, dstDir); err != nil {
		return VerifyResult{}, fmt.Errorf("原子提交解密目录 %s 失败：%w", dstDir, err)
	}
	committed = true
	verified.Dir = dstDir
	verified.EnvelopeID = env.EnvelopeID
	return verified, nil
}

// FinalArchiveReader 提供加密终审快照的零明文落盘纯内存只读访问。
// 打开时验证外层信封并在内存中完成 scrypt + AES-256-GCM 全量认证解密（绝不在磁盘创建任何明文文件）；
// 注意：全部解密后的明文文件将常驻进程内存（大体积高频终审包请结合宿主内存容量评估），
// 调用方结束使用后须调用 Close() 原地清零内部明文缓冲（受 Go GC 限制属尽力清理；
// 调用方经 ReadFile 获取的独立拷贝与已解码至 LoadedPanel 的浮点数组不在 Close() 清零范围内）。
type FinalArchiveReader struct {
	mu       sync.RWMutex
	closed   bool
	envelope FinalEnvelope
	manifest Manifest
	parquet  map[string]FileDigest // manifest.Files 中登记的 Parquet 文件索引
	files    map[string][]byte     // logical_path -> 解密后的内存明文缓冲（含 manifest.json 及全部数据文件）
}

type lockedArchiveReaderAt struct {
	r    *FinalArchiveReader
	name string
}

func (l *lockedArchiveReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("内存 Parquet %s 读取偏移量非法：%d", l.name, off)
	}
	l.r.mu.RLock()
	defer l.r.mu.RUnlock()
	if l.r.closed {
		return 0, errFinalReaderClosed
	}
	raw, ok := l.r.files[l.name]
	if !ok {
		return 0, fmt.Errorf("终审快照内存缓冲缺少文件 %q", l.name)
	}
	if off >= int64(len(raw)) {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	n := copy(p, raw[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type countingHashReader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (c *countingHashReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		_, _ = c.h.Write(p[:n])
	}
	return n, err
}

func validateEncryptedEnvelopeDir(dir string) (FinalEnvelope, map[string]EncryptedBlobDigest, error) {
	env, err := ReadFinalEnvelope(dir)
	if err != nil {
		return FinalEnvelope{}, nil, err
	}
	listed := make(map[string]EncryptedBlobDigest, len(env.Blobs))
	for _, b := range env.Blobs {
		if !isSafeFlatFileName(b.Name) || !strings.HasSuffix(b.Name, ".enc") {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审信封包含非法密文块名 %q", b.Name)
		}
		if b.Bytes < minEncryptedBlobBytes {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审信封密文块 %s 长度非法：%d（最小 %d 字节）", b.Name, b.Bytes, minEncryptedBlobBytes)
		}
		if !isValidSHA256Hex(b.SHA256) {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审信封密文块 %s 的 SHA-256 格式非法：%q", b.Name, b.SHA256)
		}
		if _, dup := listed[b.Name]; dup {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审信封重复列出密文块 %q", b.Name)
		}
		listed[b.Name] = b
	}
	if _, ok := listed[FinalBlobIndexName]; !ok {
		return FinalEnvelope{}, nil, fmt.Errorf("加密终审信封缺少索引块 %s", FinalBlobIndexName)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return FinalEnvelope{}, nil, fmt.Errorf("读取加密终审目录 %s 失败：%w", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审目录存在非法符号链接 %s", name)
		}
		if entry.IsDir() {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审目录存在非法子目录 %s", name)
		}
		if !entry.Type().IsRegular() {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审目录存在非普通文件 %s", name)
		}
		if name == FinalEnvelopeFileName {
			continue
		}
		if _, ok := listed[name]; !ok {
			return FinalEnvelope{}, nil, fmt.Errorf("加密终审目录存在未登记文件 %s（拒绝明文残留或非法文件）", name)
		}
	}
	return env, listed, nil
}

// decryptVerifiedBlobToMemory 单遍完成密文文件类型校验、密文字节数与 SHA-256 核验及 AES-256-GCM 解密至内存。
// 无论明文长度已知或未知（按密文长度上界单次预分配），均避免切片扩容在堆上残留未清零的旧明文拷贝。
func decryptVerifiedBlobToMemory(
	blobPath string,
	key []byte,
	scopeID, blobName string,
	expectedCipherSHA string,
	expectedCipherBytes int64,
	expectedPlainBytes int64,
	maxUnknownPlainBytes int64,
) ([]byte, error) {
	if expectedCipherBytes < minEncryptedBlobBytes {
		return nil, fmt.Errorf("密文块 %s 声明大小非法：%d", blobName, expectedCipherBytes)
	}
	info, err := os.Lstat(blobPath)
	if err != nil {
		return nil, fmt.Errorf("访问密文块 %s 失败：%w", blobName, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("密文块 %s 是非法符号链接，拒绝读取", blobName)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("密文块 %s 不是普通文件，拒绝读取", blobName)
	}
	if info.Size() != expectedCipherBytes {
		return nil, fmt.Errorf("密文块 %s 大小不符：期望 %d 字节，实际 %d 字节", blobName, expectedCipherBytes, info.Size())
	}
	f, err := os.Open(blobPath)
	if err != nil {
		return nil, fmt.Errorf("打开密文块 %s 失败：%w", blobName, err)
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("读取密文块 %s 文件信息失败：%w", blobName, err)
	}
	if !os.SameFile(info, finfo) {
		return nil, fmt.Errorf("密文块 %s 在校验期间被替换", blobName)
	}

	hasher := sha256.New()
	cr := &countingHashReader{r: f, h: hasher}
	rd, err := NewEncryptedBlobReader(cr, key, scopeID, blobName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rd.Close() }()

	var plain []byte
	if expectedPlainBytes >= 0 {
		plain = make([]byte, expectedPlainBytes)
		if expectedPlainBytes > 0 {
			if _, err := io.ReadFull(rd, plain); err != nil {
				ZeroBytes(plain)
				return nil, fmt.Errorf("解密密文块 %s 明文失败（期望 %d 字节）：%w", blobName, expectedPlainBytes, err)
			}
		}
		var extra [1]byte
		n, err := rd.Read(extra[:])
		if n != 0 || !errors.Is(err, io.EOF) {
			ZeroBytes(plain)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("校验密文块 %s 末尾认证标签失败：%w", blobName, err)
			}
			return nil, fmt.Errorf("密文块 %s 明文长度超出索引声明的 %d 字节", blobName, expectedPlainBytes)
		}
	} else {
		limit := expectedCipherBytes - minEncryptedBlobBytes
		if maxUnknownPlainBytes > 0 && limit > maxUnknownPlainBytes {
			limit = maxUnknownPlainBytes
		}
		plain = make([]byte, limit)
		filled := 0
		for filled < len(plain) {
			n, rerr := rd.Read(plain[filled:])
			filled += n
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				ZeroBytes(plain[:cap(plain)])
				return nil, fmt.Errorf("解密密文块 %s 失败：%w", blobName, rerr)
			}
		}
		if filled == len(plain) {
			var extra [1]byte
			n, rerr := rd.Read(extra[:])
			if n != 0 || !errors.Is(rerr, io.EOF) {
				ZeroBytes(plain[:cap(plain)])
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return nil, fmt.Errorf("解密密文块 %s 失败：%w", blobName, rerr)
				}
				return nil, fmt.Errorf("密文块 %s 明文大小超出上限 %d 字节", blobName, limit)
			}
		}
		plain = plain[:filled]
	}

	if _, err := io.Copy(io.Discard, cr); err != nil {
		ZeroBytes(plain[:cap(plain)])
		return nil, fmt.Errorf("校验密文块 %s 密文摘要失败：%w", blobName, err)
	}
	actualCipherSHA := hex.EncodeToString(hasher.Sum(nil))
	if cr.n != expectedCipherBytes {
		ZeroBytes(plain[:cap(plain)])
		return nil, fmt.Errorf("密文块 %s 大小不符：期望 %d 字节，实际 %d 字节", blobName, expectedCipherBytes, cr.n)
	}
	if !strings.EqualFold(actualCipherSHA, expectedCipherSHA) {
		ZeroBytes(plain[:cap(plain)])
		return nil, fmt.Errorf("密文块 %s SHA-256 校验失败：期望 %s，实际 %s", blobName, expectedCipherSHA, actualCipherSHA)
	}
	return plain, nil
}

// OpenEncryptedFinalReader 持口令执行单遍纯内存解密与完整性校验，返回零明文落盘的 FinalArchiveReader。
// 任何口令错误、外层信封损坏、密文/明文字节篡改、多余文件或 Parquet 行数不符均 fail-closed 拒绝并清零中间缓冲。
func OpenEncryptedFinalReader(finalDir string, passphrase []byte) (*FinalArchiveReader, error) {
	finalDir = strings.TrimSpace(finalDir)
	if finalDir == "" {
		return nil, errors.New("加密终审快照目录不能为空")
	}
	if len(passphrase) == 0 {
		return nil, errors.New("终审口令不能为空")
	}
	if !IsEncryptedFinalDir(finalDir) {
		return nil, fmt.Errorf("目录 %s 不是加密终审快照目录（缺少 %s）", finalDir, FinalEnvelopeFileName)
	}

	env, blobMap, err := validateEncryptedEnvelopeDir(finalDir)
	if err != nil {
		return nil, err
	}
	salt, err := base64.StdEncoding.DecodeString(env.KDF.SaltB64)
	if err != nil {
		return nil, fmt.Errorf("解码盐值失败：%w", err)
	}
	key, err := DeriveFinalKey(passphrase, salt, env.KDF.N, env.KDF.R, env.KDF.P)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(key)

	idxBlob := blobMap[FinalBlobIndexName]
	idxRaw, err := decryptVerifiedBlobToMemory(
		filepath.Join(finalDir, FinalBlobIndexName),
		key, env.EnvelopeID, FinalBlobIndexName,
		idxBlob.SHA256, idxBlob.Bytes, -1, maxFinalEnvelopeBytes,
	)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(idxRaw[:cap(idxRaw)])

	var idx EncryptedBlobIndex
	dec := json.NewDecoder(bytes.NewReader(idxRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		return nil, fmt.Errorf("解析加密索引块失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("加密索引块末尾存在多余内容")
	}
	if idx.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("加密索引 schema_version=%d 不匹配", idx.SchemaVersion)
	}
	if idx.EnvelopeID != env.EnvelopeID {
		return nil, fmt.Errorf("加密索引 envelope_id(%s) 与外层信封(%s) 不一致", idx.EnvelopeID, env.EnvelopeID)
	}
	if !strings.HasPrefix(idx.FinalID, "sha256:") || !isValidSHA256Hex(strings.TrimPrefix(idx.FinalID, "sha256:")) {
		return nil, fmt.Errorf("加密索引 final_id 格式非法：%q", idx.FinalID)
	}

	// 先全量校验索引条目合法性、密文块双射关系并定位 manifest.json，避免非法归档预先解密大体积数据块。
	seenBlobs := map[string]bool{FinalBlobIndexName: true}
	entryByLogical := make(map[string]EncryptedBlobEntry, len(idx.Entries))
	var manifestEntry *EncryptedBlobEntry
	for i := range idx.Entries {
		entry := idx.Entries[i]
		bDigest, ok := blobMap[entry.BlobName]
		if !isSafeFlatFileName(entry.BlobName) || !ok {
			return nil, fmt.Errorf("加密索引引用了不存在或非法的密文块 %q", entry.BlobName)
		}
		if seenBlobs[entry.BlobName] {
			return nil, fmt.Errorf("加密索引重复引用密文块 %q", entry.BlobName)
		}
		if !isSafeFlatFileName(entry.LogicalPath) || entry.LogicalPath == FinalEnvelopeFileName {
			return nil, fmt.Errorf("加密索引包含非法逻辑文件名 %q", entry.LogicalPath)
		}
		maxPlainBytes := bDigest.Bytes - minEncryptedBlobBytes
		if entry.PlainBytes < 0 || entry.PlainBytes > maxPlainBytes {
			return nil, fmt.Errorf("加密索引文件 %s 声明长度非法：%d（密文长度 %d）", entry.LogicalPath, entry.PlainBytes, bDigest.Bytes)
		}
		if !isValidSHA256Hex(entry.PlainSHA256) {
			return nil, fmt.Errorf("加密索引文件 %s 明文 SHA-256 格式非法：%q", entry.LogicalPath, entry.PlainSHA256)
		}
		if _, dup := entryByLogical[entry.LogicalPath]; dup {
			return nil, fmt.Errorf("加密索引包含重复逻辑文件名 %q", entry.LogicalPath)
		}
		seenBlobs[entry.BlobName] = true
		entryByLogical[entry.LogicalPath] = entry
		if entry.LogicalPath == ManifestFileName {
			manifestEntry = &idx.Entries[i]
		}
	}
	if len(seenBlobs) != len(blobMap) {
		return nil, errors.New("加密终审目录存在未登记在内部索引中的孤立密文块")
	}
	if manifestEntry == nil {
		return nil, errors.New("加密终审索引缺少 manifest.json")
	}
	if manifestEntry.PlainBytes > maxFinalEnvelopeBytes {
		return nil, fmt.Errorf("内层 manifest.json 声明大小过大（%d 字节，上限 %d 字节）", manifestEntry.PlainBytes, maxFinalEnvelopeBytes)
	}

	memFiles := make(map[string][]byte, len(idx.Entries))
	cleanup := func() {
		for k, b := range memFiles {
			ZeroBytes(b[:cap(b)])
			delete(memFiles, k)
		}
	}

	// 优先解密并校验内层 manifest.json 与索引/清单一致性，再解密其余数据文件。
	mBlob := blobMap[manifestEntry.BlobName]
	mRaw, err := decryptVerifiedBlobToMemory(
		filepath.Join(finalDir, manifestEntry.BlobName),
		key, env.EnvelopeID, manifestEntry.BlobName,
		mBlob.SHA256, mBlob.Bytes, manifestEntry.PlainBytes, 0,
	)
	if err != nil {
		return nil, err
	}
	memFiles[ManifestFileName] = mRaw
	mSum := sha256.Sum256(mRaw)
	if int64(len(mRaw)) != manifestEntry.PlainBytes || !strings.EqualFold(hex.EncodeToString(mSum[:]), manifestEntry.PlainSHA256) {
		cleanup()
		return nil, errors.New("内层 manifest.json 明文摘要校验失败")
	}
	manifest, err := ParseManifest(mRaw)
	if err != nil {
		cleanup()
		return nil, err
	}
	listed, err := validateManifestSemantics(manifest)
	if err != nil {
		cleanup()
		return nil, err
	}
	if !manifest.Final || manifest.FinalID != idx.FinalID {
		cleanup()
		return nil, fmt.Errorf("内层 manifest.json 终审身份与加密索引不匹配（final=%v, final_id=%s）", manifest.Final, manifest.FinalID)
	}
	if len(listed)+1 != len(idx.Entries) {
		cleanup()
		return nil, fmt.Errorf("加密终审文件数(%d)与内层 manifest.files(%d) 不一致", len(idx.Entries)-1, len(listed))
	}
	for _, fd := range manifest.Files {
		entry, ok := entryByLogical[fd.Path]
		if !ok {
			cleanup()
			return nil, fmt.Errorf("加密终审缺少内层 manifest 声明的文件 %s", fd.Path)
		}
		if entry.PlainBytes != fd.Bytes || !strings.EqualFold(entry.PlainSHA256, fd.SHA256) {
			cleanup()
			return nil, fmt.Errorf("加密索引文件 %s 摘要或大小与内层 manifest.json 不一致", fd.Path)
		}
	}

	for _, fd := range manifest.Files {
		entry := entryByLogical[fd.Path]
		bDigest := blobMap[entry.BlobName]
		raw, derr := decryptVerifiedBlobToMemory(
			filepath.Join(finalDir, entry.BlobName),
			key, env.EnvelopeID, entry.BlobName,
			bDigest.SHA256, bDigest.Bytes, entry.PlainBytes, 0,
		)
		if derr != nil {
			cleanup()
			return nil, derr
		}
		memFiles[fd.Path] = raw
		sum := sha256.Sum256(raw)
		if int64(len(raw)) != fd.Bytes || !strings.EqualFold(hex.EncodeToString(sum[:]), fd.SHA256) {
			cleanup()
			return nil, fmt.Errorf("内层文件 %s 摘要或大小与 manifest.json 不一致", fd.Path)
		}
		pf, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("内层 Parquet 文件 %s 结构损坏：%w", fd.Path, err)
		}
		if pf.NumRows() != fd.Rows {
			cleanup()
			return nil, fmt.Errorf("内层 Parquet 文件 %s 行数不符：期望 %d，实际 %d", fd.Path, fd.Rows, pf.NumRows())
		}
	}

	return &FinalArchiveReader{
		envelope: env,
		manifest: manifest,
		parquet:  listed,
		files:    memFiles,
	}, nil
}

// Manifest 返回内层 manifest.json 的深拷贝副本；若读取器为空或已关闭则返回零值。
func (r *FinalArchiveReader) Manifest() Manifest {
	if r == nil {
		return Manifest{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return Manifest{}
	}
	return cloneManifest(r.manifest)
}

func cloneManifest(m Manifest) Manifest {
	cp := m
	if m.Datasets != nil {
		cp.Datasets = make([]DatasetManifest, len(m.Datasets))
		for i, ds := range m.Datasets {
			cp.Datasets[i] = cloneDatasetManifest(ds)
		}
	}
	if m.TaskBindings != nil {
		cp.TaskBindings = append([]TaskBinding(nil), m.TaskBindings...)
	}
	if m.TagPITStatus != nil {
		cp.TagPITStatus = make(map[string]TagPITStatus, len(m.TagPITStatus))
		for k, v := range m.TagPITStatus {
			cp.TagPITStatus[k] = v
		}
	}
	if m.GapsSummary.Datasets != nil {
		cp.GapsSummary.Datasets = append([]DatasetGapSummary(nil), m.GapsSummary.Datasets...)
	}
	if m.GapsSummary.Unrecoverable != nil {
		cp.GapsSummary.Unrecoverable = append([]UnrecoverableGap(nil), m.GapsSummary.Unrecoverable...)
	}
	if m.Files != nil {
		cp.Files = append([]FileDigest(nil), m.Files...)
	}
	return cp
}

// OpenParquet 基于内存字节缓冲直接打开清单内指定的 Parquet 文件，返回 *parquet.File 及其明文字节长度。
// 返回的 *parquet.File 通过受锁包装器读取内存缓冲：与 Close() 并发调用无数据竞争，Close() 后继续读页将明确返回已关闭错误。
func (r *FinalArchiveReader) OpenParquet(name string) (*parquet.File, int64, error) {
	if r == nil {
		return nil, 0, errors.New("加密终审读取器不能为空")
	}
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, 0, errFinalReaderClosed
	}
	if !isSafeFlatFileName(name) || !strings.HasSuffix(strings.ToLower(name), ".parquet") {
		r.mu.RUnlock()
		return nil, 0, fmt.Errorf("非法 Parquet 文件名 %q", name)
	}
	if _, ok := r.parquet[name]; !ok {
		r.mu.RUnlock()
		return nil, 0, fmt.Errorf("终审快照清单中不存在 Parquet 文件 %q", name)
	}
	raw, ok := r.files[name]
	if !ok {
		r.mu.RUnlock()
		return nil, 0, fmt.Errorf("终审快照内存缓冲缺少文件 %q", name)
	}
	size := int64(len(raw))
	r.mu.RUnlock()

	// 先释放 RLock 再由 parquet.OpenFile 通过 lockedArchiveReaderAt 每次按需加读锁，
	// 避免同协程重入 RLock 与写锁排队发生死锁。
	pf, err := parquet.OpenFile(&lockedArchiveReaderAt{r: r, name: name}, size)
	if err != nil {
		return nil, 0, fmt.Errorf("打开内存 Parquet %s 失败：%w", name, err)
	}
	return pf, size, nil
}

func (r *FinalArchiveReader) openParquetLocked(name string) (*parquet.File, int64, error) {
	if !isSafeFlatFileName(name) || !strings.HasSuffix(strings.ToLower(name), ".parquet") {
		return nil, 0, fmt.Errorf("非法 Parquet 文件名 %q", name)
	}
	if _, ok := r.parquet[name]; !ok {
		return nil, 0, fmt.Errorf("终审快照清单中不存在 Parquet 文件 %q", name)
	}
	raw, ok := r.files[name]
	if !ok {
		return nil, 0, fmt.Errorf("终审快照内存缓冲缺少文件 %q", name)
	}
	pf, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, 0, fmt.Errorf("打开内存 Parquet %s 失败：%w", name, err)
	}
	return pf, int64(len(raw)), nil
}

// LoadDatasetPanel 复用面板加载逻辑从内存 Parquet 流直接构造 *LoadedPanel，全程零磁盘明文 I/O。
func (r *FinalArchiveReader) LoadDatasetPanel(datasetID, bar string, opts PanelLoadOptions) (*LoadedPanel, error) {
	if r == nil {
		return nil, errors.New("加密终审读取器不能为空")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, errFinalReaderClosed
	}
	return loadDatasetPanelWithManifest(r.envelope.EnvelopeID, r.manifest, datasetID, bar, opts, func(fileName string, reqCols []string, onRow func(BarRow) error) error {
		pf, _, err := r.openParquetLocked(fileName)
		if err != nil {
			return err
		}
		_, err = readBarsFromParquetFile(pf, fileName, reqCols, onRow)
		return err
	})
}

// ReadFile 返回清单内指定逻辑文件解密明文的独立拷贝（避免调用方修改污染内部缓冲）。
func (r *FinalArchiveReader) ReadFile(name string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("加密终审读取器不能为空")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, errFinalReaderClosed
	}
	if !isSafeFlatFileName(name) {
		return nil, fmt.Errorf("终审快照文件名非法：%q", name)
	}
	raw, ok := r.files[name]
	if !ok {
		return nil, fmt.Errorf("终审快照中不存在文件 %q", name)
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return cp, nil
}

// Close 原地清零读取器持有的全部内存明文缓冲并释放引用；重复调用安全且幂等。
func (r *FinalArchiveReader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	for k, b := range r.files {
		ZeroBytes(b[:cap(b)])
		delete(r.files, k)
	}
	r.files = nil
	r.parquet = nil
	r.manifest = Manifest{}
}
