package command

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/seriesformat"
	"github.com/mooyang-code/moox/modules/cli/internal/seriesimport/runner"
	"github.com/mooyang-code/moox/packages/storagepolicy"
)

var packNow = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

// writePack 写一个导入包：每个标的 rows 行 5m 数据，最后一根在 now - lastAge。
func writePack(t *testing.T, subjects map[string]int, lastAge time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "5m"), 0o755); err != nil {
		t.Fatal(err)
	}
	pack := importPack{SpaceID: "crypto", DatasetID: "dataset_x", Freq: "5m", SeriesTag: "venue:binance|market:swap|source:swap_http"}
	last := packNow.Add(-lastAge).Truncate(5 * time.Minute)
	for subject, rows := range subjects {
		var body strings.Builder
		body.WriteString("data_time,close,volume\n")
		first := last.Add(-time.Duration(rows-1) * 5 * time.Minute)
		for i := 0; i < rows; i++ {
			fmt.Fprintf(&body, "%s,%d,%d\n", first.Add(time.Duration(i)*5*time.Minute).Format(time.RFC3339), 100+i, i)
		}
		path := filepath.Join(dir, "5m", subject+".csv")
		if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body.String()))
		pack.Files = append(pack.Files, importPackFile{SubjectID: subject, File: "5m/" + subject + ".csv", Rows: rows,
			FirstUTC: first.Format(time.RFC3339), LastUTC: last.Format(time.RFC3339), SHA256: hex.EncodeToString(sum[:])})
	}
	raw, _ := json.Marshal(pack)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// preflight 复现 runImportCommand 里的导入包预检：校验扫描 + 清单核对。
func preflight(t *testing.T, dir string, limits importPackLimits) []string {
	t.Helper()
	pack, err := loadImportPack(dir)
	if err != nil {
		t.Fatal(err)
	}
	validPaths, validEntries, problems := checkImportPackFiles(pack)
	var summary runner.Summary
	if len(validPaths) > 0 {
		summary, err = runner.Run(t.Context(), runner.Request{
			Space: pack.SpaceID, Dataset: pack.DatasetID, Freq: pack.Freq, Paths: validPaths, Step: 5 * time.Minute, DryRun: true,
		}, runner.Meta{Fields: []seriesformat.Field{{Name: "close", Type: seriesformat.TypeDouble}, {Name: "volume", Type: seriesformat.TypeDouble}}}, nil, nil)
		if err != nil {
			t.Fatalf("校验扫描：%v", err)
		}
		problems = append(problems, checkImportPack(pack, validEntries, summary, limits)...)
	}
	return problems
}

func thirtyDay() storagepolicy.Period { return storagepolicy.Period{Duration: 35 * 24 * time.Hour} }

func TestImportPackPreflightAcceptsAValidPack(t *testing.T) {
	dir := writePack(t, map[string]int{"BTC-USDT": 80, "ETH-USDT": 60}, 3*24*time.Hour)
	if problems := preflight(t, dir, importPackLimits{Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 50}); len(problems) != 0 {
		t.Fatalf("合格的包不应有问题：%v", problems)
	}
}

func TestImportPackPreflightAcceptsGzipCSVFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "5m"), 0o755); err != nil {
		t.Fatal(err)
	}
	last := packNow.Add(-3 * 24 * time.Hour).Truncate(5 * time.Minute)
	rows := 60
	first := last.Add(-time.Duration(rows-1) * 5 * time.Minute)
	var csvBody strings.Builder
	csvBody.WriteString("data_time,close,volume\n")
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&csvBody, "%s,%d,%d\n", first.Add(time.Duration(i)*5*time.Minute).Format(time.RFC3339), 100+i, i)
	}
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	if _, err := gzw.Write([]byte(csvBody.String())); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	gzPath := filepath.Join(dir, "5m", "BTC-USDT.csv.gz")
	if err := os.WriteFile(gzPath, gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(gzBuf.Bytes())
	pack := importPack{
		SpaceID: "crypto", DatasetID: "dataset_x", Freq: "5m", SeriesTag: "venue:binance|market:swap|source:swap_http",
		Files: []importPackFile{{
			SubjectID: "BTC-USDT", File: "5m/BTC-USDT.csv.gz", Rows: rows,
			FirstUTC: first.Format(time.RFC3339), LastUTC: last.Format(time.RFC3339), SHA256: hex.EncodeToString(sum[:]),
		}},
	}
	raw, _ := json.Marshal(pack)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if problems := preflight(t, dir, importPackLimits{Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 50}); len(problems) != 0 {
		t.Fatalf(".csv.gz 导入包预检不应报错：%v", problems)
	}
}

