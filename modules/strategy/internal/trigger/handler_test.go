package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

const rankDSL = `name: rank_demo
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 2, buffer: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

const previousBarDSL = `name: prev_demo
rules:
  - id: r
    type: rank
    score: "m - bars[-1].m"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

var (
	bar0  = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	start = bar0.Add(3 * time.Hour) // 处理周期 bar_start = bar0 + 1h 时的"现在"
)

func barStart(n int) time.Time { return bar0.Add(time.Duration(n) * time.Hour) }

// fakeLoader 按 bar_start 返回帧；errs 是依次返回的错误序列。
type fakeLoader struct {
	frames      map[int64]map[string]map[string]float64
	errs        []error
	calls       int
	invalidated int
	onLoad      func()
	// lastBar 是最近一次装配收到的参数。
	lastBar input.Bar
	// sourceRevisions 是装配结果里附加来源 View 的修订号（View → 修订号）。
	sourceRevisions map[string]uint64
	// prices 是各周期（bar_start）的收盘价（标的|市场 → 价格），LoadPrices 按请求的键返回其中有价的。
	prices map[int64]map[string]float64
	// funding 是各周期的资金费率（标的|市场 → 费率），请求了资金费列时按键返回。
	funding     map[int64]map[string]float64
	priceCalls  int
	priceKeysAt [][]string
	// fundingColumns 是每次读价格时请求的资金费列。
	fundingColumns []string
}

func (l *fakeLoader) LoadPrices(_ context.Context, _ string, _ input.Resolved, bar input.Bar, keys []string, fundingColumn string) (map[string]float64, map[string]float64, error) {
	l.priceCalls++
	l.priceKeysAt = append(l.priceKeysAt, keys)
	l.fundingColumns = append(l.fundingColumns, fundingColumn)
	out := map[string]float64{}
	for _, key := range keys {
		if price, ok := l.prices[bar.BarStart.Unix()][key]; ok {
			out[key] = price
		}
	}
	var funding map[string]float64
	if fundingColumn != "" {
		funding = map[string]float64{}
		for _, key := range keys {
			if rate, ok := l.funding[bar.BarStart.Unix()][key]; ok {
				funding[key] = rate
			}
		}
	}
	return out, funding, nil
}

// Invalidate 记录处理器在 ErrStale 后丢弃事件内缓存的次数。
func (l *fakeLoader) Invalidate() { l.invalidated++ }

func (l *fakeLoader) LoadBar(_ context.Context, spaceID string, resolved input.Resolved, _ *dsl.Program, bar input.Bar) (input.Loaded, error) {
	if spaceID != "space" {
		return input.Loaded{}, fmt.Errorf("空间不符：%s", spaceID)
	}
	l.calls++
	if l.onLoad != nil {
		l.onLoad()
	}
	// 与真实装配一致：本期没有可用的市场时整期跳过（规则只在 input 里实现一处）。
	if err := input.NoUsableMarket(resolved, bar.Unavailable); err != nil {
		return input.Loaded{}, err
	}
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		if err != nil {
			return input.Loaded{}, err
		}
	}
	boundary, err := period.FromStorageStart(resolved.Calendar, resolved.Bar, bar.BarStart)
	if err != nil {
		return input.Loaded{}, err
	}
	rows := l.frames[bar.BarStart.Unix()]
	frameRows := map[string]engine.Row{}
	frame := engine.Frame{BarEnd: boundary.BarEnd, BarIndex: boundary.BarIndex, Expected: map[string][]string{}, AgedOut: map[string][]string{}}
	sets := input.Sets{Expected: map[string][]string{}, AgedOut: map[string][]string{}, Subjects: map[string]upstream.Subject{}}
	ids := make([]string, 0, len(rows))
	for id, values := range rows {
		ids = append(ids, id)
		row := engine.Row{Values: map[string]float64{}, Previous: map[string]float64{}}
		for column, value := range values {
			if len(column) > 5 && column[:5] == "prev_" {
				row.Previous[column[5:]] = value
			} else {
				row.Values[column] = value
			}
		}
		if len(row.Previous) == 0 {
			row.Previous = nil
		}
		frameRows[id] = row
		sets.Subjects[id] = upstream.Subject{SubjectID: id, Active: true}
	}
	frame.Markets = map[string]engine.MarketInput{}
	for _, market := range resolved.Markets() {
		frame.Markets[market] = engine.MarketInput{Rows: frameRows}
	}
	l.lastBar = bar
	frame.Universe = ids
	frame.Expected["r"] = ids
	sets.Universe = ids
	sets.Expected["r"] = ids
	return input.Loaded{Frame: frame, Sets: sets, Boundary: boundary, SourceRevisions: l.sourceRevisions}, nil
}

