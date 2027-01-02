package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"

	gonanoid "github.com/matoous/go-nanoid/v2"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"trpc.group/trpc-go/trpc-go/log"
)

type LogicalAccountServer struct {
	LogicalAccounts *logicalapp.Service
	Performance     *performanceapp.Service
	// Equity 是组合受管权益的唯一算法（展示口径），列表与详情的总权益调它；为空时总权益留空。
	Equity  portfolioapp.LogicalEquitySource
	Store   *store.Store
	NewID   func() string
	Flatten func(
		context.Context,
		string,
		string,
		string,
		string,
	) (store.OperatorActionRecord, error)
}

func (h *LogicalAccountServer) CreateLogicalAccount(
	ctx context.Context,
	req *tradepb.CreateLogicalAccountReq,
) (*tradepb.CreateLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.CreateLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	record, err := h.LogicalAccounts.Create(
		ctx,
		spaceID,
		h.logicalAccountID(),
		req.GetName(),
		environmentFromPB(req.GetEnvironment()),
		req.GetSettlementAsset(),
		controlModeFromPB(req.GetControlMode()),
	)
	return &tradepb.CreateLogicalAccountRsp{
		RetInfo:        errorInfo(err),
		LogicalAccount: h.logicalAccount(ctx, h.Store, record),
	}, nil
}

func (h *LogicalAccountServer) GetLogicalAccount(
	ctx context.Context,
	req *tradepb.GetLogicalAccountReq,
) (*tradepb.GetLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	st := h.Store.ReadOnly()
	record, err := st.GetLogicalAccount(
		ctx,
		spaceID,
		req.GetLogicalAccountId(),
	)
	pb := h.logicalAccount(ctx, st, record)
	if err == nil && pb != nil {
		counts, countErr := st.BatchLogicalAccountPositionCounts(ctx, spaceID, []string{record.LogicalAccountID})
		if countErr != nil {
			return &tradepb.GetLogicalAccountRsp{RetInfo: errorInfo(countErr)}, nil
		}
		pb.PositionCount = counts[record.LogicalAccountID]
		pb.TotalEquity = h.totalEquity(ctx, spaceID, record.LogicalAccountID)
		for _, member := range pb.GetMembers() {
			account, accountErr := st.GetTradingAccount(ctx, spaceID, member.GetTradingAccountId())
			if accountErr != nil {
				log.WarnContextf(ctx, "组合 %s 的成员账户 %s 读取失败：%v", record.LogicalAccountID, member.GetTradingAccountId(), accountErr)
				continue
			}
			member.Exchange, member.AccountMode = account.Exchange, account.AccountMode
		}
		// 详情只带所属标签与待核对现金流条数：这个接口被详情页每 5 秒轮询，Strategy 绑定实例时也调用，
		// 不在这里读全部权益点算净值（净值与多周期收益看列表和 GetPortfolioPerformance）。取不到时留空，不让主接口失败。
		labels, labelErr := h.performanceService().BatchLogicalLabels(ctx, spaceID, []string{record.LogicalAccountID})
		if labelErr != nil {
			log.WarnContextf(ctx, "组合 %s 的标签与待核对现金流条数读取失败：%v", record.LogicalAccountID, labelErr)
		}
		applyLogicalAccountPerformance(pb, labels[record.LogicalAccountID])
	}
	return &tradepb.GetLogicalAccountRsp{
		RetInfo:        errorInfo(err),
		LogicalAccount: pb,
	}, nil
}

