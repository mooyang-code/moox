package rpc

import (
	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	executionport "github.com/mooyang-code/moox/modules/trade/internal/execution"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"trpc.group/trpc-go/trpc-go/server"
)

const TradeConsoleServiceName = "trpc.moox.trade.TradeConsoleService"

func RegisterAll(
	s *server.Server,
	accounts *AccountServer,
	logicalAccounts *LogicalAccountServer,
	execution *ExecutionServer,
	options ConsoleOptions,
) {
	consoleService := s.Service(TradeConsoleServiceName)
	if consoleService == nil {
		panic("TradeConsoleService is not configured")
	}
	console := &ConsoleServer{
		AccountServer: accounts, LogicalAccountServer: logicalAccounts,
		ExecutionServer: execution, Store: accounts.Store,
	}
	console.LiveTradingEnabled = options.LiveTradingEnabled
	console.MatcherReady = options.MatcherReady
	console.Exchanges = options.Exchanges
	console.Adapters = options.Adapters
	console.FlattenAccount = options.FlattenAccount
	console.Delist = options.Delist
	console.Cashflows = options.Cashflows
	console.Performance = options.Performance
	console.Portfolio = options.Portfolio
	console.Digest = options.Digest
	console.Lifecycle = options.Lifecycle
	console.Risk = options.Risk
	if console.Risk == nil && console.Store != nil {
		console.Risk = &riskapp.Service{Store: console.Store, Exchanges: options.Exchanges}
	}
	if console.Cashflows == nil && console.Store != nil {
		console.Cashflows = &cashflowapp.Service{Store: console.Store}
	}
	if console.Performance == nil && console.Store != nil {
		console.Performance = &performanceapp.Service{Store: console.Store}
	}
	if console.Portfolio == nil {
		console.Portfolio = console.portfolioService()
	}
	if console.Digest == nil && console.Store != nil {
		console.Digest = &digestapp.Service{
			Store:       console.Store,
			Performance: console.Performance,
			Portfolio:   console.Portfolio,
		}
	}
	if logicalAccounts != nil && logicalAccounts.Performance == nil {
		logicalAccounts.Performance = console.Performance
	}
	// 组合列表与详情的总权益和净敞口占比的分母是同一个数：没单独接权益源时取净敞口那一个，
	// 不然列表的总权益会一直显示“暂无”。
	if logicalAccounts != nil && logicalAccounts.Equity == nil && console.Portfolio != nil {
		logicalAccounts.Equity = console.Portfolio.Equity
	}
	tradepb.RegisterTradeConsoleServiceService(consoleService, console)
}

type ConsoleOptions struct {
	LiveTradingEnabled bool
	MatcherReady       func() bool
	Exchanges          executionport.ExchangeCatalog
	Adapters           AdapterSource
	FlattenAccount     FlattenTradingAccountFunc
	Delist             *delistapp.Service
	Cashflows          *cashflowapp.Service
	Performance        *performanceapp.Service
	Portfolio          *portfolioapp.Service
	Digest             *digestapp.Service
	Lifecycle          *lifecycle.Controller
	Risk               *riskapp.Service
}