func TestImportPackPreflightEnforcesTheHardConstraints(t *testing.T) {
	cases := []struct {
		name    string
		age     time.Duration
		rows    int
		limits  importPackLimits
		wantErr string
	}{
		{"最后一根太新", 36 * time.Hour, 60, importPackLimits{MinRows: 50}, "不足"},
		{"缺口超过 30 天", 31 * 24 * time.Hour, 60, importPackLimits{MinRows: 50}, "缺口上限"},
		{"缺口超过保留期减一天", 20 * 24 * time.Hour, 60, importPackLimits{MinRows: 50, Retention: storagepolicy.Period{Duration: 8 * 24 * time.Hour}, RetentionKnown: true}, "缺口上限"},
		{"行数少于回看数量", 3 * 24 * time.Hour, 40, importPackLimits{MinRows: 50}, "回看数量"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writePack(t, map[string]int{"BTC-USDT": tc.rows}, tc.age)
			tc.limits.Now = packNow
			problems := preflight(t, dir, tc.limits)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.wantErr) {
				t.Fatalf("应报“%s”：%v", tc.wantErr, problems)
			}
		})
	}
}

// 保留期未知（因子机上没有 moox.toml）时只按 30 天上限，不做保留期相关的检查。
func TestImportPackGapLimitFallsBackWithoutRetention(t *testing.T) {
	dir := writePack(t, map[string]int{"BTC-USDT": 60}, 20*24*time.Hour)
	if problems := preflight(t, dir, importPackLimits{Now: packNow}); len(problems) != 0 {
		t.Fatalf("保留期未知时 20 天缺口应放行：%v", problems)
	}
	if got := (importPackLimits{Now: packNow}).tailCutoff(); !got.IsZero() {
		t.Fatalf("保留期未知时没有尾部下限：%v", got)
	}
}

func TestImportPackCatchesManifestMismatches(t *testing.T) {
	dir := writePack(t, map[string]int{"BTC-USDT": 60}, 3*24*time.Hour)
	manifestPath := filepath.Join(dir, "manifest.json")
	raw, _ := os.ReadFile(manifestPath)
	var pack importPack
	if err := json.Unmarshal(raw, &pack); err != nil {
		t.Fatal(err)
	}
	pack.Files[0].Rows = 61
	pack.Files[0].LastUTC = "2026-01-01T00:00:00Z"
	pack.Files[0].SHA256 = strings.Repeat("0", 64)
	raw, _ = json.Marshal(pack)
	if err := os.WriteFile(manifestPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(preflight(t, dir, importPackLimits{Now: packNow}), "\n")
	for _, want := range []string{"sha256", "行数 60 与清单 61", "last_utc"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("应报出 %q：\n%s", want, joined)
		}
	}
}

