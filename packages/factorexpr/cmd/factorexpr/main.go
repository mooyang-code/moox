// Command factorexpr 是因子表达式的离线工具：列出函数、编译检查定义、在 K 线 CSV 上试算。
// 核心逻辑位于 packages/factorexpr/tool，同时编入 moox-cli factor local。
//
//	factorexpr functions [--json | --markdown]
//	factorexpr check --library lib.yaml [--factor-id ID ...]
//	factorexpr eval --library lib.yaml --factor-id ID [--factor-id ID ...] --input bars.csv --freq 1m [--output out.csv]
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/mooyang-code/moox/packages/factorexpr/tool"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	return tool.Run(args, out)
}
