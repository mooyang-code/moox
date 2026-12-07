import { defineConfig } from "vitest/config";
import vue from "@vitejs/plugin-vue";
import path from "node:path";
import { createSpacePolicyPlugin } from "./build/space-policy-plugin";

// 时间相关的测试要在三个目标时区（UTC、Asia/Shanghai、America/New_York）之外跑：在 UTC 的 CI 和 Docker 里，
// 按 UTC 和按浏览器本地格式化的结果一样，测不出时区泄漏。worker 继承这个环境变量。
process.env.TZ = "America/Los_Angeles";

export default defineConfig({
  plugins: [vue(), createSpacePolicyPlugin()],
  resolve: { alias: { "@": path.resolve(__dirname, "./src") } },
  test: {
    environment: "jsdom",
    globals: true,
    // 超时只用来抓卡死，不当性能断言：本机 CI runner 与多个开发会话共用一台机器，全量并行时 CPU 争抢严重，
    // 单条用例可慢十几倍（单跑 0.4 秒的用例在 CI 上超过默认的 5 秒）。钩子同理：懒加载登录页的 beforeEach 单跑就要 2 秒多。
    testTimeout: 30_000,
    hookTimeout: 30_000,
    setupFiles: ["tests/setup-clock.ts", "tests/setup-pinia.ts", "tests/setup-unmount.ts"],
    include: ["src/**/*.test.ts", "src/views/factor/__tests__/factor-contract.spec.ts", "tests/**/*.test.ts"]
  }
});