type recordingObserver struct {
	results []string
}

func (o *recordingObserver) ObservePeriod(_ context.Context, instance store.Instance, bar string, barStart, barEnd time.Time, result, reason string) {
	o.results = append(o.results, fmt.Sprintf("%s:%s:%s", barEnd.Format("15"), result, reason))
}

type harness struct {
	t        *testing.T
	repo     *store.Store
	loader   *fakeLoader
	observer *recordingObserver
	handler  *Handler
	now      time.Time
	session  string
}

func newHarness(t *testing.T, dslYaml string, account *string) *harness {
	t.Helper()
	resolved := input.Resolved{Market: dsl.SingleMarket("spot"), Tasks: map[string]input.TaskBinding{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a"}}, Bar: "1h", Calendar: period.DefaultCalendar, Columns: map[string]input.ColumnBinding{"m": {Source: input.SourceFactor, Member: "f", FactorID: "f", DefinitionHash: "h1"}}, Factors: map[string]string{"f": "h1|fixed"}, ViewColumns: []string{"close", "m"}}
	return newHarnessWith(t, dslYaml, account, resolved)
}

// newHarnessWith 用给定的会话快照搭建一个已启用的实例（挂了账户时已确认实盘）。
func newHarnessWith(t *testing.T, dslYaml string, account *string, resolved input.Resolved) *harness {
	t.Helper()
	repo, err := store.Open(filepath.Join(t.TempDir(), "strategy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	hash := dsl.Hash([]byte(dslYaml))
	if err := repo.CreateDefinition(ctx, store.Definition{StrategyID: "s1", Name: "demo", DSLYaml: dslYaml, DSLHash: hash, CreatedAt: bar0}); err != nil {
		t.Fatal(err)
	}
	tasks := resolved.AllTasks()
	if err := repo.CreateInstance(ctx, store.Instance{InstanceID: "i1", StrategyID: "s1", SpaceID: "space", FactorTasks: tasks, LogicalAccountID: account, CreatedAt: bar0}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(resolved)
	session := "session-1"
	if err := repo.EnableInstance(ctx, store.Session{SessionID: session, InstanceID: "i1", DSLHash: hash, ResolvedJSON: string(raw), CreatedAt: bar0}, dslYaml); err != nil {
		t.Fatal(err)
	}
	// 挂了账户的实例默认已确认实盘，目标是正式目标；试运行的用例见 confirm_test.go。
	if account != nil {
		if err := repo.ConfirmInstance(ctx, "i1", session, bar0); err != nil {
			t.Fatal(err)
		}
	}
	h := &harness{t: t, repo: repo, loader: &fakeLoader{frames: map[int64]map[string]map[string]float64{}}, observer: &recordingObserver{}, now: start, session: session}
	h.handler = h.newHandler()
	return h
}

func (h *harness) newHandler() *Handler {
	return &Handler{Store: h.repo, Loader: h.loader, Now: func() time.Time { return h.now }, AttemptBudget: 2, Observer: h.observer}
}

func (h *harness) frame(n int, rows map[string]map[string]float64) {
	h.loader.frames[barStart(n).Unix()] = rows
}

func (h *harness) event(n int, hashes map[string]string, statuses ...string) (*eventpb.EventMessage, *eventpb.ViewDataReady) {
	status := "complete"
	if len(statuses) > 0 {
		status = statuses[0]
	}
	factors := make([]*factorpb.FactorPeriodState, 0, len(hashes))
	for id, hash := range hashes {
		kind, factorID := "fixed", id
		if base, ok := strings.CutSuffix(id, "__var"); ok {
			kind, factorID = "var", base
		}
		factors = append(factors, &factorpb.FactorPeriodState{MemberKey: id, MemberKind: kind, FactorId: factorID, Status: status, DefinitionHash: hash})
	}
	message := &eventpb.EventMessage{EventId: fmt.Sprintf("event-%d", n), EventName: "event.storage.view.data_ready", SpaceId: "space"}
	detailType, detail, err := readiness.EncodeDetail(factors)
	if err != nil {
		panic(err)
	}
	payload := &eventpb.ViewDataReady{DatasetId: "dataset_factor_a", Frequency: "1h", PeriodTime: barStart(n).Unix(), Status: "complete", UniverseSubjectIds: []string{"A", "B", "C"}, DetailType: detailType, Detail: detail}
	return message, payload
}

func (h *harness) deliver(n int) error {
	message, payload := h.event(n, map[string]string{"f": "h1"})
	return h.handler.Handle(context.Background(), message, payload)
}

func (h *harness) resultAt(n int) store.Result {
	h.t.Helper()
	result, found, err := h.repo.ResultAtBar(context.Background(), "i1", h.session, barStart(n).Add(time.Hour))
	if err != nil || !found {
		h.t.Fatalf("周期 %d 没有记录：found=%v err=%v", n, found, err)
	}
	return result
}

// stateAt 返回实例当前的规则状态（JSON），并要求它正好推进到第 n 期：状态与结果同事务写入，每个实例只有一行。
func (h *harness) stateAt(n int) string {
	h.t.Helper()
	state, found, err := h.repo.GetState(context.Background(), "i1")
	if err != nil || !found {
		h.t.Fatalf("实例没有规则状态：found=%v err=%v", found, err)
	}
	if want := barStart(n).Add(time.Hour); !state.BarEndTime.Equal(want) || state.SessionID != h.session {
		h.t.Fatalf("规则状态推进到 %s（会话 %s），期望第 %d 期 %s（会话 %s）", state.BarEndTime, state.SessionID, n, want, h.session)
	}
	return string(state.StateJSON)
}

func (h *harness) noResultAt(n int) {
	h.t.Helper()
	if _, found, err := h.repo.ResultAtBar(context.Background(), "i1", h.session, barStart(n).Add(time.Hour)); err != nil || found {
		h.t.Fatalf("周期 %d 不应有记录：found=%v err=%v", n, found, err)
	}
}

// expectAck 断言全部终态已落库（可以 ACK）。
func expectAck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("期望全部终态落库，实际需要重投：%v", err)
	}
}

// expectRetry 断言需要重投。
func expectRetry(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("期望需要重投，实际全部终态已落库")
	}
	if errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("期望可重投的错误，实际是事件不可处理：%v", err)
	}
}

func targetsOf(t *testing.T, result store.Result) map[string]string {
	t.Helper()
	targets, err := DecodeTargets(result.TargetsJSON)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, target := range targets {
		out[target.InstrumentID] = target.TargetWeight
	}
	return out
}

// S9 + S14：ok → skipped → 重启后的 ok：规则状态只从最近 ok 决策恢复，buffer 保留上期持有；skipped 不取消 pending。
func TestHandleRestoresStateFromLatestOkAcrossSkipAndRestart(t *testing.T) {
	account := "acct-1"
	h := newHarness(t, rankDSL, &account)
	h.frame(2, map[string]map[string]float64{"A": {"m": 3}, "B": {"m": 2}, "C": {"m": 1}})
	expectAck(t, h.deliver(2))
	first := h.resultAt(2)
	if first.Status != store.StatusOK || first.PublishStatus != store.PublishPending || len(first.EventData) == 0 {
		t.Fatalf("首期应为 ok 且待投递：%+v", first)
	}
	if got := targetsOf(t, first); got["A"] != "0.5" || got["B"] != "0.5" || len(got) != 2 {
		t.Fatalf("首期目标不符：%v", got)
	}
	items, err := h.repo.ListResultItems(context.Background(), first.ResultID)
	if err != nil || len(items) != 3 {
		t.Fatalf("解释明细应覆盖 E(r)：%+v err=%v", items, err)
	}
	// 第二期因子被跳过：唯一的市场不可用，整期 market_failed。
	h.now = start.Add(time.Hour)
	message, payload := h.event(3, map[string]string{"f": "h1"}, "skipped")
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	second := h.resultAt(3)
	if second.Status != store.StatusSkipped || second.SkipReason != upstream.SkipMarketFailed {
		t.Fatalf("第二期应为 skipped(market_failed)：%+v", second)
	}
	if again, _ := h.repo.GetResult(context.Background(), first.ResultID); again.PublishStatus != store.PublishPending {
		t.Fatalf("skipped 不应取消待投递的 ok 结果：%+v", again)
	}
	// 重启：新的处理器实例沿用会话与状态。
	h.now = start.Add(2 * time.Hour)
	h.handler = h.newHandler()
	h.frame(4, map[string]map[string]float64{"A": {"m": 2}, "B": {"m": 2.5}, "C": {"m": 3}})
	expectAck(t, h.deliver(4))
	third := h.resultAt(4)
	if got := targetsOf(t, third); got["A"] != "0.5" || got["B"] != "0.5" || len(got) != 2 {
		t.Fatalf("buffer 应保留上一次 ok 决策持有的 A、B：%v", got)
	}
	var state engine.State
	if err := json.Unmarshal([]byte(h.stateAt(4)), &state); err != nil || len(state.Rules["r"].Held) != 2 {
		t.Fatalf("规则状态不符：%s err=%v", h.stateAt(4), err)
	}
	if cancelled, _ := h.repo.GetResult(context.Background(), first.ResultID); cancelled.PublishStatus != store.PublishCancelled {
		t.Fatalf("新的 ok 决策应取消旧的待投递结果：%+v", cancelled)
	}
	if len(h.observer.results) != 3 || h.observer.results[1] != "04:skipped:"+upstream.SkipMarketFailed {
		t.Fatalf("观察记录不符：%v", h.observer.results)
	}
}

// S10：重复投递只 ACK 不重写；乱序投递记 skipped(out_of_order)，不发布。
func TestHandleDuplicateAndOutOfOrderDeliveries(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(2, map[string]map[string]float64{"A": {"m": 1}})
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	expectAck(t, h.deliver(2))
	expectAck(t, h.deliver(2))
	if h.loader.calls != 1 {
		t.Fatalf("重复投递不应再次读取输入：%d", h.loader.calls)
	}
	expectAck(t, h.deliver(1))
	older := h.resultAt(1)
	if older.Status != store.StatusSkipped || older.SkipReason != store.SkipOutOfOrder {
		t.Fatalf("乱序周期应记为 skipped(out_of_order)：%+v", older)
	}
	if _, total, _ := h.repo.ListResults(context.Background(), "i1", "", 0, 10); total != 2 {
		t.Fatalf("应只有两条记录：%d", total)
	}
}

// 单任务实例积压两期（ModeWait 期间都已记下），回到 ModeLive 后先重投较晚的一期：较早的一期先按 bar 顺序求值，
// 不会被记成 skipped(out_of_order)；之后较早一期的重投只确认（审查 SG1）。
func TestSingleTaskBackloggedPeriodsProcessInOrder(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.frame(2, map[string]map[string]float64{"A": {"m": 2}})
	h.handler.Gate = func(string) Mode { return ModeWait }
	for _, n := range []int{1, 2} {
		if err := h.deliver(n); !errors.Is(err, ErrModuleNotReady) {
			t.Fatalf("等待应返回重投：%v", err)
		}
	}
	h.handler.Gate = nil
	expectAck(t, h.deliver(2))
	if first, second := h.resultAt(1), h.resultAt(2); first.Status != store.StatusOK || second.Status != store.StatusOK {
		t.Fatalf("两期都应求值出目标：%+v %+v", first, second)
	}
	if got := strings.Join(h.observer.results, ","); got != "02:ok:,03:ok:" || h.loader.calls != 2 {
		t.Fatalf("应先求值第 1 期再求值第 2 期：%s calls=%d", got, h.loader.calls)
	}
	expectAck(t, h.deliver(1))
	if h.resultAt(1).Status != store.StatusOK || h.resultCount() != 2 || h.loader.calls != 2 || len(h.observer.results) != 2 {
		t.Fatalf("较早一期的重投只确认：%+v results=%d calls=%d observed=%v", h.resultAt(1), h.resultCount(), h.loader.calls, h.observer.results)
	}
}

// S16：首次收到已过期周期：skipped(expired)，允许过去的 valid_until，不发目标、不产生 ok 决策（求值只为推进状态，这里没有输入数据，仍记 expired）。
func TestHandleExpiredPeriodOnFirstDelivery(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.now = barStart(1).Add(time.Hour).Add(2 * time.Hour)
	expectAck(t, h.deliver(1))
	expired := h.resultAt(1)
	if expired.Status != store.StatusSkipped || expired.SkipReason != store.SkipExpired || !expired.ValidUntil.Equal(barStart(1).Add(3*time.Hour)) {
		t.Fatalf("应为 skipped(expired)：%+v", expired)
	}
	if _, ok, _ := h.repo.LatestOk(context.Background(), "i1", h.session); ok {
		t.Fatal("过期周期不应产生 ok 决策")
	}
}

// S17：求值完成后、提交前跨过有效期：转为 skipped(expired)，不发布。
func TestHandleExpiryDuringEvaluation(t *testing.T) {
	account := "acct-1"
	h := newHarness(t, rankDSL, &account)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.loader.onLoad = func() { h.now = barStart(1).Add(4 * time.Hour) }
	h.now = barStart(1).Add(90 * time.Minute)
	expectAck(t, h.deliver(1))
	result := h.resultAt(1)
	if result.Status != store.StatusSkipped || result.SkipReason != store.SkipExpired || result.PublishStatus != store.PublishNone {
		t.Fatalf("应转为 skipped(expired)：%+v", result)
	}
}

// S15：读输入的基础设施错误先重试，试够次数、下一根也收盘之后记 skipped(infra_retry_exhausted) 并 ACK；落库失败 NAK 而不 ACK。
func TestHandleInfraRetryBudgetAndStoreFailure(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(2).Add(time.Minute)
	h.loader.errs = []error{errors.New("storage down"), errors.New("storage down"), errors.New("storage down")}
	expectRetry(t, h.deliver(1))
	expectRetry(t, h.deliver(1))
	h.noResultAt(1)
	h.now = barStart(3)
	expectAck(t, h.deliver(1))
	exhausted := h.resultAt(1)
	if exhausted.Status != store.StatusSkipped || exhausted.SkipReason != SkipInfraRetryExhausted {
		t.Fatalf("应记为 infra_retry_exhausted：%+v", exhausted)
	}
	// 瞬时落库失败（数据库只读，等同磁盘或锁问题）：NAK，且不写任何记录。
	if err := h.repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	h.frame(2, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(2).Add(90 * time.Minute)
	expectRetry(t, h.deliver(2))
	if err := h.repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
		t.Fatal(err)
	}
	h.noResultAt(2)
	expectAck(t, h.deliver(2))
	if ok := h.resultAt(2); ok.Status != store.StatusOK {
		t.Fatalf("落库恢复后应产生 ok：%+v", ok)
	}
}

// 读输入失败要试多久：到下一根收盘或首次失败满 30 分钟，先到为准，与周期有关。
func TestGiveUpReadingDependsOnBar(t *testing.T) {
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		bar     string
		barEnd  time.Time
		retries time.Duration // 首次失败后再过多久
		count   int
		want    bool
	}{
		{"1h", at, 10 * time.Minute, 20, false},
		{"1h", at, 30 * time.Minute, 60, true},
		{"1m", at, 30 * time.Second, 5, false},
		{"1m", at, 50 * time.Second, 5, true},  // 收盘后 10 秒首次失败，下一根已收盘
		{"1m", at, 50 * time.Second, 4, false}, // 次数不够
		{"1d", at, 29 * time.Minute, 60, false},
		{"1d", at, 30 * time.Minute, 60, true},
	} {
		first := tc.barEnd.Add(10 * time.Second)
		h := &Handler{Now: func() time.Time { return first.Add(tc.retries) }}
		p := &periodContext{runtime: &runtime{resolved: input.Resolved{Calendar: period.DefaultCalendar, Bar: tc.bar}}, boundary: period.PeriodBoundaries{BarEnd: tc.barEnd}}
		if got := h.giveUpReading(p, readAttempts{count: tc.count, first: first}); got != tc.want {
			t.Errorf("%s 首次失败后 %s、第 %d 次：放弃=%t，期望 %t", tc.bar, tc.retries, tc.count, got, tc.want)
		}
	}
}

