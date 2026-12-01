package rpc

import (
	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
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
	if console.Cashflows == nil && console.Store != nil {
		console.Cashflows = &cashflowapp.Service{Store: console.Store}
	}
	if console.Performance == nil && console.Store != nil {
		console.Performance = &performanceapp.Service{Store: console.Store}
	}
	if console.Portfolio == nil && console.Store != nil {
		var posLister portfolioapp.PositionLister
		if execution != nil && execution.Positions != nil {
			posLister = execution.Positions
		}
		console.Portfolio = &portfolioapp.Service{Store: console.Store, Positions: posLister}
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
}
