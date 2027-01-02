// Package binancevision 提供 Binance Vision 官方历史行情归档包（ZIP/CSV/.CHECKSUM）的纯 Go 流式解析、
// SHA-256 校验、防压缩炸弹限流与时间戳对齐工具。
//
// 支持的数据集类型：
//   - klines：现货（spot，2025-01-01 前 13 位毫秒、2025-01-01 起 16 位微秒，无表头或带表头）与 U 本位永续（um，带表头或无表头 13 位毫秒）；
//   - fundingRate：U 本位永续月度资金费率归档；
//   - metrics：U 本位永续日度 5m 持仓量与多空比归档（收盘采样时刻 create_time 对齐后减 5m 换算为 bar_start）。
package binancevision

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// MaxDecompressedBytes 是单个 ZIP 归档解压流允许读取的最大字节数（512 MiB），防止 zip bomb 耗尽内存或磁盘流。
	MaxDecompressedBytes int64 = 512 << 20
)

var (
	// ErrInvalidChecksum 表示 .CHECKSUM 文件为空或格式非法。
	ErrInvalidChecksum = errors.New("binancevision: CHECKSUM 文件格式非法")
	// ErrChecksumMismatch 表示 ZIP 原始字节的 SHA-256 与 .CHECKSUM 声明不一致。
	ErrChecksumMismatch = errors.New("binancevision: ZIP 文件 SHA-256 校验不匹配")
	// ErrDecompressedTooLarge 表示 ZIP 解压后字节数超过 512 MiB 安全上限。
	ErrDecompressedTooLarge = errors.New("binancevision: ZIP 解压大小超过 512 MiB 上限")
	// ErrInvalidArchive 表示 ZIP 归档结构非法（无 CSV 文件或包含多个文件条目）。
	ErrInvalidArchive = errors.New("binancevision: ZIP 归档结构非法")
)

// ParseChecksum 解析 Binance Vision 的 .CHECKSUM 文本内容，返回小写 64 位十六进制 SHA-256 摘要及可选文件名。
// 官方格式示例：
//
//	e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  BTCUSDT-1m-2025-01-01.zip
func ParseChecksum(raw string) (sha256Hex string, filename string, err error) {
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	var found bool
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if found {
			return "", "", fmt.Errorf("%w: 包含多行校验记录", ErrInvalidChecksum)
		}
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) > 2 {
			return "", "", fmt.Errorf("%w: %q", ErrInvalidChecksum, line)
		}
		digest := strings.ToLower(strings.TrimSpace(fields[0]))
		if len(digest) != sha256.Size*2 {
			return "", "", fmt.Errorf("%w: SHA-256 长度应为 64 位十六进制，实际 %d 位", ErrInvalidChecksum, len(digest))
		}
		if _, decodeErr := hex.DecodeString(digest); decodeErr != nil {
			return "", "", fmt.Errorf("%w: SHA-256 含非十六进制字符: %v", ErrInvalidChecksum, decodeErr)
		}
		sha256Hex = digest
		if len(fields) == 2 {
			filename = strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		}
		found = true
	}
	if !found {
		return "", "", fmt.Errorf("%w: 内容为空", ErrInvalidChecksum)
	}
	return sha256Hex, filename, nil
}

// VerifyBytesChecksum 校验内存中 ZIP 原始字节的 SHA-256 与 .CHECKSUM 文本完全一致。
// expectedName 非空且 .CHECKSUM 中声明了文件名时，同时核对基础文件名一致。
func VerifyBytesChecksum(zipBytes []byte, checksumText string, expectedName string) error {
	wantHex, declaredName, err := ParseChecksum(checksumText)
	if err != nil {
		return err
	}
	if err := checkDeclaredFilename(declaredName, expectedName); err != nil {
		return err
	}
	sum := sha256.Sum256(zipBytes)
	gotHex := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(gotHex), []byte(wantHex)) != 1 {
		return fmt.Errorf("%w: 期望 %s，实际 %s", ErrChecksumMismatch, wantHex, gotHex)
	}
	return nil
}

// VerifyFileChecksum 流式计算本地 ZIP 文件原始字节的 SHA-256，并与本地 .CHECKSUM 文件严格核验。
func VerifyFileChecksum(zipPath, checksumPath string) error {
	checksumRaw, err := os.ReadFile(checksumPath)
	if err != nil {
		return fmt.Errorf("读取 CHECKSUM 文件 %s 失败: %w", checksumPath, err)
	}
	wantHex, declaredName, err := ParseChecksum(string(checksumRaw))
	if err != nil {
		return fmt.Errorf("解析 CHECKSUM 文件 %s 失败: %w", checksumPath, err)
	}
	if err := checkDeclaredFilename(declaredName, filepath.Base(zipPath)); err != nil {
		return err
	}
	f, err := os.Open(zipPath)
	if err != nil {
		return fmt.Errorf("打开 ZIP 文件 %s 失败: %w", zipPath, err)
	}
	defer f.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return fmt.Errorf("计算 ZIP 文件 %s SHA-256 失败: %w", zipPath, err)
	}
	gotHex := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotHex), []byte(wantHex)) != 1 {
		return fmt.Errorf("%w: %s 期望 %s，实际 %s", ErrChecksumMismatch, filepath.Base(zipPath), wantHex, gotHex)
	}
	return nil
}

