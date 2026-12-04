// Package buildinfo 放构建时写进二进制的版本号，指标上报（packages/report）与日志上报（packages/report/logsink）都从这里读。
package buildinfo

import (
	"os"
	"strings"
)

// Version 是构建时写进二进制的版本号：scripts/build/build.sh 用
// -ldflags "-X github.com/mooyang-code/moox/packages/buildinfo.Version=vX.Y.Z" 注入。
// tRPC 服务的 main 包里没有 Version 变量，只注入 main.Version 时它们一律报 dev，所以版本号放在这个各组件都会链接的包里。
var Version string

// Current 返回本进程的版本：环境变量 MOOX_VERSION 优先（手工运行时覆盖），其次是构建时注入的 Version，都没有是 dev。
func Current() string {
	if value := strings.TrimSpace(os.Getenv("MOOX_VERSION")); value != "" {
		return value
	}
	if Version != "" {
		return Version
	}
	return "dev"
}
