// Command factorexpr 是因子表达式的离线工具：列出函数、编译检查定义、数据 6 Tips 体检、在本地 CSV/归档目录上试算、生成信号报告与六维鲁棒性压力测试。
// 核心逻辑位于 packages/factorexpr/tool，同时编入 moox-cli factor local。
//
//	factorexpr functions [--json | --markdown]
//	factorexpr check --library lib.yaml [--factor-id ID ...]
//	factorexpr eval --library lib.yaml --factor-id ID [--factor-id ID ...] --input bars_or_dir --freq 1h [--from T] [--to T] [--fill-gaps|--no-fill-gaps] [--output out.csv]
//	factorexpr inspect --input bars_or_dir [--columns col1,col2] [--from T] [--to T] [--format markdown|json|csv]
//	factorexpr report --library lib.yaml [--factor-id ID ...] --input bars_or_dir --freq 1h [--horizons 1,5,20] [--adj-col adj_factor] [--group-col sw_l1] [--format markdown|json|csv]
//	factorexpr stress --library lib.yaml [--factor-id ID ...] --input bars_or_dir --freq 1h [--horizon 1] [--idea-id IDEA] [--adj-col adj_factor] [--group-col sw_l1] [--format markdown|json]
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
