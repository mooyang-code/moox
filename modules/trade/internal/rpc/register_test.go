package rpc

import (
	"testing"
)

func TestServiceNames(t *testing.T) {
	if TradeMgrServiceName != "trpc.moox.trade.TradeMgr" {
		t.Fatalf("console service name = %q", TradeMgrServiceName)
	}
}
