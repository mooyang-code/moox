package trigger

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/frame"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// 标的离开甲规则的范围、还在乙规则的范围里，同一根又到了止损线：该规则只记一条明细，这一期照常出目标。走真实的输入装配。
func TestHandleLeavingRuleScopeAtStopLine(t *testing.T) {
	cases := []struct{ name, text string }{
		{"一条规则", `name: one
rules:
  - id: a
    type: rank
    universe: {tags: [pool_a]}
    score: "m"
    select: {top: 1}
    weight: {total: 0.5}
    stop: {loss: 0.05}
portfolio: {max_missing: 1}
`},
		{"两条规则各用各的标签", `name: two
rules:
  - id: a
    type: rank
    universe: {tags: [pool_a]}
    score: "m"
    select: {top: 1}
    weight: {total: 0.5}
    stop: {loss: 0.05}
  - id: b
    type: rank
    universe: {tags: [pool_b]}
    score: "m"
    select: {top: 1}
    weight: {total: 0.5}
portfolio: {max_missing: 1}
`}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			price := map[string]float64{"X": 100, "Y": 100, "Z": 100}
			client := &ucStorage{views: map[string]upstream.ViewInfo{}, datasets: map[string]upstream.DatasetInfo{}, subjects: map[string][]frame.Subject{},
				tags: map[string][]string{"all": {"X", "Y", "Z"}, "pool_a": {"X", "Y"}, "pool_b": {"X", "Z"}}, tagMarket: map[string]string{"all": "spot", "pool_a": "spot", "pool_b": "spot"}}
			view := "dataset_factor_sp"
			client.views[view] = upstream.ViewInfo{DatasetID: view, Frequency: "1h", Status: "active", ActiveIndexID: "idx", Columns: ucColumns()}
			client.datasets[view] = upstream.DatasetInfo{DatasetID: view, Status: "active", Frequency: "1h", Retention: "720h", Attributes: map[string]string{"source_dataset_id": "src"}, SubjectTags: []string{"all"}}
			client.datasets["src"] = upstream.DatasetInfo{DatasetID: "src", Status: "active", Frequency: "1h", Retention: "720h", Attributes: map[string]string{}, SubjectTags: []string{"all"}}
			client.subjects[view] = ucSubjects(ucSpotTag, []string{"X", "Y", "Z"}, nil)
			score := map[string]float64{"X": 3, "Y": 2, "Z": 1}
			client.rows = func(query upstream.Query) []frame.Row {
				var out []frame.Row
				for id := range price {
					out = append(out, frame.Row{SubjectID: id, SeriesTag: ucSpotTag, DataTime: query.Start, Values: map[string]float64{"m": score[id], "close": price[id]}})
				}
				return out
			}
			strategy, err := dsl.Parse([]byte(tc.text))
			if err != nil {
				t.Fatal(err)
			}
			resolved, _, err := input.Resolve(context.Background(), client, "space", []string{"ftask_sp"}, strategy)
			if err != nil {
				t.Fatal(err)
			}
			h := newHarnessWith(t, tc.text, nil, resolved)
			h.handler.Loader = input.Loader{Client: client}
			for n := 2; n <= 6; n++ {
				if n == 3 { // X 移出 pool_a（还在 pool_b），同时跌 10%
					client.tags["pool_a"] = []string{"Y"}
					price["X"] = 90
				}
				h.now = barStart(n + 1).Add(time.Minute)
				message, payload := h.event(n, map[string]string{"f": "h1"})
				payload.DatasetId = view
				payload.UniverseSubjectIds = []string{"X", "Y", "Z"}
				if err := h.handler.Handle(context.Background(), message, (*eventpb.ViewDataReady)(payload)); err != nil {
					t.Fatalf("第 %d 期：%v", n, err)
				}
				if r := h.resultAt(n); r.Status != store.StatusOK {
					t.Fatalf("第 %d 期应出目标：%s %s", n, r.Status, r.SkipReason)
				}
			}
		})
	}
}
