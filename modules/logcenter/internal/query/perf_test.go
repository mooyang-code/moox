package query

// 一天数据量的统计查询耗时（第二期执行计划 B.6）。平时跳过，要手工准备：
//
//	LOGCENTER_PERF_DATA=<从控制机只读拷来的 logcenter 数据目录（含 partitions/）> \
//	go test ./internal/query -run TestPerfOneDay -v
//
// 先在拷来的真实数据上跑一遍；线上只有不到一天的数据时，再把这批行按时间平移重复铺满一个 UTC 日（启动号加后缀保持唯一），
// 每行另加合成的数值字段 fetch_ms（线上日志没有数值字段），合并完后再跑一遍。目标是一天的统计在 3 秒以内。

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

func TestPerfOneDay(t *testing.T) {
	dir := os.Getenv("LOGCENTER_PERF_DATA")
	if dir == "" {
		t.Skip("没有设置 LOGCENTER_PERF_DATA，跳过性能实测")
	}
	later := func() time.Time { return time.Now().Add(24 * time.Hour) }
	src, err := storage.Open(dir, storage.Options{NoSync: true, RetentionDays: 3650, Now: later})
	if err != nil {
		t.Fatal(err)
	}
	var rows []storage.Row
	lo, hi := int64(1<<62), int64(0)
	_, err = src.Scan(context.Background(), storage.ScanRequest{Start: 1, End: later().UnixMilli(), AllColumns: true}, func(b *storage.BlockRows, i int) bool {
		r := storage.Row{Stream: b.Stream, Time: b.Times[i], Seq: b.Seq(i)}
		for _, name := range b.Columns() {
			v := strings.Clone(b.Value(name, i))
			switch name {
			case storage.ColMsg:
				r.Msg = v
			case storage.ColLevel:
				r.Level = v
			case storage.ColCaller:
				r.Caller = v
			case storage.ColEvent:
				r.Event = v
			case storage.ColBoot:
				r.Boot = v
			case storage.ColTraceID:
				r.TraceID = v
			default:
				if v != "" {
					r.Fields = append(r.Fields, storage.Field{Key: name, Value: v})
				}
			}
		}
		rows = append(rows, r)
		lo, hi = min(lo, r.Time), max(hi, r.Time)
		return true
	})
	if err != nil || len(rows) == 0 {
		t.Fatalf("读数据目录：%d 行，错误 %v", len(rows), err)
	}
	t.Logf("真实数据 %d 行，%s ~ %s（%.1f 小时）", len(rows), time.UnixMilli(lo).UTC().Format(time.RFC3339), time.UnixMilli(hi).UTC().Format(time.RFC3339), float64(hi-lo)/3.6e6)
	measure(t, "真实数据", New(src, Options{}), lo, hi+1, []string{
		"* | stats by (component) count()",
		"* | stats by (component) count_uniq(caller), quantile(0.9, _time)",
	})
	src.Close()

	// 平移重复铺满一个 UTC 日
	day := (hi/dayMillis + 2) * dayMillis
	span := hi - lo + 1
	store, err := storage.Open(t.TempDir(), storage.Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(day + 2*dayMillis) }})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var batch []storage.Row
	total := 0
	for k := int64(0); k*span < dayMillis; k++ {
		for i, r := range rows {
			ts := day + r.Time - lo + k*span
			if ts >= day+dayMillis {
				break
			}
			r.Time, r.Boot = ts, fmt.Sprintf("%s-%d", r.Boot, k)
			r.Fields = append(slices.Clone(r.Fields), storage.Field{Key: "fetch_ms", Value: fmt.Sprint((total + i*7919) % 3000)})
			slices.SortFunc(r.Fields, func(a, b storage.Field) int { return strings.Compare(a.Key, b.Key) })
			batch = append(batch, r)
			if len(batch) == 50000 {
				if err := store.Write(batch); err != nil {
					t.Fatal(err)
				}
				total += len(batch)
				batch = nil
			}
		}
	}
	if err := store.Write(batch); err != nil {
		t.Fatal(err)
	}
	total += len(batch)
	began := time.Now()
	if err := store.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	t.Logf("合成一天 %d 行（%s），合并用时 %s", total, time.UnixMilli(day).UTC().Format("2006-01-02"), time.Since(began).Round(time.Millisecond))
	measure(t, "合成一天", New(store, Options{}), day, day+dayMillis, []string{
		"* | stats by (component) count()",
		"* | stats quantile(0.5, fetch_ms), quantile(0.9, fetch_ms), quantile(0.99, fetch_ms)",
		"* | stats by (component) quantile(0.9, fetch_ms), median(fetch_ms)",
		"* | stats by (_time:5m) count()",
		"level:in(warn, error) | stats by (component, level) count()",
	})
}

// measure 每条查询跑 3 次，记下最快与最慢的耗时；超过 3 秒的标出来。
func measure(t *testing.T, label string, e *Engine, start, end int64, queries []string) {
	t.Helper()
	for _, q := range queries {
		var best, worst time.Duration
		var page Page
		for i := range 3 {
			began := time.Now()
			p, err := e.Query(context.Background(), Request{Start: start, End: end, LogsQL: q})
			took := time.Since(began)
			if err != nil {
				t.Fatalf("%s %q：%v", label, q, err)
			}
			if i == 0 || took < best {
				best = took
			}
			worst = max(worst, took)
			page = p
		}
		mark := ""
		if best > 3*time.Second {
			mark = "（超过 3 秒）"
		}
		t.Logf("%s %q：%s ~ %s%s，%d 组，扫描 %d 行、读 %d 块、%d 列", label, q, best.Round(time.Millisecond), worst.Round(time.Millisecond), mark,
			len(page.Table), page.Stats.Rows, page.Stats.BlocksRead, page.Stats.ColumnsRead)
	}
}
