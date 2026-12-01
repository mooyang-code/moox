package rpc

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/catalog"
	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/store"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 参数只由参数写入方（内部服务）提交：带空间元数据的控制台调用被拒绝。
func TestSubmitFactorParamsRejectsSpaceScopedCaller(t *testing.T) {
	fake := &catalogFake{}
	svc := NewService(fake, &recalcFake{})
	rsp, err := svc.SubmitFactorParams(spaceCtx("crypto"), &factorpb.SubmitFactorParamsReq{
		Writer: "inst", TaskId: "s", RequestId: "r", PeriodTime: 60,
		Members: []*factorpb.MemberParams{{MemberKey: "fast__var", Params: map[string]*factorpb.ParamValue{"window": {DefaultValue: 20}}}},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
	require.Nil(t, fake.submissions)
}

func TestSubmitFactorParamsPassesEveryMember(t *testing.T) {
	fake := &catalogFake{}
	svc := NewService(fake, &recalcFake{})
	rsp, err := svc.SubmitFactorParams(context.Background(), &factorpb.SubmitFactorParamsReq{
		Writer: "inst", TaskId: "s", RequestId: "r", PeriodTime: 120,
		Members: []*factorpb.MemberParams{
			{MemberKey: "fast__var", Params: map[string]*factorpb.ParamValue{"window": {DefaultValue: 10, Overrides: map[string]float64{"BTC": 12}}}},
			{MemberKey: "slow__var", Params: map[string]*factorpb.ParamValue{"window": {DefaultValue: 60}}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, "inst", fake.writer)
	require.Equal(t, "s", fake.submitTask)
	require.Equal(t, "r", fake.submitRequest)
	require.Equal(t, time.Unix(120, 0).UTC(), fake.submitPeriod)
	require.Len(t, fake.submissions, 2)
	require.Equal(t, catalog.MemberSubmission{MemberKey: "fast__var", Snapshot: domain.ParamSnapshot{"window": {Default: 10, Overrides: map[string]float64{"BTC": 12}}}}, fake.submissions[0])
	require.Len(t, rsp.GetResults(), 2)
	require.Equal(t, store.SubmitAccepted, rsp.GetResults()[1].GetResult())
	require.Equal(t, "slow__var", rsp.GetResults()[1].GetMemberKey())

	missing, err := svc.SubmitFactorParams(context.Background(), &factorpb.SubmitFactorParamsReq{Writer: "inst", TaskId: "s"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, missing.GetRetInfo().GetCode())
}

func TestGetFactorParamsReturnsLastSubmittedPerVarMember(t *testing.T) {
	submittedAt := time.Unix(200, 0).UTC()
	fake := &catalogFake{set: domain.FactorTask{TaskID: "s", SpaceID: "crypto"}, paramStates: []domain.MemberParamState{{
		MemberKey: "fast__var", LastSubmittedPeriod: 180, LastRequestID: "r-3",
		LastSubmittedAt: submittedAt, Params: domain.ParamSnapshot{"window": {Default: 30, Overrides: map[string]float64{"BTC": 20}}},
	}}}
	svc := NewService(fake, &recalcFake{})
	rsp, err := svc.GetFactorParams(spaceCtx("crypto"), &factorpb.GetFactorParamsReq{TaskId: "s"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Len(t, rsp.GetMembers(), 1)
	member := rsp.GetMembers()[0]
	require.Equal(t, "fast__var", member.GetMemberKey())
	require.Equal(t, int64(180), member.GetLastSubmittedPeriod())
	require.Equal(t, "r-3", member.GetLastRequestId())
	require.Equal(t, 30.0, member.GetParams()["window"].GetDefaultValue())
	require.Equal(t, 20.0, member.GetParams()["window"].GetOverrides()["BTC"])
	require.NotEmpty(t, member.GetLastSubmittedAt())

	other, err := svc.GetFactorParams(spaceCtx("stock"), &factorpb.GetFactorParamsReq{TaskId: "s"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, other.GetRetInfo().GetCode(), "其他空间读不到")
}

func TestBindFactorTask(t *testing.T) {
	fake := &catalogFake{set: domain.FactorTask{TaskID: "s", SpaceID: "crypto"}}
	svc := NewService(fake, &recalcFake{})
	rsp, err := svc.BindFactorTask(context.Background(), &factorpb.BindFactorTaskReq{TaskId: "s", InstanceId: "inst-1"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, "inst-1", rsp.GetFactorTask().GetBoundInstanceId())
	require.Equal(t, "s", fake.boundTask)
	missing, err := svc.BindFactorTask(context.Background(), &factorpb.BindFactorTaskReq{TaskId: "s"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, missing.GetRetInfo().GetCode())
}

// 加成员时类型与初始状态原样传给目录服务，非法状态返回参数错误。
func TestAddTaskMemberPassesKindAndStatus(t *testing.T) {
	fake := &catalogFake{set: domain.FactorTask{TaskID: "s", SpaceID: "crypto"}}
	svc := NewService(fake, &recalcFake{})
	rsp, err := svc.AddTaskMember(context.Background(), &factorpb.AddTaskMemberReq{
		TaskId: "s", FactorId: "ma", Kind: domain.MemberKindVar, Status: domain.MemberStatusEnabled,
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, domain.MemberKindVar, fake.addKind)
	require.Equal(t, domain.MemberStatusEnabled, fake.addStatus)
	require.Equal(t, "ma__var", rsp.GetMember().GetMemberKey())
	require.Equal(t, domain.MemberKindVar, rsp.GetMember().GetKind())
	require.Equal(t, domain.MemberStatusEnabled, rsp.GetMember().GetStatus())

	bad, err := svc.AddTaskMember(context.Background(), &factorpb.AddTaskMemberReq{
		TaskId: "s", FactorId: "ma", Status: "bogus",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, bad.GetRetInfo().GetCode())
}

// 1D-1：SubmitFactorParams 写入方不符必须返回 INVALID_PARAM（策略侧据此停止无限退避重试），且 mapErr 准确区分各类错误码。
func TestSubmitFactorParamsWrongWriterReturnsInvalidParam(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "factor.db")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cat := catalog.NewService(db, newSyncMetaFake())
	svc := NewService(cat, &recalcFake{})

	_, err = cat.CreateFactor(ctx, domain.FactorDef{
		FactorID: "varma",
		Name:     "可变均线",
		Spec:     "params:\n  window: {type: int, min: 1, max: 20, default: 5}\noutput: ts_mean(close, window)\n",
	})
	require.NoError(t, err)
	_, err = cat.CreateTask(ctx, domain.FactorTask{
		TaskID: "ftask_tuned", SpaceID: "crypto", Name: "调参任务", SourceDatasetID: "dataset_src", Freq: "1m",
	})
	require.NoError(t, err)
	_, err = cat.AddTaskMember(ctx, "ftask_tuned", "varma", domain.MemberKindVar, nil, domain.MemberStatusEnabled)
	require.NoError(t, err)
	_, err = cat.BindTask(ctx, "ftask_tuned", "inst-owner")
	require.NoError(t, err)

	req := &factorpb.SubmitFactorParamsReq{
		Writer: "inst-other", TaskId: "ftask_tuned", RequestId: "req-1", PeriodTime: 600,
		Members: []*factorpb.MemberParams{{
			MemberKey: "varma__var",
			Params:    map[string]*factorpb.ParamValue{"window": {DefaultValue: 10}},
		}},
	}
	rsp, err := svc.SubmitFactorParams(ctx, req)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "写入方不符必须返回 INVALID_PARAM")
	require.Contains(t, rsp.GetRetInfo().GetMsg(), "不是因子任务")

	// 任务不存在返回 NOT_FOUND。
	missingReq := &factorpb.SubmitFactorParamsReq{
		Writer: "inst-owner", TaskId: "ftask_missing", RequestId: "req-2", PeriodTime: 600,
		Members: req.Members,
	}
	missingRsp, err := svc.SubmitFactorParams(ctx, missingReq)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, missingRsp.GetRetInfo().GetCode())
}

func TestMapErrDistinguishesNotFoundConflictInvalidAndInner(t *testing.T) {
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, mapErr(gorm.ErrRecordNotFound).GetCode())
	require.Equal(t, commonpb.ErrorCode_CONFLICT, mapErr(store.ErrConflict).GetCode())
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, mapErr(domain.Invalid(errors.New("bad input"))).GetCode())
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, mapErr(errors.New("db io error")).GetCode())

	// DeleteFactorTask 收到冲突返回 CONFLICT，DeleteFactor 收到不存在返回 NOT_FOUND。
	svcConflict := NewService(&catalogFake{set: domain.FactorTask{TaskID: "ftask_a", SpaceID: "crypto"}, err: store.ErrConflict}, &recalcFake{})
	delTask, err := svcConflict.DeleteFactorTask(context.Background(), &factorpb.DeleteFactorTaskReq{TaskId: "ftask_a"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_CONFLICT, delTask.GetRetInfo().GetCode())

	svcNotFound := NewService(&catalogFake{err: gorm.ErrRecordNotFound}, &recalcFake{})
	delFactor, err := svcNotFound.DeleteFactor(context.Background(), &factorpb.DeleteFactorReq{FactorId: "missing"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, delFactor.GetRetInfo().GetCode())
}
