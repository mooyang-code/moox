package snapshotexport

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/mooyang-code/moox/packages/snapshot"
)

// finalEncryptSink 管理一次终审导出期间的流式加密输出（零明文落盘）：
// 每次导出生成全新 32 字节随机盐与派生密钥，所有终审文件均直接通过分块 AES-256-GCM 写入
// <stageDir>/blob_XXXX.enc，外层仅写出不含行情与标的名的 final_envelope.json。
type finalEncryptSink struct {
	stageDir   string
	envelopeID string
	finalID    string
	key        []byte
	saltB64    string
	scryptN    int
	scryptR    int
	scryptP    int
	chunkBytes int
	nextBlob   int
	blobs      []snapshot.EncryptedBlobDigest
	entries    []snapshot.EncryptedBlobEntry
}

func newFinalEncryptSink(stageDir, finalID string, passphrase []byte) (*finalEncryptSink, error) {
	envelopeID, err := snapshot.NewRandomEnvelopeID()
	if err != nil {
		return nil, err
	}
	salt, err := snapshot.NewRandomSalt()
	if err != nil {
		return nil, err
	}
	key, err := snapshot.DeriveFinalKey(passphrase, salt, snapshot.DefaultScryptN, snapshot.DefaultScryptR, snapshot.DefaultScryptP)
	if err != nil {
		return nil, err
	}
	return &finalEncryptSink{
		stageDir:   stageDir,
		envelopeID: envelopeID,
		finalID:    finalID,
		key:        key,
		saltB64:    base64.StdEncoding.EncodeToString(salt),
		scryptN:    snapshot.DefaultScryptN,
		scryptR:    snapshot.DefaultScryptR,
		scryptP:    snapshot.DefaultScryptP,
		chunkBytes: snapshot.DefaultFinalChunkBytes,
		nextBlob:   1, // blob_0000.enc 保留给内部加密索引
	}, nil
}

func (s *finalEncryptSink) close() {
	if s != nil {
		snapshot.ZeroBytes(s.key)
	}
}

func (s *finalEncryptSink) openBlob(logicalPath string) (blobName string, w *snapshot.EncryptedBlobWriter, err error) {
	blobName = fmt.Sprintf("blob_%04d.enc", s.nextBlob)
	s.nextBlob++
	fullPath := filepath.Join(s.stageDir, blobName)
	w, err = snapshot.CreateEncryptedBlobFile(fullPath, s.key, s.envelopeID, blobName, s.chunkBytes, 0o600)
	if err != nil {
		return "", nil, err
	}
	return blobName, w, nil
}

func (s *finalEncryptSink) recordBlob(logicalPath string, sum snapshot.EncryptedBlobSummary) {
	s.blobs = append(s.blobs, snapshot.EncryptedBlobDigest{
		Name:   sum.BlobName,
		SHA256: sum.CipherSHA256,
		Bytes:  sum.CipherBytes,
	})
	s.entries = append(s.entries, snapshot.EncryptedBlobEntry{
		BlobName:    sum.BlobName,
		LogicalPath: logicalPath,
		PlainSHA256: sum.PlainSHA256,
		PlainBytes:  sum.PlainBytes,
	})
}

func (s *finalEncryptSink) writeBytes(logicalPath string, data []byte) error {
	_, bw, err := s.openBlob(logicalPath)
	if err != nil {
		return err
	}
	if _, err := bw.Write(data); err != nil {
		bw.Abort()
		return err
	}
	sum, err := bw.Close()
	if err != nil {
		return err
	}
	s.recordBlob(logicalPath, sum)
	return nil
}

