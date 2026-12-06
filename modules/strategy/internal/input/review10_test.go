package input

import (
	"context"
	"errors"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// 本期没有可用的市场时整期跳过，并且一个下游请求也不发（连 View 都不读）：这一期什么都不用读，
// Storage 抖动不该把本该直接落库的 skipped(market_failed) 放大成重试失败。
func TestLoadBarWithoutUsableMarketIssuesNoReads(t *testing.T) {
	client := &countingClient{fakeClient: newFakeClient("spot")}
	resolved, program, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL))
	if err != nil {
		t.Fatal(err)
	}
	client.views, client.subjects, client.members = 0, 0, 0
	client.queries = nil
	_, err = Loader{Client: client}.LoadBar(context.Background(), "space", resolved, program,
		Bar{BarStart: barStart, Unavailable: map[string]string{resolved.Market.Select: "因子被跳过"}})
	var skip *upstream.SkipError
	if !errors.As(err, &skip) || skip.Reason != upstream.SkipMarketFailed {
		t.Fatalf("应整期跳过（market_failed）：%v", err)
	}
	if client.views != 0 || client.subjects != 0 || client.members != 0 || len(client.queries) != 0 {
		t.Fatalf("不该发任何下游请求：view=%d subjects=%d members=%d queries=%d", client.views, client.subjects, client.members, len(client.queries))
	}
}
