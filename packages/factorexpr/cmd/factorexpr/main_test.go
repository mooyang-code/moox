package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/factorexpr/tool"
)

const testLibrary = `- factor_id: ma
  name: 均值
  spec: |
    params: {window: {type: int, min: 1, max: 3, default: 2}}
    outputs:
      ma_2: ts_mean(close, 2)
      ma_3: ts_mean(close, 3)
      ma_w: ts_mean(close, window)
- factor_id: rank
  name: 截面排名
  spec: |
    output: cs_rank(close)
- factor_id: bad
  name: 写错的
  spec: |
    output: ts_mean(close)
`

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckReportsDerivedFieldsAndErrors(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	var out bytes.Buffer
	err := run([]string{"check", "--library", library}, &out)
	if err == nil || !strings.Contains(err.Error(), "1 个因子编译失败") {
		t.Fatalf("err = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines = %q", lines)
	}
	var ma, bad tool.CheckResult
	if err := json.Unmarshal([]byte(lines[0]), &ma); err != nil {
		t.Fatal(err)
	}
	if ma.OutputLookbacks["ma_2"] != 2 || ma.OutputLookbacks["ma_3"] != 3 || ma.OutputLookbacks["ma_w"] != 3 {
		t.Fatalf("output lookbacks = %+v", ma.OutputLookbacks)
	}
	if len(ma.Params) != 1 || ma.Params[0].Name != "window" || ma.Params[0].Default != 2 || ma.Params[0].Max != 3 {
		t.Fatalf("params = %+v", ma.Params)
	}
	if !ma.OK || ma.FactorType != "timeseries" || ma.Lookback != 3 || strings.Join(ma.Outputs, ",") != "ma_2,ma_3,ma_w" || strings.Join(ma.InputColumns, ",") != "close" {
		t.Fatalf("ma = %+v", ma)
	}
	if err := json.Unmarshal([]byte(lines[2]), &bad); err != nil {
		t.Fatal(err)
	}
	if bad.OK || bad.Error == nil || bad.Error.Path == "" {
		t.Fatalf("bad = %+v", bad)
	}
	out.Reset()
	if err := run([]string{"check", "--library", library, "--factor-id", "rank"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"factor_type":"cross_section"`) {
		t.Fatalf("rank = %s", out.String())
	}
}

func TestEvalTimeSeriesStrictWindowAndGrid(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	// 00:03 缺一根：
	// 1) 默认 --fill-gaps 模式按生产 seriesstore 规则用 prev_close 补齐 00:03（close=4）参与窗口计算，且仅输出真实行（不输出 00:03）；
	// 2) --no-fill-gaps 模式保留旧空洞屏蔽行为（回看覆盖空洞的 00:04/00:05 屏蔽为空）。
	bars := writeFile(t, "bars.csv", "data_time,close\n"+
		"2026-10-01T00:00:00Z,1\n2026-10-01T00:01:00Z,2\n2026-10-01T00:02:00Z,4\n2026-10-01T00:04:00Z,8\n2026-10-01T00:05:00Z,10\n")
	var out bytes.Buffer
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1m"}, &out); err != nil {
		t.Fatal(err)
	}
	wantFilled := "data_time,subject_id,series_tag,ma_2,ma_3,ma_w\n" +
		"2026-10-01T00:00:00Z,S,,,,\n" +
		"2026-10-01T00:01:00Z,S,,1.5,,1.5\n" +
		"2026-10-01T00:02:00Z,S,,3,2.3333333333333335,3\n" +
		"2026-10-01T00:04:00Z,S,,6,5.333333333333333,6\n" +
		"2026-10-01T00:05:00Z,S,,9,7.333333333333333,9\n"
	if out.String() != wantFilled {
		t.Fatalf("filled got\n%s\nwant\n%s", out.String(), wantFilled)
	}

	out.Reset()
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1m", "--no-fill-gaps"}, &out); err != nil {
		t.Fatal(err)
	}
	want := "data_time,subject_id,series_tag,ma_2,ma_3,ma_w\n" +
		"2026-10-01T00:00:00Z,S,,,,\n" +
		"2026-10-01T00:01:00Z,S,,1.5,,1.5\n" +
		"2026-10-01T00:02:00Z,S,,3,2.3333333333333335,3\n" +
		"2026-10-01T00:04:00Z,S,,,,\n" +
		"2026-10-01T00:05:00Z,S,,,,\n"
	if out.String() != want {
		t.Fatalf("no-fill-gaps got\n%s\nwant\n%s", out.String(), want)
	}
	// --param 改变参数取值：ma_w 按 window = 3 计算，与 ma_3 相同。
	out.Reset()
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1m", "--param", "ma.window=3"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2026-10-01T00:02:00Z,S,,3,2.3333333333333335,2.3333333333333335\n") {
		t.Fatalf("param eval = %s", out.String())
	}
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1m", "--param", "ma.window=9"}, &out); err == nil ||
		!strings.Contains(err.Error(), "超出范围") {
		t.Fatalf("err = %v", err)
	}
}

func TestEvalCrossSectionGroupsByTimeAndTag(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	bars := writeFile(t, "bars.csv", "data_time,subject_id,series_tag,close\n"+
		"2026-10-01T00:00:00Z,A,x,1\n2026-10-01T00:00:00Z,B,x,3\n2026-10-01T00:00:00Z,C,x,2\n"+
		"2026-10-01T00:00:00Z,A,y,5\n2026-10-01T00:00:00Z,B,y,\n")
	var out bytes.Buffer
	if err := run([]string{"eval", "--library", library, "--factor-id", "rank", "--input", bars, "--freq", "1m"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"2026-10-01T00:00:00Z,A,x,0.3333333333333333",
		"2026-10-01T00:00:00Z,B,x,1",
		"2026-10-01T00:00:00Z,C,x,0.6666666666666666",
		"2026-10-01T00:00:00Z,A,y,1",
		"2026-10-01T00:00:00Z,B,y,",
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Fatalf("missing %q in\n%s", line, out.String())
		}
	}
}

func TestEvalRejectsMissingColumnAndUnknownFactor(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	bars := writeFile(t, "bars.csv", "data_time,open\n2026-10-01T00:00:00Z,1\n")
	err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1m"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "缺少因子需要的列 close") {
		t.Fatalf("err = %v", err)
	}
	err = run([]string{"eval", "--library", library, "--factor-id", "Nope", "--input", bars, "--freq", "1m"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "没有 Nope") {
		t.Fatalf("err = %v", err)
	}
	// 规范周期 2m / 45m / 2h 均应支持；不整除一天的 7m、非规范 60m 与超出 1m～1d 的 30s/1w 拒绝。
	for _, invalid := range []string{"7m", "60m", "30s", "1w"} {
		err = run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", invalid}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "--freq 只支持") {
			t.Fatalf("freq %s err = %v", invalid, err)
		}
	}
	err = run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--freq") {
		t.Fatalf("err = %v", err)
	}
}

func TestEvalSupportsCanonicalFrequenciesAndObservedGrid(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	bars45m := writeFile(t, "bars45m.csv", "data_time,close\n"+
		"2026-10-01T00:00:00Z,1\n2026-10-01T00:45:00Z,3\n2026-10-01T01:30:00Z,5\n")
	var out bytes.Buffer
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars45m, "--freq", "45m"}, &out); err != nil {
		t.Fatalf("45m eval failed: %v", err)
	}
	if !strings.Contains(out.String(), "2026-10-01T01:30:00Z,S,,4,3,4\n") {
		t.Fatalf("45m out = %s", out.String())
	}
	// 模拟股票跨周末日线：--observed-grid 按实际交易时刻建网格，不被休市日视为数据空洞屏蔽。
	stockBars := writeFile(t, "stock.csv", "data_time,subject_id,close\n"+
		"2026-10-02T07:00:00Z,600519.SH,10\n"+
		"2026-10-05T07:00:00Z,600519.SH,20\n"+
		"2026-10-06T07:00:00Z,600519.SH,30\n")
	out.Reset()
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", stockBars, "--freq", "1d", "--observed-grid"}, &out); err != nil {
		t.Fatalf("observed-grid eval failed: %v", err)
	}
	if !strings.Contains(out.String(), "2026-10-06T07:00:00Z,600519.SH,,25,20,25\n") {
		t.Fatalf("observed-grid out = %s", out.String())
	}
}

func TestEvalOffsetFrequencyAndAlignment(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	// 1h@15m：07:15、08:15、09:15 正常求值，缺 10:15 时：--no-fill-gaps 下 11:15 受回看空洞屏蔽，默认 --fill-gaps 按 09:15 的 close=30 补齐 10:15。
	bars := writeFile(t, "bars_off.csv", "data_time,close\n"+
		"2026-10-01T07:15:00Z,10\n"+
		"2026-10-01T08:15:00Z,20\n"+
		"2026-10-01T09:15:00Z,30\n"+
		"2026-10-01T11:15:00Z,50\n")
	var out bytes.Buffer
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1h@15m", "--no-fill-gaps"}, &out); err != nil {
		t.Fatalf("1h@15m eval failed: %v", err)
	}
	want := "data_time,subject_id,series_tag,ma_2,ma_3,ma_w\n" +
		"2026-10-01T07:15:00Z,S,,,,\n" +
		"2026-10-01T08:15:00Z,S,,15,,15\n" +
		"2026-10-01T09:15:00Z,S,,25,20,25\n" +
		"2026-10-01T11:15:00Z,S,,,,\n"
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}
	out.Reset()
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1h@15m"}, &out); err != nil {
		t.Fatalf("1h@15m fill-gaps eval failed: %v", err)
	}
	if strings.Contains(out.String(), "2026-10-01T10:15:00Z") ||
		!strings.Contains(out.String(), "2026-10-01T11:15:00Z,S,,40,36.666666666666664,40\n") {
		t.Fatalf("1h@15m fill-gaps out = %s", out.String())
	}

	// 4h@2h：02:00、06:00、10:00 正常求值。
	bars4h := writeFile(t, "bars_4h2h.csv", "data_time,close\n"+
		"2026-10-01T02:00:00Z,2\n"+
		"2026-10-01T06:00:00Z,4\n"+
		"2026-10-01T10:00:00Z,6\n")
	out.Reset()
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars4h, "--freq", "4h@2h"}, &out); err != nil {
		t.Fatalf("4h@2h eval failed: %v", err)
	}
	if !strings.Contains(out.String(), "2026-10-01T10:00:00Z,S,,5,4,5\n") {
		t.Fatalf("4h@2h out = %s", out.String())
	}

	// 首行未按 1h@15m 对齐（例如 07:00）必须报错。
	misaligned := writeFile(t, "bars_bad.csv", "data_time,close\n"+
		"2026-10-01T07:00:00Z,10\n"+
		"2026-10-01T08:00:00Z,20\n")
	err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", misaligned, "--freq", "1h@15m"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "未按频率 1h@15m 对齐") {
		t.Fatalf("misaligned err = %v", err)
	}

	// 非规范或非法偏移写法必须报错。
	for _, invalid := range []string{"1H@15m", "1h@0m", "4h@120m", "1h@60m", "1d@1h", "30s@10s"} {
		err = run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", invalid}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "--freq 只支持") {
			t.Fatalf("freq %s err = %v", invalid, err)
		}
	}
}

// 新上市（第一根 K 线之前的头部）不算空洞：晚两根开始的标的只受严格窗口影响，不被屏蔽；日线频率可用。
func TestEvalListingHeadIsNotAGap(t *testing.T) {
	library := writeFile(t, "lib.yaml", testLibrary)
	bars := writeFile(t, "bars.csv", "data_time,subject_id,close\n"+
		"2026-10-01T00:00:00Z,A,1\n2026-10-02T00:00:00Z,A,2\n2026-10-03T00:00:00Z,A,3\n2026-10-04T00:00:00Z,A,4\n"+
		"2026-10-03T00:00:00Z,B,10\n2026-10-04T00:00:00Z,B,20\n")
	var out bytes.Buffer
	if err := run([]string{"eval", "--library", library, "--factor-id", "ma", "--input", bars, "--freq", "1d"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"2026-10-03T00:00:00Z,B,,,,\n",
		"2026-10-04T00:00:00Z,B,,15,,15\n",
		"2026-10-04T00:00:00Z,A,,3.5,3,3.5\n",
	} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("missing %q in\n%s", line, out.String())
		}
	}
}

func TestFunctionsListsRegistry(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"functions", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var infos []tool.FunctionInfo
	if err := json.Unmarshal(out.Bytes(), &infos); err != nil {
		t.Fatal(err)
	}
	names := map[string]tool.FunctionInfo{}
	for _, info := range infos {
		names[info.Name] = info
	}
	if names["ts_mean"].Category != "timeseries" || names["cs_rank"].Category != "cross_section" || names["where"].Category != "elementwise" {
		t.Fatalf("infos = %+v", infos)
	}
	if arg := names["ts_mean"].Args[1]; arg.Kind != "window" || arg.Min == nil || *arg.Min != 1 {
		t.Fatalf("ts_mean args = %+v", names["ts_mean"].Args)
	}
}

// check 输出 cross_section_points：各截面算子节点的需求区间长度之和。时序因子没有这一项（为 0，省略）；单层截面为 1；
// 时序套截面为外层窗口长度；两处嵌套时把每一层截面的需求区间长度相加，参数按声明范围取最坏情况。
func TestCheckReportsCrossSectionPoints(t *testing.T) {
	library := writeFile(t, "lib.yaml", `- factor_id: plain
  name: 时序
  spec: |
    output: ts_mean(close, 5)
- factor_id: single
  name: 单层截面
  spec: |
    output: cs_rank(close) + cs_mean(close)
- factor_id: over
  name: 时序套截面
  spec: |
    output: ts_mean(cs_rank(close), 20)
- factor_id: nested
  name: 两处嵌套
  spec: |
    output: ts_mean(cs_rank(ts_mean(cs_rank(close), 5)), 20)
- factor_id: param
  name: 参数窗口
  spec: |
    params: {w: {type: int, min: 2, max: 30, default: 10}}
    output: ts_max(cs_zscore(close), w)
`)
	var out bytes.Buffer
	if err := run([]string{"check", "--library", library}, &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"plain": 0, "single": 2, "over": 20, "nested": 20 + 24, "param": 30}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var result tool.CheckResult
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatal(err)
		}
		if result.CrossSectionPoints != want[result.FactorID] {
			t.Errorf("%s: cross_section_points = %d, want %d", result.FactorID, result.CrossSectionPoints, want[result.FactorID])
		}
		if result.FactorID == "plain" && strings.Contains(line, "cross_section_points") {
			t.Errorf("时序因子不应输出 cross_section_points：%s", line)
		}
	}
}

// functions 列出聚合广播类截面函数，类别仍是 cross_section，带 broadcast 标记；cs_ref 的标的参数类型是 subject。
func TestFunctionsMarksBroadcast(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"functions", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var infos []tool.FunctionInfo
	if err := json.Unmarshal(out.Bytes(), &infos); err != nil {
		t.Fatal(err)
	}
	byName := map[string]tool.FunctionInfo{}
	for _, info := range infos {
		byName[info.Name] = info
	}
	if info := byName["cs_mean"]; info.Category != "cross_section" || !info.Broadcast {
		t.Fatalf("cs_mean = %+v", info)
	}
	if info := byName["cs_rank"]; info.Category != "cross_section" || info.Broadcast {
		t.Fatalf("cs_rank = %+v", info)
	}
	if args := byName["cs_ref"].Args; len(args) != 2 || args[1].Kind != "subject" || args[1].Min != nil {
		t.Fatalf("cs_ref args = %+v", args)
	}
}

// functions --markdown 输出函数清单表格（factor-dsl.md 的函数清单由它生成）：每个函数一行，竖线转义。
func TestFunctionsMarkdown(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"functions", "--markdown"}, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(tool.DescribeFunctions())+2 || lines[0] != "| 类别 | 函数 | 参数 | 回看 | 说明 |" {
		t.Fatalf("markdown = %s", out.String())
	}
	for _, want := range []string{
		"| 截面（聚合广播） | `cs_quantile` | x（序列）、q（常量 0～1） |",
		"| 截面 | `cs_winsorize` | x（序列）、k（常量 0～100） |",
		"| 截面 | `gs_winsorize` | x（序列）、k（常量 0～100）、g（分组键序列） |",
		"| 时序 | `ts_reg_beta` | y（序列）、x（序列）、n（常量 2～100000） |",
		"| 时序 | `ts_reg_resid` | y（序列）、x（序列）、n（常量 2～100000） |",
		"| 时序 | `pct_change` | x（序列）、k（常量 1～100000，可选，默认 1） |",
		"sign(x) · \\|x\\|^e",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if err := run([]string{"functions", "--json", "--markdown"}, &out); err == nil {
		t.Fatal("--json 与 --markdown 同时给出应报错")
	}
}