func checkDeclaredFilename(declared, expected string) error {
	declared = strings.TrimSpace(declared)
	expected = strings.TrimSpace(expected)
	if declared == "" || expected == "" {
		return nil
	}
	if !strings.EqualFold(filepath.Base(declared), filepath.Base(expected)) {
		return fmt.Errorf("%w: CHECKSUM 声明文件 %q 与目标文件 %q 不一致", ErrChecksumMismatch, filepath.Base(declared), filepath.Base(expected))
	}
	return nil
}

// OpenZipCSV 从已打开的ReaderAt 打开单个 CSV 条目的解压读取流，强制施加 512 MiB 解压字节上限（不信任伪造的头部长度）。
func OpenZipCSV(r io.ReaderAt, size int64) (io.ReadCloser, error) {
	return openZipCSVWithCloser(r, size, nil)
}

// OpenZipCSVBytes 从内存 ZIP 字节切片打开单个 CSV 条目的受限解压流；若提供 checksumText 非空则先做 SHA-256 校验。
func OpenZipCSVBytes(zipBytes []byte, checksumText string, expectedName string) (io.ReadCloser, error) {
	if strings.TrimSpace(checksumText) != "" {
		if err := VerifyBytesChecksum(zipBytes, checksumText, expectedName); err != nil {
			return nil, err
		}
	}
	return OpenZipCSV(bytes.NewReader(zipBytes), int64(len(zipBytes)))
}

// OpenZipCSVFile 打开本地 ZIP 归档中的唯一 CSV 流；checksumPath 非空时在解压前强制核验原始字节 SHA-256。
func OpenZipCSVFile(zipPath, checksumPath string) (io.ReadCloser, error) {
	if strings.TrimSpace(checksumPath) != "" {
		if err := VerifyFileChecksum(zipPath, checksumPath); err != nil {
			return nil, err
		}
	}
	f, err := os.Open(zipPath)
	if err != nil {
		return nil, fmt.Errorf("打开 ZIP 文件 %s 失败: %w", zipPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("读取 ZIP 文件 %s 状态失败: %w", zipPath, err)
	}
	rc, err := openZipCSVWithCloser(f, info.Size(), f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return rc, nil
}

func openZipCSVWithCloser(r io.ReaderAt, size int64, underlying io.Closer) (io.ReadCloser, error) {
	if size <= 0 {
		return nil, fmt.Errorf("%w: 文件大小非正 (%d)", ErrInvalidArchive, size)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArchive, err)
	}
	var target *zip.File
	for _, entry := range zr.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		if target != nil {
			return nil, fmt.Errorf("%w: 包含多个文件条目（%s 与 %s）", ErrInvalidArchive, target.Name, entry.Name)
		}
		target = entry
	}
	if target == nil {
		return nil, fmt.Errorf("%w: 归档内没有数据文件", ErrInvalidArchive)
	}
	if target.UncompressedSize64 > uint64(MaxDecompressedBytes) {
		return nil, fmt.Errorf("%w: 声明解压大小 %d 字节（上限 %d 字节）", ErrDecompressedTooLarge, target.UncompressedSize64, MaxDecompressedBytes)
	}
	entryRC, err := target.Open()
	if err != nil {
		return nil, fmt.Errorf("打开 ZIP 条目 %s 失败: %w", target.Name, err)
	}
	return &maxBytesReadCloser{
		rc:         entryRC,
		underlying: underlying,
		limit:      MaxDecompressedBytes,
	}, nil
}

type maxBytesReadCloser struct {
	rc         io.ReadCloser
	underlying io.Closer
	limit      int64
	readBytes  int64
}

func (m *maxBytesReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	remaining := m.limit - m.readBytes
	// 最多允许多读 1 字节用于精确探测是否超出上限，绝不静默截断为 io.EOF。
	maxRead := remaining + 1
	if maxRead <= 0 {
		return 0, fmt.Errorf("%w: 已超过 %d 字节", ErrDecompressedTooLarge, m.limit)
	}
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := m.rc.Read(p)
	m.readBytes += int64(n)
	if m.readBytes > m.limit {
		return 0, fmt.Errorf("%w: 实际解压超过 %d 字节", ErrDecompressedTooLarge, m.limit)
	}
	return n, err
}

func (m *maxBytesReadCloser) Close() error {
	err1 := m.rc.Close()
	var err2 error
	if m.underlying != nil {
		err2 = m.underlying.Close()
	}
	return errors.Join(err1, err2)
}
