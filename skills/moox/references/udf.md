# 自定义算子（wasm UDF）

DSL 表达不了的**那一步算法**，用 Rust 写成自定义算子，编译成 wasm，发布后在因子表达式里调用：`udf.<名称>(<序列输入>..., <参数>...)`。
能用内置算子表达的部分写在 DSL 里，作为 UDF 的输入。源码放在用户**自己的私有 git 仓库**（不进 moox 仓库），系统只记录提交号。
全部命令在 `moox-cli udf` 下，不直接调接口。设计见 `docs/模块/因子.md` 的自定义算子一节。

## 流程

> **在独立私有 UDF 仓库中运行时**：`publish`、`preview`、`activate`、`list`、`show` 需要连接集群，**必须通过 `--file <moox.toml 绝对路径>` 指定部署配置**（默认读当前目录 `./moox.toml` 会找不到）。首次建工作区必须在**完全为空的目录**先运行 `moox-cli udf new`（自动生成工作区与 `Cargo.lock`；若先执行了 `git init`，会因存在 `.git` 非空目录被拒绝），生成后再执行 `git init` 把源码与 `Cargo.lock` 一并提交，最后运行 `moox-cli udf build`。

```bash
moox-cli udf new <名称> --sdk-path <moox 目录>/sdk/rust   # 空目录生成工作区（当前尚未打 SDK git tag 时须传 --sdk-path）；已有工作区只添加 crate（名称 ^[a-z][a-z0-9_]{0,47}$）
# 编辑 udfs/<名称>/src/lib.rs、udf.toml（说明与示例）、tests/fixtures/*.json（对拍样本）；改的过程中可以反复 udf build 自检
git init && git add -A && git commit -m "init udf"        # 先提交（含 Cargo.lock）：build 记录提交号，publish 要求工作区干净且 HEAD 一致
moox-cli udf build [<名称>]                               # 源码扫描 → clippy(-D warnings) → 原生测试 → 编译 → 模块检查 → 一致性测试 → dist/<名称>-<哈希>.udfpkg
moox-cli udf publish --file /path/to/moox.toml dist/<名称>-<哈希>.udfpkg   # 服务端复核并重跑一致测试；存为不可变版本（未启用）
moox-cli udf preview --file /path/to/moox.toml <名称>@<哈希> --space-id <空间> --spec <因子定义文件> --task-id <因子任务> \
  [--subjects BTC-USDT,ETH-USDT --periods 20 --params '{"window":{"default_value":20}}']
moox-cli udf activate --file /path/to/moox.toml <名称>@<哈希>             # 默认只给影响清单与前提检查，不修改；确认后加 --yes 才切换
```

`udf new` 生成的工作区自带 `AGENTS.md`（编写规范）、`clippy.toml`（禁用清单）、`rust-toolchain.toml`（锁定版本与 wasm 目标）。写 UDF 先读它。
没有发布 SDK 标签时必须传 `--sdk-path` 指向本地 `sdk/rust` 目录（源码仓库或产物包中的 `sdk/rust`）。

## 编写规范摘要

- 用 `#[udf(name = "<名称>", inputs = [x], params = { n: int(2..=500), q: float(0.0..=1.0) }, lookback = "4*n", nan = "strict"|"relaxed", min_valid = N)]`
  标注一个函数 `fn f(x: &Window, p: &<驼峰名>Params) -> f64`；多个输入写 `inputs = [x, y]`，函数对应多个 `&Window`。`nan` 不写就是 `strict`；`min_valid` 只在 `relaxed` 下写（默认 1）。一个 crate 一个 UDF。
- 回看公式只允许常量，或 `a*<整数参数>+b`（`4*n`、`n+1`）；参数取下限时窗口长度要 ≥ 1。
- **只依赖窗口**：不保留跨调用状态（禁用 `static` 可变状态、`Cell`、`Mutex`、原子类型、`thread_local!`）；只读 `Window` 里的数据，越界即 panic（失败）。
- **确定性**：arm64 与 amd64 上逐位相同。禁用融合乘加（`mul_add`）、`to_bits`/`from_bits`、`copysign`、`is_sign_negative`/`is_sign_positive`、时间、随机、线程、环境、
  `HashMap`/`HashSet` 的遍历（需要有序遍历用 `BTreeMap`）。没有 `unsafe`。