func (h *LogicalAccountServer) ListLogicalAccounts(
	ctx context.Context,
	req *tradepb.ListLogicalAccountsReq,
) (*tradepb.ListLogicalAccountsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListLogicalAccountsRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	st := h.Store.ReadOnly()
	records, err := st.ListLogicalAccounts(ctx, spaceID)
	if err != nil {
		return &tradepb.ListLogicalAccountsRsp{RetInfo: errorInfo(err)}, nil
	}
	page := pageFromPB(req.GetPage())
	total := int64(len(records))
	start, end := page.offset, page.offset+page.size
	if start > len(records) {
		start = len(records)
	}
	if end > len(records) {
		end = len(records)
	}
	slice := records[start:end]
	ids := make([]string, len(slice))
	for index, record := range slice {
		ids[index] = record.LogicalAccountID
	}
	counts, countErr := st.BatchLogicalAccountPositionCounts(ctx, spaceID, ids)
	if countErr != nil {
		return &tradepb.ListLogicalAccountsRsp{RetInfo: errorInfo(countErr)}, nil
	}
	// 净值摘要算不出来时这几列留空，列表照常返回。
	perfSummaries, perfErr := h.performanceService().BatchLogicalSummaries(ctx, spaceID, ids)
	if perfErr != nil {
		log.WarnContextf(ctx, "组合列表的净值摘要计算失败：%v", perfErr)
	}
	membersByLogical, membersErr := st.BatchListLogicalAccountMembers(ctx, spaceID, ids)
	if membersErr != nil {
		return &tradepb.ListLogicalAccountsRsp{RetInfo: errorInfo(membersErr)}, nil
	}
	restrictions, err := st.ListRiskEvents(ctx, store.RiskEventQuery{SpaceID: spaceID, ActiveOnly: true})
	if err != nil {
		return &tradepb.ListLogicalAccountsRsp{RetInfo: errorInfo(err)}, nil
	}
	restrictionsByLogical := make(map[string][]store.RiskEventRecord, len(restrictions))
	for _, event := range restrictions {
		restrictionsByLogical[event.LogicalAccountID] = append(restrictionsByLogical[event.LogicalAccountID], event)
	}
	totalRestrictions, err := st.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{SpaceID: spaceID, ActiveOnly: true})
	if err != nil {
		return &tradepb.ListLogicalAccountsRsp{RetInfo: errorInfo(err)}, nil
	}
	marketsByLogical, readinessByLogical, batchErr := h.LogicalAccounts.ReadinessBatch(ctx, st, slice, membersByLogical)
	values := make([]*tradepb.LogicalAccount, 0, len(slice))
	for _, record := range slice {
		members := membersByLogical[record.LogicalAccountID]
		var markets []string
		var readiness logicalapp.Readiness
		if batchErr != nil {
			readiness = logicalapp.Readiness{Reasons: []string{batchErr.Error()}}
		} else {
			markets = marketsByLogical[record.LogicalAccountID]
			readiness = readinessByLogical[record.LogicalAccountID]
		}
		pb := logicalAccountToPB(record, members, markets, readiness)
		applyRiskRestriction(pb, restrictionsByLogical[record.LogicalAccountID], riskapp.TotalEventsOf(totalRestrictions, record.SpaceID, record.Environment, record.SettlementAsset))
		pb.PositionCount = counts[record.LogicalAccountID]
		pb.TotalEquity = h.totalEquity(ctx, spaceID, record.LogicalAccountID)
		applyLogicalAccountPerformance(pb, perfSummaries[record.LogicalAccountID])
		values = append(values, pb)
	}
	return &tradepb.ListLogicalAccountsRsp{
		RetInfo: success(), LogicalAccounts: values,
		PageResult: pageResult(page, total),
	}, nil
}

func (h *LogicalAccountServer) UpdateLogicalAccount(
	ctx context.Context,
	req *tradepb.UpdateLogicalAccountReq,
) (*tradepb.UpdateLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpdateLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	record, err := h.LogicalAccounts.UpdateName(
		ctx,
		spaceID,
		req.GetLogicalAccountId(),
		req.GetName(),
	)
	return &tradepb.UpdateLogicalAccountRsp{
		RetInfo:        errorInfo(err),
		LogicalAccount: h.logicalAccount(ctx, h.Store, record),
	}, nil
}

func (h *LogicalAccountServer) AddLogicalAccountMember(
	ctx context.Context,
	req *tradepb.AddLogicalAccountMemberReq,
) (*tradepb.AddLogicalAccountMemberRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.AddLogicalAccountMemberRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	warning, err := h.LogicalAccounts.AddMember(ctx, logicalapp.AddMemberCommand{
		SpaceID: spaceID, LogicalAccountID: req.GetLogicalAccountId(),
		TradingAccountID:      req.GetTradingAccountId(),
		Enabled:               req.GetEnabled(),
		Priority:              int(req.GetPriority()),
		AdoptExistingExposure: req.GetAdoptExistingExposure(),
	})
	if err != nil {
		return &tradepb.AddLogicalAccountMemberRsp{RetInfo: errorInfo(err)}, nil
	}
	record, err := h.Store.GetLogicalAccount(ctx, spaceID, req.GetLogicalAccountId())
	info := errorInfo(err)
	if err == nil && warning != "" {
		// 停用成功但只按本地记录确认过，提示放在返回信息里（与移出成员一样）。
		info = retInfo(tradepb.ErrorCode_SUCCESS, warning)
	}
	return &tradepb.AddLogicalAccountMemberRsp{
		RetInfo:        info,
		LogicalAccount: h.logicalAccount(ctx, h.Store, record),
	}, nil
}