// 前 10 分钟都读不到输入的 1h 实例，恢复后照常出结果。
func TestHandleRecoversAfterLongReadFailure(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	start := barStart(2).Add(time.Minute)
	for i := 0; i < 20; i++ {
		h.now = start.Add(time.Duration(i) * 30 * time.Second)
		h.loader.errs = []error{errors.New("storage down")}
		expectRetry(t, h.deliver(1))
	}
	h.now = start.Add(10 * time.Minute)
	expectAck(t, h.deliver(1))
	if result := h.resultAt(1); result.Status != store.StatusOK {
		t.Fatalf("恢复后应出结果：%s %s", result.Status, result.SkipReason)
	}
}

// 第 1 期读取失败、等着重投时第 2 期到达：第 2 期也要记下，之后第 3 期先到时三期仍按顺序求值。
func TestHandleRecordsArrivalWhileEarlierPeriodRetries(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	for n := 1; n <= 3; n++ {
		h.frame(n, map[string]map[string]float64{"A": {"m": 1}})
	}
	h.handler.AttemptBudget = 10
	h.loader.errs = []error{errors.New("storage down"), errors.New("storage down")}
	expectRetry(t, h.deliver(1))
	expectRetry(t, h.deliver(2))
	expectAck(t, h.deliver(3))
	for n := 1; n <= 3; n++ {
		if result := h.resultAt(n); result.SkipReason == store.SkipOutOfOrder {
			t.Fatalf("第 %d 期不应被当成乱序跳过", n)
		}
	}
}