func TestImportPackRejectsBrokenManifestsAndNameMismatch(t *testing.T) {
	if _, err := loadImportPack(t.TempDir()); err == nil {
		t.Fatal("没有 manifest.json 应报错")
	}
	dir := t.TempDir()
	for body, want := range map[string]string{
		`{"space_id":"crypto","dataset_id":"d","frequency":"5m","files":[]}`:                                              "没有文件",
		`{"space_id":"crypto","dataset_id":"d","frequency":"5m","files":[{}],"surprise":1}`:                               "格式不对",
		`{"dataset_id":"d","frequency":"5m","files":[{"subject_id":"A","file":"5m/A.csv"}]}`:                              "缺少 space_id",
		`{"space_id":"crypto","dataset_id":"d","frequency":"5m","files":[{"subject_id":"A","file":"5m/A.csv"}]} trailing`: "额外内容",
	} {
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadImportPack(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s 应报“%s”：%v", body, want, err)
		}
	}
	packDir := writePack(t, map[string]int{"BTC-USDT": 60}, 3*24*time.Hour)
	// 带 UTF-8 BOM 的 manifest.json（如 Windows PowerShell 5.1 Set-Content 生成）应能正常解析。
	bomRaw, err := os.ReadFile(filepath.Join(packDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "manifest.json"), append([]byte("\xef\xbb\xbf"), bomRaw...), 0o644); err != nil {
		t.Fatal(err)
	}
	pack, err := loadImportPack(packDir)
	if err != nil {
		t.Fatalf("带 UTF-8 BOM 的 manifest.json 应正常解析：%v", err)
	}
	pack.Files[0].SubjectID = "ETH-USDT"
	if _, _, problems := checkImportPackFiles(pack); len(problems) == 0 || !strings.Contains(problems[0], "不一致") {
		t.Fatalf("清单标的与文件名不一致应报错：%v", problems)
	}

	// 目录条目、越界路径与非法扩展名均应由 checkImportPackFiles 直接拦截，且不混入 validPaths。
	badPack := &importPack{
		SpaceID: "crypto", DatasetID: "d", Freq: "5m", dir: packDir,
		Files: []importPackFile{
			{SubjectID: "5m", File: "5m"},
			{SubjectID: "X", File: "../X.csv"},
			{SubjectID: "Y", File: "5m/Y.txt"},
		},
	}
	valid, _, badProblems := checkImportPackFiles(badPack)
	if len(valid) != 0 || len(badProblems) != 3 {
		t.Fatalf("目录、越界路径与非法扩展名应全部被拦截：valid=%v, problems=%v", valid, badProblems)
	}

	// 即使包外真实存在同名 .csv 文件，或清单里另有缺少 subject_id 的条目指向包内真实文件，预检也不应越界探测或重复报“没有出现在校验结果里”。
	mixedBase := t.TempDir()
	outsideCSV := filepath.Join(mixedBase, "outside.csv")
	if err := os.WriteFile(outsideCSV, []byte("data_time,close,volume\n2026-10-20T00:00:00Z,1,1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subPackDir := filepath.Join(mixedBase, "pack")
	if err := os.MkdirAll(filepath.Join(subPackDir, "5m"), 0o755); err != nil {
		t.Fatal(err)
	}
	validPackSrc := writePack(t, map[string]int{"BTC-USDT": 60, "ETH-USDT": 60}, 3*24*time.Hour)
	for _, name := range []string{"manifest.json", filepath.Join("5m", "BTC-USDT.csv"), filepath.Join("5m", "ETH-USDT.csv")} {
		data, err := os.ReadFile(filepath.Join(validPackSrc, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subPackDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var mixedManifest importPack
	rawManifest, _ := os.ReadFile(filepath.Join(subPackDir, "manifest.json"))
	if err := json.Unmarshal(rawManifest, &mixedManifest); err != nil {
		t.Fatal(err)
	}
	mixedManifest.Files = append(mixedManifest.Files,
		importPackFile{SubjectID: "OUT", File: "../outside.csv"},
		importPackFile{SubjectID: "", File: "5m/ETH-USDT.csv"},
		importPackFile{SubjectID: "BTC-USDT", File: "./5m/BTC-USDT.csv"},
	)
	linkOut := filepath.Join(subPackDir, "5m", "LINKOUT.csv")
	hasSymlink := os.Symlink(outsideCSV, linkOut) == nil
	if hasSymlink {
		mixedManifest.Files = append(mixedManifest.Files, importPackFile{SubjectID: "LINKOUT", File: "5m/LINKOUT.csv"})
	}
	rawMixed, _ := json.Marshal(mixedManifest)
	if err := os.WriteFile(filepath.Join(subPackDir, "manifest.json"), rawMixed, 0o644); err != nil {
		t.Fatal(err)
	}
	mixedProblems := preflight(t, subPackDir, importPackLimits{Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 50})
	joinedMixed := strings.Join(mixedProblems, "\n")
	if strings.Contains(joinedMixed, "没有出现在校验结果里") {
		t.Fatalf("已被文件级预检拦截的越界/软链接/重复/空 subject_id 条目不应重复报缺失：\n%s", joinedMixed)
	}
	wantMixedCount := 3
	if hasSymlink {
		wantMixedCount = 4
		if !strings.Contains(joinedMixed, "软链接不能越出导入包目录") {
			t.Fatalf("应拦截指向包外的软链接条目：\n%s", joinedMixed)
		}
	}
	if len(mixedProblems) != wantMixedCount {
		t.Fatalf("应精确返回 %d 项文件级预检错误，实际 %d 项：\n%s", wantMixedCount, len(mixedProblems), joinedMixed)
	}

	// 相对 --pack 路径（如 ./pack）下：包内指向包内绝对路径的合法软链接应放行，而 ../pack/... 与根斜杠路径应统一拦截。
	relRoot := t.TempDir()
	relPackDir := filepath.Join(relRoot, "pack")
	if err := os.MkdirAll(filepath.Join(relPackDir, "5m"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(relPackDir, "raw"), 0o755); err != nil {
		t.Fatal(err)
	}
	btcData, err := os.ReadFile(filepath.Join(validPackSrc, "5m", "BTC-USDT.csv"))
	if err != nil {
		t.Fatal(err)
	}
	rawBTC := filepath.Join(relPackDir, "raw", "BTC-USDT.csv")
	if err := os.WriteFile(rawBTC, btcData, 0o644); err != nil {
		t.Fatal(err)
	}
	sumBTC := sha256.Sum256(btcData)
	internalLink := filepath.Join(relPackDir, "5m", "BTC-USDT.csv")
	if os.Symlink(rawBTC, internalLink) == nil {
		var srcManifest importPack
		srcRaw, _ := os.ReadFile(filepath.Join(validPackSrc, "manifest.json"))
		_ = json.Unmarshal(srcRaw, &srcManifest)
		var btcEntry importPackFile
		for _, f := range srcManifest.Files {
			if f.SubjectID == "BTC-USDT" {
				btcEntry = f
				btcEntry.SHA256 = hex.EncodeToString(sumBTC[:])
			}
		}
		relManifest := importPack{
			SpaceID: "crypto", DatasetID: "dataset_x", Freq: "5m", SeriesTag: srcManifest.SeriesTag,
			Files: []importPackFile{
				btcEntry,
				{SubjectID: "ETH-USDT", File: "../pack/5m/BTC-USDT.csv"},
				{SubjectID: "SOL-USDT", File: "\\5m\\SOL-USDT.csv"},
			},
		}
		relRaw, _ := json.Marshal(relManifest)
		if err := os.WriteFile(filepath.Join(relPackDir, "manifest.json"), relRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(relRoot)
		relProblems := preflight(t, "./pack", importPackLimits{Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 50})
		relJoined := strings.Join(relProblems, "\n")
		if strings.Contains(relJoined, "软链接不能越出导入包目录") || len(relProblems) != 2 {
			t.Fatalf("相对 --pack 路径下包内合法软链接应通过，且精确拦截 ../pack/... 与 \\... 两项：\n%s", relJoined)
		}
	}
}

func TestApplyImportPackFillsOptionsAndRejectsConflicts(t *testing.T) {
	dir := writePack(t, map[string]int{"BTC-USDT": 60}, 3*24*time.Hour)
	opts := importOptions{Pack: dir, MinRows: 50}
	if _, err := applyImportPack(&opts, false); err != nil {
		t.Fatal(err)
	}
	if opts.Space != "crypto" || opts.Dataset != "dataset_x" || opts.Freq != "5m" || opts.SeriesTag == "" || len(opts.Paths) != 1 {
		t.Fatalf("没有从清单补全：%+v", opts)
	}
	for _, conflict := range []importOptions{{Pack: dir, MinRows: 50, Freq: "1h"}, {Pack: dir, MinRows: 50, Dataset: "other"}, {Pack: dir, MinRows: 50, Paths: []string{"x.csv"}}, {Pack: dir, MinRows: 50, Subject: "A"}} {
		if _, err := applyImportPack(&conflict, false); err == nil {
			t.Fatalf("%+v 应报冲突", conflict)
		}
	}
}

// 尾部窗口下限 = 现在 − 保留期 + 1 天。
func TestImportPackTailCutoffUsesRetentionWithMargin(t *testing.T) {
	limits := importPackLimits{Now: packNow, Retention: thirtyDay(), RetentionKnown: true}
	want := packNow.Add(-35*24*time.Hour + 24*time.Hour)
	if got := limits.tailCutoff(); !got.Equal(want) {
		t.Fatalf("尾部下限 %v，期望 %v", got, want)
	}
	forever := importPackLimits{Now: packNow, Retention: storagepolicy.Period{Forever: true}, RetentionKnown: true}
	if !forever.tailCutoff().IsZero() || forever.maxGap() != importPackMaxGap {
		t.Fatal("永久保留没有尾部下限，缺口上限仍是 30 天")
	}
}

// 导入包预检的最少行数是硬约束：非纯归档目标下不给 --min-rows 就拒绝，而不是悄悄不检查；
// 纯归档目标（archiveOnly=true）则放行无 --min-rows、两年前退市缺口与少量行，但仍保留 48h 已定稿下限。
func TestApplyImportPackRequiresMinRowsUnlessArchiveOnly(t *testing.T) {
	dir := writePack(t, map[string]int{"BTC-USDT": 60}, 3*24*time.Hour)
	opts := importOptions{Pack: dir}
	if _, err := applyImportPack(&opts, false); err == nil || !strings.Contains(err.Error(), "--min-rows") {
		t.Fatalf("非纯归档目标没给 --min-rows 应拒绝：%v", err)
	}
	archiveOpts := importOptions{Pack: dir}
	if _, err := applyImportPack(&archiveOpts, true); err != nil {
		t.Fatalf("纯归档目标（archiveOnly=true）不给 --min-rows 应放行：%v", err)
	}

	// 两年前已退市且仅 12 行的合约：纯归档目标未传 --min-rows（0）时默认放行；若显式传 --min-rows 100 则照常拦截最小行数。
	delistedDir := writePack(t, map[string]int{"LUNA-USDT": 12}, 2*365*24*time.Hour)
	if problems := preflight(t, delistedDir, importPackLimits{
		Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 0, ArchiveOnly: true,
	}); len(problems) != 0 {
		t.Fatalf("纯归档目标未传 --min-rows 时应放行两年前已退市短期合约：%v", problems)
	}
	explicitMinProblems := strings.Join(preflight(t, delistedDir, importPackLimits{
		Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 100, ArchiveOnly: true,
	}), "\n")
	if !strings.Contains(explicitMinProblems, "回看数量") || strings.Contains(explicitMinProblems, "缺口上限") {
		t.Fatalf("纯归档目标显式传 --min-rows 100 时应仅按最小行数拦截（仍跳过 30 天缺口）：%s", explicitMinProblems)
	}
	primaryProblems := strings.Join(preflight(t, delistedDir, importPackLimits{
		Now: packNow, Retention: thirtyDay(), RetentionKnown: true, MinRows: 5000, ArchiveOnly: false,
	}), "\n")
	if !strings.Contains(primaryProblems, "缺口上限") || !strings.Contains(primaryProblems, "回看数量") {
		t.Fatalf("含线上目标时必须同时保留缺口上限与最小行数保护：%s", primaryProblems)
	}

	// 即使在纯归档目标下，距今不足 48h 的未定稿近期数据仍必须被拦截。
	tooFreshDir := writePack(t, map[string]int{"BTC-USDT": 12}, 12*time.Hour)
	freshProblems := strings.Join(preflight(t, tooFreshDir, importPackLimits{
		Now: packNow, Retention: thirtyDay(), RetentionKnown: true, ArchiveOnly: true,
	}), "\n")
	if !strings.Contains(freshProblems, "不足") {
		t.Fatalf("纯归档目标仍必须拦截不足 48h 的未定稿数据：%s", freshProblems)
	}
}