func (s *finalEncryptSink) finalizeEnvelope() (snapshot.FinalEnvelope, error) {
	idx := snapshot.EncryptedBlobIndex{
		SchemaVersion: snapshot.SchemaVersion,
		EnvelopeID:    s.envelopeID,
		FinalID:       s.finalID,
		Entries:       s.entries,
	}
	idxRaw, err := json.Marshal(idx)
	if err != nil {
		return snapshot.FinalEnvelope{}, fmt.Errorf("编码加密终审索引失败：%w", err)
	}
	defer snapshot.ZeroBytes(idxRaw)
	idxPath := filepath.Join(s.stageDir, snapshot.FinalBlobIndexName)
	bw, err := snapshot.CreateEncryptedBlobFile(idxPath, s.key, s.envelopeID, snapshot.FinalBlobIndexName, s.chunkBytes, 0o600)
	if err != nil {
		return snapshot.FinalEnvelope{}, err
	}
	if _, err := bw.Write(idxRaw); err != nil {
		bw.Abort()
		return snapshot.FinalEnvelope{}, err
	}
	idxSum, err := bw.Close()
	if err != nil {
		return snapshot.FinalEnvelope{}, err
	}

	allBlobs := make([]snapshot.EncryptedBlobDigest, 0, len(s.blobs)+1)
	allBlobs = append(allBlobs, snapshot.EncryptedBlobDigest{
		Name:   idxSum.BlobName,
		SHA256: idxSum.CipherSHA256,
		Bytes:  idxSum.CipherBytes,
	})
	allBlobs = append(allBlobs, s.blobs...)

	env := snapshot.FinalEnvelope{
		SchemaVersion: snapshot.SchemaVersion,
		Format:        snapshot.FinalEncryptedFormat,
		EnvelopeID:    s.envelopeID,
		KDF: snapshot.FinalKDFParams{
			Name:    snapshot.FinalKDFName,
			N:       s.scryptN,
			R:       s.scryptR,
			P:       s.scryptP,
			SaltB64: s.saltB64,
		},
		Cipher:     snapshot.FinalCipherName,
		ChunkBytes: s.chunkBytes,
		Blobs:      allBlobs,
	}
	env.CiphertextSHA256 = snapshot.ComputeCiphertextSHA256(env.Blobs)
	if err := snapshot.WriteFinalEnvelope(filepath.Join(s.stageDir, snapshot.FinalEnvelopeFileName), env, 0o600); err != nil {
		return snapshot.FinalEnvelope{}, err
	}
	return env, nil
}

// ---------------------------------------------------------------- 外排加密临时分片（保证 --final-encrypt 期间连临时目录也零明文落盘）

type encryptedSpillWriter struct {
	cols []snapshot.ColumnSchema
	bw   *snapshot.EncryptedBlobWriter
	buf  *bufio.Writer
	tmp  [8]byte
}

func createEncryptedSpillWriter(path string, key []byte, blobName string, cols []snapshot.ColumnSchema) (*encryptedSpillWriter, error) {
	bw, err := snapshot.CreateEncryptedBlobFile(path, key, "ephemeral-spill", blobName, snapshot.DefaultFinalChunkBytes, 0o600)
	if err != nil {
		return nil, err
	}
	return &encryptedSpillWriter{
		cols: cols,
		bw:   bw,
		buf:  bufio.NewWriterSize(bw, 64*1024),
	}, nil
}

func (w *encryptedSpillWriter) writeString(s string) error {
	binary.LittleEndian.PutUint32(w.tmp[:4], uint32(len(s)))
	if _, err := w.buf.Write(w.tmp[:4]); err != nil {
		return err
	}
	_, err := w.buf.WriteString(s)
	return err
}