// 待投递的目标落库后通知投递循环；没有账户的实例不通知。
func TestHandleWakesRelayOnPendingTarget(t *testing.T) {
	account := "acct-1"
	for name, bound := range map[string]*string{"挂了账户": &account, "观察实例": nil} {
		h := newHarness(t, rankDSL, bound)
		woken := 0
		h.handler.OnPending = func() { woken++ }
		h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
		expectAck(t, h.deliver(1))
		if want := map[bool]int{true: 1, false: 0}[bound != nil]; woken != want {
			t.Errorf("%s：通知 %d 次，期望 %d", name, woken, want)
		}
	}
}

// S11（处理器部分）：索引变化整体重读后成功。
func TestHandleRereadsOnStaleSnapshot(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.loader.errs = []error{upstream.ErrStale, nil}
	expectAck(t, h.deliver(1))
	if h.loader.calls != 2 || h.resultAt(1).Status != store.StatusOK {
		t.Fatalf("应重读一次后成功：calls=%d", h.loader.calls)
	}
	if h.loader.invalidated != 1 {
		t.Fatalf("重读前应丢弃事件内缓存的 View 元数据：%d", h.loader.invalidated)
	}
}

// 绑定的因子定义变了：每期 skipped(factor_changed)，只有重新启用才能恢复，实例标记 degraded。
func TestHandleFactorChangedDegradesInstance(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	message, payload := h.event(1, map[string]string{"f": "h2"})
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	if result := h.resultAt(1); result.Status != store.StatusSkipped || result.SkipReason != "factor_changed" {
		t.Fatalf("因子指纹变化应记 factor_changed：%+v", result)
	}
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
		t.Fatalf("factor_changed 应标记 degraded：%+v", instance)
	}
}

