package tool

import (
	"bytes"
	"encoding/csv"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// TestRunEvalMixedCurrentAndObservedSameExpression 验证同一因子库内同时包含
// 表达式完全相同的 current 与 observed 因子时，无论排列顺序如何，离线 eval 都给出各自正确的截面排名。
func TestRunEvalMixedCurrentAndObservedSameExpression(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.yaml")
	libYAML := `
- factor_id: f_cur
  name: f_cur
  spec: |
    output: cs_rank(delay(close, 1))
- factor_id: f_obs
  name: f_obs
  spec: |
    cross_section_history: observed
    output: cs_rank(delay(close, 1))
`
	if err := os.WriteFile(libPath, []byte(libYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// bar 0..2 三只标的都在；bar 3 时 DELIST 退市（无真实行），但 delay(close,1) 在 bar 3 仍有 bar 2 的值 300。
	// 因此在 bar 3：
	//   - current 截面有 3 个有效值：BTC=102 (rank 1/3), ETH=202 (rank 2/3), DELIST=302 (rank 1)
	//   - observed 截面排除无源行的 DELIST，只有 2 个有效值：BTC=102 (rank 0.5), ETH=202 (rank 1.0)
	csvPath := filepath.Join(dir, "bars.csv")
	csvText := "data_time,subject_id,series_tag,close\n" +
		"2025-01-01T00:00:00Z,BTC,spot,100\n" +
		"2025-01-01T00:00:00Z,ETH,spot,200\n" +
		"2025-01-01T00:00:00Z,DELIST,spot,300\n" +
		"2025-01-01T01:00:00Z,BTC,spot,101\n" +
		"2025-01-01T01:00:00Z,ETH,spot,201\n" +
		"2025-01-01T01:00:00Z,DELIST,spot,301\n" +
		"2025-01-01T02:00:00Z,BTC,spot,102\n" +
		"2025-01-01T02:00:00Z,ETH,spot,202\n" +
		"2025-01-01T02:00:00Z,DELIST,spot,302\n" +
		"2025-01-01T03:00:00Z,BTC,spot,103\n" +
		"2025-01-01T03:00:00Z,ETH,spot,203\n"
	if err := os.WriteFile(csvPath, []byte(csvText), 0o644); err != nil {
		t.Fatal(err)
	}

	orders := [][]string{
		{"f_cur", "f_obs"},
		{"f_obs", "f_cur"},
	}
	for _, order := range orders {
		var out bytes.Buffer
		if err := RunEval(EvalOptions{
			Library:   libPath,
			Input:     csvPath,
			Freq:      "1h",
			Workers:   1,
			FactorIDs: order,
		}, &out); err != nil {
			t.Fatalf("order %v RunEval failed: %v", order, err)
		}
		recs, err := csv.NewReader(&out).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		colIdx := map[string]int{}
		for i, h := range recs[0] {
			colIdx[h] = i
		}
		foundBTC := false
		for _, rec := range recs[1:] {
			if rec[0] != "2025-01-01T03:00:00Z" || rec[1] != "BTC" {
				continue
			}
			foundBTC = true
			gotCur, err := strconv.ParseFloat(rec[colIdx["f_cur"]], 64)
			if err != nil {
				t.Fatal(err)
			}
			gotObs, err := strconv.ParseFloat(rec[colIdx["f_obs"]], 64)
			if err != nil {
				t.Fatal(err)
			}
			wantCur := 1.0 / 3.0
			wantObs := 0.5
			if gotCur < wantCur-1e-12 || gotCur > wantCur+1e-12 {
				t.Fatalf("order %v BTC@03:00 f_cur = %v, want %v", order, gotCur, wantCur)
			}
			if gotObs < wantObs-1e-12 || gotObs > wantObs+1e-12 {
				t.Fatalf("order %v BTC@03:00 f_obs = %v, want %v", order, gotObs, wantObs)
			}
		}
		if !foundBTC {
			t.Fatalf("order %v missing BTC@03:00 row", order)
		}
	}
}
