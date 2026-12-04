package paramsubmit

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/commonpb"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

var now = time.Date(2026, 10, 23, 8, 0, 0, 0, time.UTC)

type factorsFake struct {
	calls   []upstream.ParamSubmission
	results []upstream.MemberSubmitResult
	err     error
	// taskErr 是只对某个任务返回的错误（任务 → 错误）。
	taskErr map[string]error
}

func (f *factorsFake) BindFactorTask(context.Context, string, string) (upstream.BoundTask, error) {
	return upstream.BoundTask{}, nil
}
func (f *factorsFake) GetFactorTask(context.Context, string) (upstream.FactorTaskRecord, error) {
	return upstream.FactorTaskRecord{Status: "enabled"}, nil
}
func (f *factorsFake) SubmitFactorParams(_ context.Context, submission upstream.ParamSubmission) ([]upstream.MemberSubmitResult, error) {
	f.calls = append(f.calls, submission)
	if err := f.taskErr[submission.TaskID]; err != nil {
		return nil, err
	}
	return f.results, f.err
}

// commit 给实例 i1 的会话 session-1 提交第 bar 期的结果，附上下一期（now 之后 bar+1 小时）的参数。
func commit(t *testing.T, db *store.Store, bar int) string {
	t.Helper()
	barEnd := now.Add(time.Duration(bar) * time.Hour)
	members := json.RawMessage(`{"bias__var":{"window":{"default":20,"overrides":{"BTC":10}}}}`)
	next, err := store.EncodeNextParams(barEnd.Add(time.Hour), members)
	if err != nil {
		t.Fatal(err)
	}
	id := "r" + string(rune('0'+bar))
	result := store.Result{
		ResultID: id, InstanceID: "i1", SessionID: "session-1", BarEndTime: barEnd, ValidUntil: barEnd.Add(2 * time.Hour), Status: store.StatusOK, DSLHash: "sha256:x",
		InputJSON: json.RawMessage(`{"dataset_id":"dataset_factor_i1"}`), TargetsJSON: json.RawMessage(`[]`),
		SummaryJSON: json.RawMessage(`{}`), PublishStatus: store.PublishNone, NextParamsJSON: next, CreatedAt: barEnd,
	}
	if _, _, err := db.CommitResult(context.Background(), store.CommitRequest{Result: result, Now: now}); err != nil {
		t.Fatal(err)
	}
	return id
}

// harness 建一个启用的实例和它的第 0 期结果（带下一期参数，目标期在 now 之后一小时）。
func harness(t *testing.T) (*store.Store, *Submitter, *factorsFake) {
	t.Helper()
	return harnessWith(t, map[string]string{"spot": "ftask_i1"}, `{"market":{"select":"spot","prefer":"spot"},"tasks":{"spot":{"dataset_id":"dataset_factor_i1","factor_task_id":"ftask_i1"}}}`)
}

func harnessWith(t *testing.T, tasks map[string]string, resolved string) (*store.Store, *Submitter, *factorsFake) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "strategy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.CreateDefinition(ctx, store.Definition{StrategyID: "s1", Name: "demo", DSLYaml: "name: demo", DSLHash: "sha256:x", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInstance(ctx, store.Instance{InstanceID: "i1", StrategyID: "s1", SpaceID: "space", FactorTasks: tasks, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnableInstance(ctx, store.Session{SessionID: "session-1", InstanceID: "i1", DSLHash: "sha256:x", ResolvedJSON: resolved, CreatedAt: now}, "name: demo"); err != nil {
		t.Fatal(err)
	}
	commit(t, db, 0)
	fake := &factorsFake{results: []upstream.MemberSubmitResult{{Member: "bias__var", Result: upstream.SubmitAccepted}}}
	return db, &Submitter{Store: db, Factors: fake, Now: func() time.Time { return now }}, fake
}