// 配置错误：skipped(config_error)、实例标记 degraded；恢复后 ok 并回到健康。
func TestHandleConfigErrorDegradesInstance(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.loader.errs = []error{&upstream.SkipError{Reason: upstream.SkipConfigError, Detail: "列已删除"}}
	expectAck(t, h.deliver(1))
	if result := h.resultAt(1); result.Status != store.StatusSkipped || result.SkipReason != upstream.SkipConfigError {
		t.Fatalf("应记为 config_error：%+v", result)
	}
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
		t.Fatalf("实例应标记 degraded：%+v", instance)
	}
	h.frame(2, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(2).Add(90 * time.Minute)
	expectAck(t, h.deliver(2))
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthOK {
		t.Fatalf("ok 后应恢复健康：%+v", instance)
	}
	h.loader.errs = []error{&upstream.SkipError{Reason: upstream.SkipAmbiguousSeries, Detail: "两个序列"}}
	h.frame(3, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(3).Add(90 * time.Minute)
	expectAck(t, h.deliver(3))
	if result := h.resultAt(3); result.SkipReason != upstream.SkipAmbiguousSeries {
		t.Fatalf("应记为 ambiguous_series：%+v", result)
	}
}

// 绑定账户的 ok 结果携带合法的目标权重事件。
func TestHandleBuildsValidTargetEvent(t *testing.T) {
	account := "acct-1"
	h := newHarness(t, rankDSL, &account)
	h.frame(1, map[string]map[string]float64{"A": {"m": 2}, "B": {"m": 1}})
	expectAck(t, h.deliver(1))
	result := h.resultAt(1)
	registry, err := events.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	message, err := registry.UnmarshalMessage(result.EventData)
	if err != nil {
		t.Fatal(err)
	}
	subject, err := registry.SubjectForMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	decoded, payload, err := events.DecodeRaw(registry, result.EventData, subject, message.GetEventId(), events.ContentType)
	if err != nil {
		t.Fatalf("目标事件不符合契约：%v", err)
	}
	target, ok := payload.(*eventpb.LogicalAccountTargetWeightRequested)
	if !ok || decoded.GetEventId() != result.ResultID || target.GetSessionId() != h.session || target.GetLogicalAccountId() != account || target.GetStrategyId() != "s1" {
		t.Fatalf("事件内容不符：%+v", payload)
	}
	if len(target.GetTargets()) != 2 || !time.UnixMilli(target.GetValidUntil()).UTC().Equal(barStart(1).Add(3*time.Hour)) || !time.UnixMilli(target.GetBarEndTime()).UTC().Equal(barStart(1).Add(time.Hour)) {
		t.Fatalf("事件时间或目标不符：%s", target.String())
	}
	// 事件带上会话开始时刻（Trade 用它比较会话先后），与会话行里记的一致。
	session, err := h.repo.GetSession(context.Background(), h.session)
	if err != nil {
		t.Fatal(err)
	}
	if session.StartedAt <= 0 || target.GetSessionStartedAt() != session.StartedAt {
		t.Fatalf("事件的 session_started_at = %d，会话的开始时刻 = %d", target.GetSessionStartedAt(), session.StartedAt)
	}
}

// S18 / S19（处理器部分）：用了 bars[-1] 的实例首期 previous_version_unknown 并记录指纹，次期正常；漏掉一根后再次 unknown。
func TestHandlePreviousBarVersionEvidence(t *testing.T) {
	h := newHarness(t, previousBarDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 2, "prev_m": 1}})
	h.frame(2, map[string]map[string]float64{"A": {"m": 3, "prev_m": 2}})
	h.frame(4, map[string]map[string]float64{"A": {"m": 5, "prev_m": 4}})
	expectAck(t, h.deliver(1))
	first := h.resultAt(1)
	if first.SkipReason != "previous_version_unknown" {
		t.Fatalf("首期应为 previous_version_unknown：%+v", first)
	}
	var record store.InputRecord
	if err := json.Unmarshal(first.InputJSON, &record); err != nil || record.Views["dataset_factor_a"].Factors["f"] != "h1|fixed" {
		t.Fatalf("首期应记录本期指纹：%s err=%v", first.InputJSON, err)
	}
	h.now = barStart(2).Add(90 * time.Minute)
	expectAck(t, h.deliver(2))
	if second := h.resultAt(2); second.Status != store.StatusOK {
		t.Fatalf("次期应正常求值：%+v", second)
	}
	h.now = barStart(4).Add(90 * time.Minute)
	expectAck(t, h.deliver(4))
	if fourth := h.resultAt(4); fourth.SkipReason != "previous_version_unknown" {
		t.Fatalf("漏掉一根后应为 previous_version_unknown：%+v", fourth)
	}
	// S13：事件指纹变化。
	h.frame(5, map[string]map[string]float64{"A": {"m": 6, "prev_m": 5}})
	h.now = barStart(5).Add(90 * time.Minute)
	message, payload := h.event(5, map[string]string{"f": "h2"})
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	if fifth := h.resultAt(5); fifth.SkipReason != "factor_changed" {
		t.Fatalf("指纹变化应为 factor_changed：%+v", fifth)
	}
}