func (h *LogicalAccountServer) RemoveLogicalAccountMember(
	ctx context.Context,
	req *tradepb.RemoveLogicalAccountMemberReq,
) (*tradepb.RemoveLogicalAccountMemberRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.RemoveLogicalAccountMemberRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	warning, err := h.LogicalAccounts.RemoveMember(
		ctx,
		spaceID,
		req.GetLogicalAccountId(),
		req.GetTradingAccountId(),
	)
	if err != nil {
		return &tradepb.RemoveLogicalAccountMemberRsp{RetInfo: errorInfo(err)}, nil
	}
	record, err := h.Store.GetLogicalAccount(ctx, spaceID, req.GetLogicalAccountId())
	info := errorInfo(err)
	if err == nil && warning != "" {
		// 成功但只按本地记录确认过，提示放在返回信息里。
		info = retInfo(tradepb.ErrorCode_SUCCESS, warning)
	}
	return &tradepb.RemoveLogicalAccountMemberRsp{
		RetInfo:        info,
		LogicalAccount: h.logicalAccount(ctx, h.Store, record),
	}, nil
}

// CloseTargetSession 关闭策略会话（Strategy 停用实例后调用，幂等），见 logicalaccount.Service.CloseTargetSession。
func (h *LogicalAccountServer) CloseTargetSession(
	ctx context.Context,
	req *tradepb.CloseTargetSessionReq,
) (*tradepb.CloseTargetSessionRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.CloseTargetSessionRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	closed, err := h.LogicalAccounts.CloseTargetSession(
		ctx, spaceID, req.GetLogicalAccountId(), req.GetInstanceId(),
		req.GetSessionId(), req.GetSessionStartedAt(),
	)
	return &tradepb.CloseTargetSessionRsp{RetInfo: errorInfo(err), ClosedThrough: closed}, nil
}

func (h *LogicalAccountServer) PauseLogicalAccount(
	ctx context.Context,
	req *tradepb.PauseLogicalAccountReq,
) (*tradepb.PauseLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.PauseLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	record, err := h.LogicalAccounts.Pause(
		ctx,
		spaceID,
		req.GetLogicalAccountId(),
		req.GetReason(),
	)
	return &tradepb.PauseLogicalAccountRsp{
		RetInfo:        errorInfo(err),
		LogicalAccount: h.logicalAccount(ctx, h.Store, record),
	}, nil
}

func (h *LogicalAccountServer) ResumeLogicalAccount(
	ctx context.Context,
	req *tradepb.ResumeLogicalAccountReq,
) (*tradepb.ResumeLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ResumeLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	record, warning, err := h.LogicalAccounts.Resume(
		ctx,
		spaceID,
		req.GetLogicalAccountId(),
		req.GetRiskEventIds(),
	)
	return &tradepb.ResumeLogicalAccountRsp{
		RetInfo: errorInfo(err), LogicalAccount: h.logicalAccount(ctx, h.Store, record),
		Warning: warning,
	}, nil
}

func (h *LogicalAccountServer) FlattenLogicalAccount(
	ctx context.Context,
	req *tradepb.FlattenLogicalAccountReq,
) (*tradepb.FlattenLogicalAccountRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.FlattenLogicalAccountRsp{
			RetInfo: invalidOrErrorInfo(err),
		}, nil
	}
	if h.Flatten == nil {
		return &tradepb.FlattenLogicalAccountRsp{
			RetInfo: errorInfo(fmt.Errorf("清仓服务未配置")),
		}, nil
	}
	action, err := h.Flatten(
		ctx,
		spaceID,
		req.GetActionId(),
		req.GetLogicalAccountId(),
		req.GetReason(),
	)
	return &tradepb.FlattenLogicalAccountRsp{
		RetInfo: errorInfo(err), Action: operatorActionToPB(action),
	}, nil
}