func (w *encryptedSpillWriter) WriteRow(row snapshot.BarRow) error {
	if len(row.Values) != len(w.cols) {
		return fmt.Errorf("加密分片列数不匹配：%d vs %d", len(row.Values), len(w.cols))
	}
	binary.LittleEndian.PutUint64(w.tmp[:8], uint64(row.BarStart))
	if _, err := w.buf.Write(w.tmp[:8]); err != nil {
		return err
	}
	if err := w.writeString(row.SubjectID); err != nil {
		return err
	}
	if err := w.writeString(row.SeriesTag); err != nil {
		return err
	}
	for i, col := range w.cols {
		v := row.Values[i]
		if v.Null {
			if err := w.buf.WriteByte(0); err != nil {
				return err
			}
			continue
		}
		if err := w.buf.WriteByte(1); err != nil {
			return err
		}
		switch col.Type {
		case snapshot.ColumnTypeDouble:
			binary.LittleEndian.PutUint64(w.tmp[:8], math.Float64bits(v.Float))
			if _, err := w.buf.Write(w.tmp[:8]); err != nil {
				return err
			}
		case snapshot.ColumnTypeInt:
			binary.LittleEndian.PutUint64(w.tmp[:8], uint64(v.Int))
			if _, err := w.buf.Write(w.tmp[:8]); err != nil {
				return err
			}
		case snapshot.ColumnTypeBool:
			var b byte
			if v.Bool {
				b = 1
			}
			if err := w.buf.WriteByte(b); err != nil {
				return err
			}
		default:
			if err := w.writeString(v.Str); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *encryptedSpillWriter) Close() error {
	if err := w.buf.Flush(); err != nil {
		w.bw.Abort()
		return err
	}
	_, err := w.bw.Close()
	return err
}

func (w *encryptedSpillWriter) Abort() {
	if w != nil && w.bw != nil {
		w.bw.Abort()
	}
}

type encryptedSpillReader struct {
	cols []snapshot.ColumnSchema
	file *os.File
	buf  *bufio.Reader
	tmp  [8]byte
}

func openEncryptedSpillReader(path string, key []byte, blobName string, cols []snapshot.ColumnSchema) (*encryptedSpillReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	rd, err := snapshot.NewEncryptedBlobReader(f, key, "ephemeral-spill", blobName)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &encryptedSpillReader{
		cols: cols,
		file: f,
		buf:  bufio.NewReaderSize(rd, 64*1024),
	}, nil
}

func spillUnexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (r *encryptedSpillReader) readString() (string, error) {
	if _, err := io.ReadFull(r.buf, r.tmp[:4]); err != nil {
		return "", spillUnexpectedEOF(err)
	}
	n := binary.LittleEndian.Uint32(r.tmp[:4])
	if n == 0 {
		return "", nil
	}
	if n > 64*1024*1024 {
		return "", fmt.Errorf("加密分片字符串长度非法：%d", n)
	}
	b := make([]byte, int(n))
	if _, err := io.ReadFull(r.buf, b); err != nil {
		return "", spillUnexpectedEOF(err)
	}
	return string(b), nil
}

func (r *encryptedSpillReader) Next() (snapshot.BarRow, error) {
	if _, err := io.ReadFull(r.buf, r.tmp[:8]); err != nil {
		if errors.Is(err, io.EOF) {
			return snapshot.BarRow{}, io.EOF
		}
		return snapshot.BarRow{}, err
	}
	barStart := int64(binary.LittleEndian.Uint64(r.tmp[:8]))
	subjectID, err := r.readString()
	if err != nil {
		return snapshot.BarRow{}, err
	}
	seriesTag, err := r.readString()
	if err != nil {
		return snapshot.BarRow{}, err
	}
	vals := make([]snapshot.BarValue, len(r.cols))
	for i, col := range r.cols {
		flag, err := r.buf.ReadByte()
		if err != nil {
			return snapshot.BarRow{}, spillUnexpectedEOF(err)
		}
		if flag == 0 {
			vals[i] = snapshot.BarValue{Null: true}
			continue
		}
		switch col.Type {
		case snapshot.ColumnTypeDouble:
			if _, err := io.ReadFull(r.buf, r.tmp[:8]); err != nil {
				return snapshot.BarRow{}, spillUnexpectedEOF(err)
			}
			vals[i] = snapshot.BarValue{Float: math.Float64frombits(binary.LittleEndian.Uint64(r.tmp[:8]))}
		case snapshot.ColumnTypeInt:
			if _, err := io.ReadFull(r.buf, r.tmp[:8]); err != nil {
				return snapshot.BarRow{}, spillUnexpectedEOF(err)
			}
			vals[i] = snapshot.BarValue{Int: int64(binary.LittleEndian.Uint64(r.tmp[:8]))}
		case snapshot.ColumnTypeBool:
			b, err := r.buf.ReadByte()
			if err != nil {
				return snapshot.BarRow{}, spillUnexpectedEOF(err)
			}
			vals[i] = snapshot.BarValue{Bool: b != 0}
		default:
			str, err := r.readString()
			if err != nil {
				return snapshot.BarRow{}, err
			}
			vals[i] = snapshot.BarValue{Str: str}
		}
	}
	return snapshot.BarRow{
		BarStart:  barStart,
		SubjectID: subjectID,
		SeriesTag: seriesTag,
		Values:    vals,
	}, nil
}

func (r *encryptedSpillReader) Close() error {
	if r == nil || r.file == nil {
		return nil
	}
	return r.file.Close()
}
