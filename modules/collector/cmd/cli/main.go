package main

import (
	"fmt"
	"os"

	"trpc.group/trpc-go/trpc-go/log"
)

func main() {
	// 默认日志写标准输出，会混进给 moox-cli 解析的 JSON；出错原因由 printInitError 写到标准错误。
	log.SetLogger(log.NewZapLog(log.Config{{Writer: "console", Level: "fatal"}}))
	if !isInitCommand(os.Args) {
		printInitError(os.Stderr, fmt.Errorf("unknown command: use init"))
		os.Exit(2)
	}
	if err := runInitCommand(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		printInitError(os.Stderr, err)
		os.Exit(1)
	}
}