// logicalAccount 组装返回给管理台的组合账户（成员、可交易市场、就绪原因），从 st 读库：
// 查询接口传只读视图，写接口传读写连接上的 Store。
func (h *LogicalAccountServer) logicalAccount(
	ctx context.Context,
	st *store.Store,
	record store.LogicalAccountRecord,
) *tradepb.LogicalAccount {
	if record.LogicalAccountID == "" {
		return nil
	}
	members, err := st.ListLogicalAccountMembers(
		ctx,
		record.SpaceID,
		record.LogicalAccountID,
		true,
	)
	if err != nil {
		return logicalAccountToPB(record, nil, nil, logicalapp.Readiness{
			Reasons: []string{err.Error()},
		})
	}
	markets, err := st.LogicalAccountMarkets(ctx, record.SpaceID, record.LogicalAccountID)
	if err != nil {
		return logicalAccountToPB(record, members, nil, logicalapp.Readiness{
			Reasons: []string{err.Error()},
		})
	}
	readiness, err := h.LogicalAccounts.Readiness(
		ctx,
		st,
		record.SpaceID,
		record.LogicalAccountID,
	)
	if err != nil {
		readiness = logicalapp.Readiness{Reasons: []string{err.Error()}}
	}
	pb := logicalAccountToPB(record, members, markets, readiness)
	events, err := st.ListRiskEvents(ctx, store.RiskEventQuery{SpaceID: record.SpaceID, LogicalAccountID: record.LogicalAccountID, ActiveOnly: true})
	if err != nil {
		log.WarnContextf(ctx, "组合 %s 的风控记录读取失败：%v", record.LogicalAccountID, err)
	}
	totals, err := st.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{
		SpaceID: record.SpaceID, Environment: record.Environment, SettlementAsset: record.SettlementAsset, ActiveOnly: true,
	})
	if err != nil {
		log.WarnContextf(ctx, "组合 %s 的全部组合风控记录读取失败：%v", record.LogicalAccountID, err)
	}
	applyRiskRestriction(pb, events, totals)
	return pb
}

// applyRiskRestriction 填组合是否被风控限制开仓以及原因。
func applyRiskRestriction(pb *tradepb.LogicalAccount, events []store.RiskEventRecord, totals []store.RiskTotalEventRecord) {
	if reason := riskapp.RestrictionReason(events, totals); pb != nil && reason != "" {
		pb.RiskRestricted, pb.RiskRestrictedReason = true, reason
		pb.RiskTotalRestricted = slices.ContainsFunc(totals, store.RiskTotalEventRecord.Restricting)
	}
}

// totalEquity 取组合受管权益（展示口径，调唯一的组合权益算法）填进列表与详情的总权益。
// 还有成员没同步出有效权益时留空，前端显示“暂无”，以区分“还没同步”与“权益为零”；其它错误记日志后同样留空，不让主接口失败。
func (h *LogicalAccountServer) totalEquity(ctx context.Context, spaceID, logicalAccountID string) *string {
	if h == nil || h.Equity == nil {
		return nil
	}
	valuation, err := h.Equity.LogicalAccountEquity(ctx, spaceID, logicalAccountID)
	if err != nil {
		if !errors.Is(err, equityapp.ErrLogicalEquityIncomplete) {
			log.WarnContextf(ctx, "组合 %s 的总权益计算失败：%v", logicalAccountID, err)
		}
		return nil
	}
	value := valuation.Equity.String()
	return &value
}

func applyLogicalAccountPerformance(pb *tradepb.LogicalAccount, summary performanceapp.ListSummary) {
	if pb == nil {
		return
	}
	pb.CurrentNav = formatOptionalDecimal(summary.CurrentNAV, 6)
	pb.Return_1D = formatOptionalDecimal(summary.Return1D, 8)
	pb.Return_7D = formatOptionalDecimal(summary.Return7D, 8)
	pb.Return_30D = formatOptionalDecimal(summary.Return30D, 8)
	pb.ReturnAll = formatOptionalDecimal(summary.ReturnAll, 8)
	pb.TagIds = summary.TagIDs
	pb.PendingCashflowCount = summary.PendingCashflowCount
	pb.NavSparkline = make([]string, 0, len(summary.NavSparkline))
	for _, v := range summary.NavSparkline {
		pb.NavSparkline = append(pb.NavSparkline, formatFloat(v, 6))
	}
	if summary.CurrentDrawdown != nil {
		value := formatFloat(*summary.CurrentDrawdown, 6)
		pb.CurrentDrawdown = &value
	}
}

func (h *LogicalAccountServer) performanceService() *performanceapp.Service {
	if h != nil && h.Performance != nil {
		return h.Performance
	}
	if h == nil || h.Store == nil {
		return nil
	}
	return &performanceapp.Service{Store: h.Store}
}

func (h *LogicalAccountServer) logicalAccountID() string {
	if h.NewID != nil {
		return h.NewID()
	}
	id, err := gonanoid.New()
	if err != nil {
		panic(fmt.Sprintf("generate LogicalAccount ID: %v", err))
	}
	return id
}