func result(t *testing.T, db *store.Store, id string) store.Result {
	t.Helper()
	got, err := db.GetResult(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// 接受：以实例为写入方、结果 ID 作幂等键、带上完整快照提交，并记送达。
func TestSubmitterDeliversAndRecordsDelivered(t *testing.T) {
	db, submitter, fake := harness(t)
	var finished []string
	submitter.OnResult = func(status string) { finished = append(finished, status) }
	if n, err := submitter.RunOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("应提交一次：%+v", fake.calls)
	}
	call := fake.calls[0]
	if call.Writer != "i1" || call.TaskID != "ftask_i1" || call.RequestID != "r0" || !call.PeriodTime.Equal(now.Add(time.Hour)) ||
		call.Members["bias__var"]["window"].Default != 20 || call.Members["bias__var"]["window"].Overrides["BTC"] != 10 {
		t.Fatalf("提交内容不符：%+v", call)
	}
	if got := result(t, db, "r0"); got.ParamsDeliveredAt == nil || got.ParamsError != "" || len(finished) != 1 || finished[0] != ResultDelivered {
		t.Fatalf("送达状态不符：%+v %v", got, finished)
	}
	if n, _ := submitter.RunOnce(context.Background()); n != 0 {
		t.Fatalf("送达之后不再处理：%d", n)
	}
}

// 只投会话里最新的一条：更早未送达的被覆盖。
func TestSubmitterDeliversOnlyTheLatest(t *testing.T) {
	db, submitter, fake := harness(t)
	commit(t, db, 1)
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 1 || fake.calls[0].RequestID != "r1" {
		t.Fatalf("应只投最新的一条：%+v", fake.calls)
	}
}

// 任一成员被拒绝，整条记为被拒绝并记下原因，不再重试；请求本身无效（INVALID_PARAM）同样记被拒绝。
func TestSubmitterRecordsRejected(t *testing.T) {
	db, submitter, fake := harness(t)
	var finished []string
	submitter.OnResult = func(status string) { finished = append(finished, status) }
	fake.results = []upstream.MemberSubmitResult{{Member: "bias__var", Result: upstream.SubmitRejected, Reason: "超出范围"}}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := result(t, db, "r0")
	if got.ParamsDeliveredAt != nil || !strings.Contains(got.ParamsError, "超出范围") || !strings.Contains(got.ParamsError, "bias__var") {
		t.Fatalf("应记被拒绝及原因：%+v", got)
	}
	if n, _ := submitter.RunOnce(context.Background()); n != 0 || len(fake.calls) != 1 {
		t.Fatalf("被拒绝后不再重试：n=%d calls=%d", n, len(fake.calls))
	}

	commit(t, db, 1)
	fake.err = &upstream.ServiceError{Operation: "提交因子参数", Code: commonpb.ErrorCode_INVALID_PARAM, Raw: errors.New("bad")}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := result(t, db, "r1"); got.ParamsError == "" || got.ParamsDeliveredAt != nil {
		t.Fatalf("无效请求应记被拒绝：%+v", got)
	}
	if len(finished) != 2 || finished[0] != ResultRejected || finished[1] != ResultRejected {
		t.Fatalf("指标不符：%v", finished)
	}
}

// 调用失败（FactorMgr 不可达）退避重试，保持待送达并上报异常；退避期过后重试，成功后记送达。
func TestSubmitterRetriesTransientWithBackoff(t *testing.T) {
	db, submitter, fake := harness(t)
	fake.err = errors.New("dial tcp: connection refused")
	var reported int
	submitter.OnError = func(context.Context, string, error) { reported++ }
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := result(t, db, "r0"); got.ParamsDeliveredAt != nil || got.ParamsError != "" || reported != 1 || len(fake.calls) != 1 {
		t.Fatalf("应保持待送达：%+v reported=%d calls=%d", got, reported, len(fake.calls))
	}
	if _, err := submitter.RunOnce(context.Background()); err != nil || len(fake.calls) != 1 {
		t.Fatalf("退避期间不应重试：calls=%d err=%v", len(fake.calls), err)
	}
	submitter.Now = func() time.Time { return now.Add(5 * time.Second) }
	fake.err = nil
	if _, err := submitter.RunOnce(context.Background()); err != nil || len(fake.calls) != 2 {
		t.Fatalf("退避期过后应重试：calls=%d err=%v", len(fake.calls), err)
	}
	if got := result(t, db, "r0"); got.ParamsDeliveredAt == nil {
		t.Fatalf("重试成功应记送达：%+v", got)
	}
}

// 现货加永续两个主帧任务：同一份参数按现货、永续的先后提交给两个任务，都接受才记送达；第二个任务调用失败时整条退避重试，
// 重投第一个任务只是幂等重复；任一任务拒绝就整条记被拒绝，原因带上任务。
func TestSubmitterDeliversToEveryMainTask(t *testing.T) {
	db, submitter, fake := harnessWith(t, map[string]string{"spot": "ftask_s", "swap": "ftask_w"},
		`{"market":{"select":"both","prefer":"spot"},"tasks":{"spot":{"dataset_id":"dataset_factor_s","factor_task_id":"ftask_s"},"swap":{"dataset_id":"dataset_factor_w","factor_task_id":"ftask_w"}}}`)
	fake.taskErr = map[string]error{"ftask_w": errors.New("dial tcp: connection refused")}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 2 || fake.calls[0].TaskID != "ftask_s" || fake.calls[1].TaskID != "ftask_w" {
		t.Fatalf("应先现货后永续：%+v", fake.calls)
	}
	if got := result(t, db, "r0"); got.ParamsDeliveredAt != nil || got.ParamsError != "" {
		t.Fatalf("永续没送到时保持待送达：%+v", got)
	}
	submitter.Now = func() time.Time { return now.Add(5 * time.Second) }
	fake.taskErr = nil
	if _, err := submitter.RunOnce(context.Background()); err != nil || len(fake.calls) != 4 {
		t.Fatalf("退避期过后整条重试：calls=%d err=%v", len(fake.calls), err)
	}
	if fake.calls[2].RequestID != "r0" || fake.calls[3].TaskID != "ftask_w" {
		t.Fatalf("重试用同一个 request_id：%+v", fake.calls[2:])
	}
	if got := result(t, db, "r0"); got.ParamsDeliveredAt == nil {
		t.Fatalf("两个任务都接受后记送达：%+v", got)
	}

	commit(t, db, 1)
	fake.results = []upstream.MemberSubmitResult{{Member: "bias__var", Result: upstream.SubmitRejected, Reason: "超出范围"}}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := result(t, db, "r1"); got.ParamsDeliveredAt != nil || got.ParamsError != "因子任务 ftask_s 拒绝：bias__var：超出范围" {
		t.Fatalf("拒绝应整条记被拒绝并带上任务：%+v", got)
	}

	// 现货接受、永续拒绝：整条仍记被拒绝，原因写明现货任务已接受（它已用上新参数，不撤回）。
	commit(t, db, 2)
	fake.results = nil
	fake.taskErr = map[string]error{"ftask_w": &upstream.ServiceError{Operation: "提交因子参数", Code: commonpb.ErrorCode_INVALID_PARAM, Raw: errors.New("bad")}}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := result(t, db, "r2"); got.ParamsDeliveredAt != nil || !strings.HasPrefix(got.ParamsError, "因子任务 ftask_s 已接受；因子任务 ftask_w 拒绝：") {
		t.Fatalf("一边接受一边拒绝应写明已接受的任务：%+v", got)
	}
}

// 暂停时不提交、记录保持待送达，恢复后照常提交；实例停用后不再投递。
func TestSubmitterHonorsPauseAndDisable(t *testing.T) {
	db, submitter, fake := harness(t)
	submitter.Allowed = func(string) bool { return false }
	if _, err := submitter.RunOnce(context.Background()); err != nil || len(fake.calls) != 0 || result(t, db, "r0").ParamsDeliveredAt != nil {
		t.Fatalf("暂停时应保持待送达：calls=%d err=%v", len(fake.calls), err)
	}
	submitter.Allowed = nil
	if _, err := submitter.RunOnce(context.Background()); err != nil || len(fake.calls) != 1 {
		t.Fatalf("恢复后应提交：calls=%d err=%v", len(fake.calls), err)
	}

	db2, submitter2, fake2 := harness(t)
	session := "session-1"
	if err := db2.DisableInstance(context.Background(), "i1", session, now); err != nil {
		t.Fatal(err)
	}
	if n, err := submitter2.RunOnce(context.Background()); err != nil || n != 0 || len(fake2.calls) != 0 {
		t.Fatalf("实例停用后不应投递：n=%d calls=%d err=%v", n, len(fake2.calls), err)
	}
}

// 退避中的旧结果被新结果覆盖或实例停用后，下一轮 RunOnce 应清理 retries 中的遗留条目，避免内存持续增长。
func TestSubmitterPrunesStaleRetries(t *testing.T) {
	db, submitter, fake := harness(t)
	fake.err = errors.New("dial tcp: connection refused")
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := submitter.retries["r0"]; !ok {
		t.Fatal("r0 失败后应进入 retries 退避表")
	}

	// 新结果 r1 覆盖 r0，并让下一轮投递成功：r0 不再在待送达列表里，应从 retries 清除。
	commit(t, db, 1)
	fake.err = nil
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(submitter.retries) != 0 {
		t.Fatalf("被覆盖的旧条目应从 retries 清理：%+v", submitter.retries)
	}

	// 新结果 r2 进入退避后，实例停用：下一轮空轮询同样应清理 r2 的退避记录。
	commit(t, db, 2)
	fake.err = errors.New("dial tcp: connection refused")
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := submitter.retries["r2"]; !ok {
		t.Fatal("r2 失败后应进入 retries 退避表")
	}
	if err := db.DisableInstance(context.Background(), "i1", "session-1", now); err != nil {
		t.Fatal(err)
	}
	if _, err := submitter.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(submitter.retries) != 0 {
		t.Fatalf("实例停用后遗留条目应从 retries 清理：%+v", submitter.retries)
	}
}
