package golden

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestStrategyCoreGoldenSuite(t *testing.T) {
	scenarios := AllScenarios()
	update := os.Getenv("UPDATE_STRATEGYCORE_GOLDEN") == "1"
	testdataDir := "testdata"
	checksumPath := filepath.Join(testdataDir, "checksums.json")

	if update {
		if err := os.MkdirAll(testdataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		checksums := make(map[string]string, len(scenarios))
		for _, sc := range scenarios {
			snap, err := sc.Run(context.Background())
			if err != nil {
				t.Errorf("场景 %s 运行失败：%v", sc.Name, err)
				continue
			}
			if sc.Verify != nil {
				if err := sc.Verify(snap); err != nil {
					t.Errorf("场景 %s 结构断言失败：%v", sc.Name, err)
					continue
				}
			}
			raw, err := MarshalCanonical(snap)
			if err != nil {
				t.Errorf("场景 %s 序列化失败：%v", sc.Name, err)
				continue
			}
			if err := os.WriteFile(filepath.Join(testdataDir, sc.Name+".json"), raw, 0o644); err != nil {
				t.Fatal(err)
			}
			checksums[sc.Name] = SHA256Hex(raw)
		}
		if t.Failed() {
			return
		}
		rawChecksums, err := json.MarshalIndent(checksums, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(checksumPath, append(rawChecksums, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	rawChecksums, err := os.ReadFile(checksumPath)
	if err != nil {
		t.Fatalf("读取对照样例校验清单失败：%v", err)
	}
	var wantChecksums map[string]string
	if err := json.Unmarshal(rawChecksums, &wantChecksums); err != nil {
		t.Fatalf("解析对照样例校验清单失败：%v", err)
	}

	seen := make(map[string]bool, len(scenarios))
	for _, sc := range scenarios {
		seen[sc.Name] = true
		t.Run(sc.Name, func(t *testing.T) {
			snap, err := sc.Run(context.Background())
			if err != nil {
				t.Fatalf("运行失败：%v", err)
			}
			if sc.Verify != nil {
				if err := sc.Verify(snap); err != nil {
					t.Fatalf("结构断言失败：%v", err)
				}
			}
			got, err := MarshalCanonical(snap)
			if err != nil {
				t.Fatalf("序列化失败：%v", err)
			}
			wantPath := filepath.Join(testdataDir, sc.Name+".json")
			want, err := os.ReadFile(wantPath)
			if err != nil {
				t.Fatalf("读取对照文件 %s 失败：%v", wantPath, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("场景 %s 输出与固化对照文件不一致（got sha256=%s, want sha256=%s）", sc.Name, SHA256Hex(got), SHA256Hex(want))
			}
			wantHash, ok := wantChecksums[sc.Name]
			if !ok {
				t.Fatalf("校验清单缺少场景 %s", sc.Name)
			}
			if gotHash := SHA256Hex(got); gotHash != wantHash {
				t.Fatalf("场景 %s SHA-256 校验失败：got=%s want=%s", sc.Name, gotHash, wantHash)
			}
		})
	}

	var extra []string
	for name := range wantChecksums {
		if !seen[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 {
		t.Fatalf("校验清单存在未覆盖的多余场景：%v", extra)
	}
}
