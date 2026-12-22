package rpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/runtime"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
)

// 会话未启动、需要接管各有专门的错误码，前端按码判断（重试、提示勾选接管），不再匹配消息文字。
func TestErrorInfoDedicatedTradeCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want tradepb.ErrorCode
	}{
		{"会话未启动", runtime.ErrSessionConfig, tradepb.ErrorCode_TRADE_SESSION_NOT_READY},
		{"包装后的会话未启动", fmt.Errorf("加入组合: %w", runtime.ErrSessionConfig), tradepb.ErrorCode_TRADE_SESSION_NOT_READY},
		{"取执行通道时会话未启动", &orderapp.AccountExecutionError{TradingAccountID: "a", Operation: "adapter", Err: runtime.ErrSessionConfig}, tradepb.ErrorCode_TRADE_SESSION_NOT_READY},
		{"需要接管", logicalapp.ErrAdoptionRequired, tradepb.ErrorCode_TRADE_ADOPTION_REQUIRED},
		{"有持仓不能停用", logicalapp.ErrMemberHasExposure, tradepb.ErrorCode_INVALID_PARAM},
		{"有持仓不能移出", logicalapp.ErrRemovalHasExposure, tradepb.ErrorCode_INVALID_PARAM},
		{"下单前上限读不出来时回原因", fmt.Errorf("%w（空间默认）：字段无效", store.ErrRiskLimitsUnreadable), tradepb.ErrorCode_INNER_ERR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := errorInfo(tc.err)
			if info.GetCode() != tc.want {
				t.Fatalf("code = %v, want %v", info.GetCode(), tc.want)
			}
			if info.GetMsg() != tc.err.Error() {
				t.Fatalf("msg = %q", info.GetMsg())
			}
		})
	}
	if tradepb.ErrorCode_TRADE_SESSION_NOT_READY != 19 || tradepb.ErrorCode_TRADE_ADOPTION_REQUIRED != 20 {
		t.Fatal("前端按数字 19、20 判断，编号不能变")
	}
}

type sessionNotReadySyncer struct{}

// SyncAccount 模拟同步时取执行通道失败：和 accountsync 一样把 Manager 返回的 ErrSessionConfig 包进 AccountExecutionError。
func (sessionNotReadySyncer) SyncAccount(_ context.Context, accountID string) error {
	return &orderapp.AccountExecutionError{TradingAccountID: accountID, Operation: "adapter", Err: runtime.ErrSessionConfig}
}

// 从 RPC 入口走一遍：加入组合时会话还没启动，返回码是 TRADE_SESSION_NOT_READY，前端据此重试。
func TestAddLogicalAccountMemberReportsSessionNotReady(t *testing.T) {
	tradeStore := openRPCStore(t)
	handler := &LogicalAccountServer{
		LogicalAccounts: &logicalapp.Service{Store: tradeStore, Syncer: sessionNotReadySyncer{}},
		Store:           tradeStore,
	}
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	rsp, err := handler.AddLogicalAccountMember(ctx, &tradepb.AddLogicalAccountMemberReq{
		LogicalAccountId: "logical-1", TradingAccountId: "account-1", Enabled: true, Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetRetInfo().GetCode() != tradepb.ErrorCode_TRADE_SESSION_NOT_READY {
		t.Fatalf("ret_info = %+v", rsp.GetRetInfo())
	}
}

// 移出成员时没有会话、本地还有受管持仓：返回 INVALID_PARAM 并说明有持仓，不能落成“会话还没启动，请稍后重试”（重试永远不会成功）。
func TestRemoveMemberWithoutSessionReportsExposure(t *testing.T) {
	tradeStore := openRPCStore(t)
	service := &logicalapp.Service{Store: tradeStore, Syncer: sessionNotReadySyncer{}}
	ctx := context.Background()
	seedRemovalExposure(t, tradeStore)

	_, err := service.RemoveMember(ctx, "space-1", "logical-1", "account-1")
	info := errorInfo(err)
	if info.GetCode() != tradepb.ErrorCode_INVALID_PARAM {
		t.Fatalf("ret_info = %+v", info)
	}
	if !strings.Contains(info.GetMsg(), "持仓") || !strings.Contains(info.GetMsg(), "同步失败：账户会话没有启动") {
		t.Fatalf("msg = %q", info.GetMsg())
	}
}

// seedRemovalExposure 建一个在组合里、本地还有永续持仓的执行账户。
func seedRemovalExposure(t *testing.T, tradeStore *store.Store) {
	t.Helper()
	if err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "account-1",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "LIVE",
			Environment: "TESTNET", CredentialSecretID: "secret-account-1",
			SettlementAsset: "USDT", Status: "ENABLED", MarginMode: "CROSS",
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment: "TESTNET", SettlementAsset: "USDT", PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", MarketType: "swap",
			ExchangeSymbol: "BTCUSDT", PositionSide: "NET", SignedQuantity: "1",
			Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: 1_900,
		})
	}); err != nil {
		t.Fatal(err)
	}
}

// 回给调用方的错误只留含中文的各层，英文的内部原因只写日志；没有英文层或一层中文都没有的原样返回。
func TestUserFacingMessageDropsEnglishInternalReasons(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: stale order version", store.ErrConflict), "数据已经被修改，刷新后再试"},
		{fmt.Errorf("%w: 修改组合成员前要先暂停组合", store.ErrInvalidRecord), "数据不合法: 修改组合成员前要先暂停组合"},
		{fmt.Errorf("%w: missing logical account", store.ErrInvalidRecord), "数据不合法"},
		{fmt.Errorf("%w: quantity must be positive", orderdomain.ErrInvalidSpec), "订单参数不合法"},
		{fmt.Errorf("%w: %w: 数量必须大于 0", operatorapp.ErrInvalidCommand, orderdomain.ErrInvalidSpec), "人工操作参数不合法: 订单参数不合法: 数量必须大于 0"},
		{errors.Join(fmt.Errorf("%w: stale paper order", store.ErrConflict), errors.New("执行账户 a 同步失败")), "数据已经被修改，刷新后再试\n执行账户 a 同步失败"},
		{errors.New("unexpected payload"), "unexpected payload"},
		// 一层之内不再切分：交易所原文里的半角冒号原样保留。
		{fmt.Errorf("交易所返回：%w", errors.New("Filter failure: PRICE_FILTER")), "交易所返回：Filter failure: PRICE_FILTER"},
		{fmt.Errorf("执行账户 a：%w", &exchange.Error{Kind: exchange.ErrorRejected, HTTPStatus: 400, Code: "-4131",
			Err: errors.New("The counterparty's best price does not meet the PERCENT_PRICE filter limit")}),
			"执行账户 a：" + (&exchange.Error{Kind: exchange.ErrorRejected, HTTPStatus: 400, Code: "-4131",
				Err: errors.New("The counterparty's best price does not meet the PERCENT_PRICE filter limit")}).Error()},
		// 英文的包装层去掉，里面的交易所错误照样保留。
		{fmt.Errorf("%w: submit failed: %w", orderdomain.ErrInvalidSpec, errors.New("Filter failure: LOT_SIZE")), "订单参数不合法: Filter failure: LOT_SIZE"},
	} {
		if got := userFacingMessage(tc.err); got != tc.want {
			t.Fatalf("userFacingMessage(%q) = %q, want %q", tc.err.Error(), got, tc.want)
		}
	}
}