// 提交冲突：读输入期间出现了更新的记录 → 重读后重新求值一次。
func TestHandleCASConflictReevaluates(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	expectAck(t, h.deliver(1))
	h.frame(3, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(3).Add(90 * time.Minute)
	injected := false
	h.loader.onLoad = func() {
		if injected {
			return
		}
		injected = true
		result := store.Result{ResultID: "injected", InstanceID: "i1", SessionID: h.session, BarEndTime: barStart(2).Add(time.Hour), ValidUntil: barStart(2).Add(3 * time.Hour), Status: store.StatusSkipped, SkipReason: "factor_missing", DSLHash: dsl.Hash([]byte(rankDSL)), InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`), PublishStatus: store.PublishNone, CreatedAt: h.now}
		if _, _, err := h.repo.CommitResult(context.Background(), store.CommitRequest{Result: result, Now: h.now}); err != nil {
			t.Fatal(err)
		}
	}
	expectAck(t, h.deliver(3))
	if h.loader.calls != 3 || h.resultAt(3).Status != store.StatusOK {
		t.Fatalf("冲突后应重新求值一次：calls=%d", h.loader.calls)
	}
}

func TestHandleAcksEventsWithoutInstances(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	message, payload := h.event(1, map[string]string{"f": "h1"})
	payload.DatasetId = "other_view"
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	if h.loader.calls != 0 {
		t.Fatal("无关 View 不应读取输入")
	}
	if err := (&Handler{}).Handle(context.Background(), message, payload); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("未配置的处理器应返回 ErrInvalidEvent：%v", err)
	}
}

// 结果违反表约束等确定性写入错误不再无限重投：记一条不带明细的 skipped(config_error) 并 ACK，实例标记 degraded。
func TestHandlePermanentWriteErrorRecordsConfigError(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	if err := h.repo.ExecForTest(`CREATE TRIGGER trg_test_reject_items
BEFORE INSERT ON t_strategy_result_items
FOR EACH ROW
BEGIN
    SELECT RAISE(ABORT, '测试：拒绝写入明细');
END;`); err != nil {
		t.Fatal(err)
	}
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}, "B": {"m": 2}})
	expectAck(t, h.deliver(1))
	result := h.resultAt(1)
	if result.Status != store.StatusSkipped || result.SkipReason != upstream.SkipConfigError {
		t.Fatalf("确定性写入错误应记为 config_error：%+v", result)
	}
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
		t.Fatalf("实例应标记 degraded：%+v", instance)
	}
	if got := h.observer.results; len(got) != 1 || got[0] != "02:skipped:config_error" {
		t.Fatalf("观测结果不符：%v", got)
	}
}

// 结果与兜底的 skipped 都被约束拒绝时，重投不会成功：记一次模块失败后确认，不无限重投，也不写任何记录。
func TestHandlePermanentFallbackFailureAcks(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	if err := h.repo.ExecForTest(`CREATE TRIGGER trg_test_reject_results
BEFORE INSERT ON t_strategy_results
FOR EACH ROW
BEGIN
    SELECT RAISE(ABORT, '测试：拒绝写入结果');
END;`); err != nil {
		t.Fatal(err)
	}
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	expectAck(t, h.deliver(1))
	h.noResultAt(1)
	if got := h.observer.results; len(got) != 1 || got[0] != "02:skipped:config_error" {
		t.Fatalf("应记一次 config_error 观测：%v", got)
	}
}

// ambiguous_series 同样需要人工处理，实例标记 degraded；下一个 ok 周期恢复 ok。
func TestHandleHealthTransitions(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.loader.errs = []error{&upstream.SkipError{Reason: upstream.SkipAmbiguousSeries, Detail: "两个序列"}}
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	expectAck(t, h.deliver(1))
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
		t.Fatalf("ambiguous_series 应标记 degraded：%+v", instance)
	}
	h.frame(2, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(2).Add(90 * time.Minute)
	expectAck(t, h.deliver(2))
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthOK {
		t.Fatalf("ok 周期应恢复 ok：%+v", instance)
	}
}

// S15：预算耗尽的那次终态写入失败后，重投不能重新读取输入、重新获得一整轮预算：
// 即使输入此时已经恢复，也要把 skipped(infra_retry_exhausted) 写进去。
func TestHandleExhaustedBudgetKeepsRetryingTerminalWrite(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.loader.errs = []error{errors.New("storage down"), errors.New("storage down")}
	expectRetry(t, h.deliver(1))
	h.now = barStart(3)
	// 第二次输入失败时次数与时间都到了，终态写入又遇到只读数据库：NAK，不写记录。到达记录在读取输入之前写入，
	// 所以数据库在读取输入时才变成只读。
	h.loader.onLoad = func() {
		if err := h.repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
			t.Fatal(err)
		}
	}
	expectRetry(t, h.deliver(1))
	h.loader.onLoad = nil
	h.noResultAt(1)
	if err := h.repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
		t.Fatal(err)
	}
	// 输入已恢复，但这次重投只能落终态，不能读输入后提交 ok。
	callsBefore := h.loader.calls
	expectAck(t, h.deliver(1))
	if h.loader.calls != callsBefore {
		t.Fatalf("预算耗尽后重投不应再读取输入：%d -> %d", callsBefore, h.loader.calls)
	}
	result := h.resultAt(1)
	if result.Status != store.StatusSkipped || result.SkipReason != SkipInfraRetryExhausted {
		t.Fatalf("应记为 infra_retry_exhausted：%+v", result)
	}
}

// S17：决策已完成但提交失败，重投时周期已经跨过有效期：记 skipped(expired) 并 ACK，不产生 ok 决策，也不发布目标。
func TestHandleCommitFailureThenExpiryOnRedelivery(t *testing.T) {
	account := "acct-1"
	h := newHarness(t, rankDSL, &account)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(1).Add(90 * time.Minute)
	if err := h.repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	// 决策已求出，但提交遇到只读数据库：NAK，不写任何记录。
	expectRetry(t, h.deliver(1))
	h.noResultAt(1)
	if err := h.repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
		t.Fatal(err)
	}
	// 数据库恢复时，这个周期的有效期已过。
	h.now = barStart(1).Add(4 * time.Hour)
	expectAck(t, h.deliver(1))
	result := h.resultAt(1)
	if result.Status != store.StatusSkipped || result.SkipReason != store.SkipExpired || result.PublishStatus != store.PublishNone {
		t.Fatalf("应为 skipped(expired)、不发布：%+v", result)
	}
	if _, ok, _ := h.repo.LatestOk(context.Background(), "i1", h.session); ok {
		t.Fatal("过期周期不应产生 ok 决策")
	}
}

// WaitIdle 等正在处理的事件结束：处理中被 ctx 截断，处理完立即返回。
func TestHandlerWaitIdleWaitsForInFlightEvent(t *testing.T) {
	h := &Handler{}
	h.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.WaitIdle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("处理中应等到超时：%v", err)
	}
	h.mu.Unlock()
	if err := h.WaitIdle(context.Background()); err != nil {
		t.Fatalf("空闲时应立即返回：%v", err)
	}
}
