package query

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
)

// limit N（N 大于单页上限）之后再 offset：窗口不能被提前截小
func TestLimitThenOffsetWindow(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	s := openStore(t)
	writeRows(t, s, genRows(rng, 5000), 10)
	e := New(s, Options{})
	start, end := testDay-dayMillis, testDay+2*dayMillis
	for _, c := range []struct {
		text string
		want int
	}{
		{"* | limit 1100 | offset 1000", 100},
		{"* | limit 1500 | offset 1000", 500},
		{"* | limit 2000 | offset 1500 | limit 10", 10},
		{"* | head 3000 | skip 2990", 10},
	} {
		page, err := e.Query(context.Background(), Request{Start: start, End: end, LogsQL: c.text})
		if err != nil || len(page.Rows) != c.want {
			t.Errorf("%s：得到 %d 行（err=%v），应为 %d 行", c.text, len(page.Rows), err, c.want)
		}
	}
}

// 曾经会 panic 的写法要报错而不是 panic，并且之后的查询不能因名额泄漏而卡住
func TestFormerPanicsReturnErrors(t *testing.T) {
	e := pipeEngine(t, Options{MaxConcurrent: 1, Timeout: 2 * time.Second})
	req := func(q string) Request {
		return Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: q}
	}
	for _, q := range []string{
		`{component IN "trade"}`,
		`{component NOT_IN "trade"}`,
		`* | stats quantile(nan, fetch_ms)`,
		`* | stats quantile(NaN, fetch_ms) as q`,
	} {
		if _, err := e.Query(context.Background(), req(q)); err == nil {
			t.Errorf("%s 应报错", q)
		}
	}
	// 大写关键字按小写处理
	if _, err := e.Query(context.Background(), req(`{component IN ("trade")}`)); err != nil {
		t.Errorf("大写 IN 应能用：%v", err)
	}
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := e.Query(ctx, req("*"))
		cancel()
		if err != nil {
			t.Fatalf("之后的查询失败：%v", err)
		}
	}
}

// 过长的 LogsQL 直接拒绝；接近上限的也要很快解析完
func TestLongLogsQL(t *testing.T) {
	if _, err := logsql.Parse(strings.Repeat("a-", logsql.MaxQueryBytes), 0); err == nil {
		t.Fatal("超过上限的 LogsQL 应报错")
	}
	began := time.Now()
	logsql.Parse(strings.Repeat("a-", logsql.MaxQueryBytes/2-1)+"a", 0)
	logsql.Parse(strings.Repeat("abcdefg OR ", logsql.MaxQueryBytes/11-1)+"x", 0)
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("接近上限的 LogsQL 解析用了 %s", d)
	}
}
