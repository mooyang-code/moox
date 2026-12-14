package buildinfo

import (
	"os"
	"testing"
)

// 版本：环境变量 MOOX_VERSION 优先，其次是构建时注入的 Version，都没有才是 dev。
func TestCurrentPrecedence(t *testing.T) {
	original := Version
	t.Cleanup(func() { Version = original })
	t.Setenv("MOOX_VERSION", "")

	Version = ""
	if got := Current(); got != "dev" {
		t.Fatalf("没有注入版本时是 dev：%q", got)
	}
	Version = "v0.0.2"
	if got := Current(); got != "v0.0.2" {
		t.Fatalf("应取构建时注入的版本：%q", got)
	}
	t.Setenv("MOOX_VERSION", "v9.9.9")
	if got := Current(); got != "v9.9.9" {
		t.Fatalf("环境变量优先：%q", got)
	}
}

// 由 scripts/test/contract/test-build-version-injection.sh 带着构建脚本里的 -ldflags 运行：确认构建脚本写的变量路径
// 确实能把版本号注入进来（变量改名、包路径变化都会让它失败）。平时没有设置 MOOX_EXPECT_BUILD_VERSION，跳过。
func TestBuildVersionInjectedByLdflags(t *testing.T) {
	want := os.Getenv("MOOX_EXPECT_BUILD_VERSION")
	if want == "" {
		t.Skip("只在版本注入的契约检查里运行")
	}
	if Version != want {
		t.Fatalf("Version = %q，期望构建脚本注入的 %q", Version, want)
	}
	t.Setenv("MOOX_VERSION", "")
	if got := Current(); got != want {
		t.Fatalf("Current() = %q，期望 %q", got, want)
	}
}