- **空值**：默认严格（窗口含 NaN 就输出 NaN，不调用你的函数）；`relaxed` 时各输入的 NaN 只能在窗口开头，函数收到共同有效段。输出有限值或 NaN，无法计算就返回 NaN。
- 优先写朴素循环，热路径不分配内存；需要与内置算子逐位一致的累加语义时才用 `moox_udf::exact`。
- fixtures 格式：`{"cases": [{"name", "params": [...], "inputs": [[...]], "expected": [...], "rel_tol": 0}]}`，NaN 写成 `null`，
  `inputs` 的长度 = `expected` 的长度 + 窗口长度 − 1，`rel_tol` 为 0 要求逐位一致。

## 切换启用版本（有引用方时）

前提与 `factor update` 相同：没有已启用的成员引用它，受影响任务没有已经开始的补算作业。不需要暂停引擎（新 UDF 的首次 `activate` 没有引用方，前提都满足）：

1. `moox-cli udf activate --file /path/to/moox.toml <名称>@<哈希>`（不带 `--yes` 只预览）：看影响清单（因子定义 → 成员 → 因子任务 → 策略实例）、新旧 `definition_hash` 与回看、前提检查；
   回看变长时按提示核对源数据保留期与引擎配置（`window.lookback`、`window.max_memory`、`memory.total_budget`、`compute.max_memory`）；
   > **重要提醒**：`ActivateUdf` 预览返回的影响清单中，策略实例列**仅包含通过 `factor_params` 独占绑定因子任务的实例，不包含普通“只读因子任务”的策略实例**！切换版本会使引用该 UDF 的因子 `definition_hash` 改变，所有读取该因子列的策略实例均会进入 `factor_changed`——切换前请额外用 `moox-cli strategy instance list --space-id <空间>` 逐个核对全部依赖该因子任务的策略实例。
2. 停用前提里列出的已启用成员（`moox-cli factor member disable --space-id <空间> --task-id <任务> --member-key <成员> --yes`，先告诉用户：停用期间这些结果列不产出），
   取消列出的已经开始的补算作业（`moox-cli factor recalc cancel --space-id <空间> --job-id <作业>`）；
3. `moox-cli udf activate <名称>@<哈希> --yes`；
4. 重新启用成员（`factor member enable`），等引擎下一次同步目录并预热；停用期间没有产出的周期用 `moox-cli factor recalc submit` 按新版本补算；
5. 引用它的因子定义 `definition_hash` 变了，关联的策略实例会进入 `factor_changed`，重新启用；需要更早的历史一致时显式补算。

回滚就是 `activate` 指回旧版本，步骤相同。**UDF 不支持删除版本或反激活（停用全部版本）**，所有已发布版本不可变留档；若不再使用某 UDF，停用并移除引用它的因子成员即可。`moox-cli udf show <名称>` 看各版本、引用关系与各引擎的模块状态（ready / fetching / fetch_failed / compile_failed）。
不要对 FactorMgr 做系统暂停（它会拒绝修改类接口，包括取消补算与切换）。

## 引擎运行与物理上限

因子引擎默认执行约束（可在 `moox.toml` 的 `[overrides."factor-engine"."engine.yaml"]` 中按需调整 `udf.*`）：
- `udf.call_timeout`：默认 `10s`（实例化与单次调用超时上限）
- `udf.instance_memory`：默认 `512MiB`（单个 wasm 实例内存上限，计入引擎进程总内存预算）
- `udf.batch_bytes`：默认 `64MiB`（单批输入输出拷贝上限，合法范围 `1MiB`～`64MiB`）
- `udf.idle_timeout`：默认 `5m`（空闲实例回收时间）

## 失败语义

UDF 失败（panic、超时、内存超限）只让这一次计算失败：同一任务本期的成员结果全部为空值（NULL，**不写 NaN**），任务状态 `degraded`，`GetStatus` 的 `failed_subjects` 列出失败标的；引擎与其他任务不受影响，故障成员撤掉后下一期恢复。
失败原因看引擎日志 `factor_udf_call_failed`（带原因与错误文本）或指标 `factor_udf_failures_total{udf,reason}`（`trap`、`timeout` 等）；`factor_compute_failed` 只写 `reason=degraded`。
在 `fill_nan`、`cs_rank` 里调用 UDF，失败同样整体失败，不会被吞成空值。
