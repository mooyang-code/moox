# 前端交互优化（批 0～6）发布清单

日期：2026-11-08。用户定“和 A 股一起发”；但 A 股批（#141、#147、#148，含服务目录改动）已由 A 股会话在 11-08 15:41～15:49 CST 按 main 2f8b3784 整体发布，
测试实例与数据集也已删除。之后 main 又合入 #152（A 股模拟盘 P2，13ef17a0，未发布，交易会话确认交给这次一起发）。
基线 `<R>` = feat/multi-market（再合一次 main）合入 main 后的提交。

feat/multi-market 相对 main 不改服务目录，不需要整体发布。

## 组件

| 组件 | 主机 | 原因 |
|---|---|---|
| web-host | control | 前端批 0～6、归档批 3 页面（先 `build-web-docker.sh` + `make statik`） |
| admin（+cli） | control | 时间改为带时区的 UTC RFC3339（前端按显示时区换算） |
| factor-mgr（+cli） | control | 5A：`other_space_usage_count`、`other_space_enabled_count`，与管理台一起换 |
| monitor（+cli） | control | “未归档的数据集”原因文案指向数据归档页 |
| callback-dispatcher | overseas（`setup deploy-unit --release <R>`） | 批 4：事件目录示例与字段说明 |
| trade | overseas | #152：ASHARE 场所、T+1、整手、A 股费用（不改表，t_paper_funding_fees 已在 2f8b3784 建好） |
| collector（+cli） | control | #152：东方财富列表下沉到 packages/cnstock |
| strategy（+cli） | control | #152 |
| 本机 moox-cli | 本机 | rpc 命令覆盖、文案 |

## 顺序

1. 固定 `<R>`，建干净 worktree；`build-web-docker.sh` → `make statik` → `native-release.sh build web-host admin monitor factor-mgr`。
   本机 colima 数据盘 11-08 出过 ext4 I/O 错误（A 股会话记录），前端构建失败时先看 Docker。
2. control：admin → factor-mgr → monitor → strategy → collector → web-host（`native-release.sh install`，每步看到 READY）。
   构建后用 `go list -deps` 看 collector-stream、collector-scf 是否引用 packages/cnstock 有变的部分，有就一起发。
2b. overseas：trade（备份 Trade 库后换二进制）。
3. overseas：`setup release build --release <R>`（干净 worktree + `--source-dir`），`setup deploy-unit --host overseas --profile callback-dispatcher --release <R>`。
4. 本机 CLI 换新。

## 核对

- `native-release.sh status --host control` 全部 ready；Monitor 无新告警。
- 浏览器：新布局各一级菜单、数据采集 › 数据归档、事件中心字段说明、因子页的跨空间计数、策略实例删除入口、交易页、时间带时区后缀。
- 发完把基线提交号与 Trade 的 sha 告诉交易会话（Moox 交易模块深度审查），交易日的 #152 验证由它做（计划 5.9）。
- 5D：清仓进行中刷新详情页，页头仍显示进度（手工验一次）。
