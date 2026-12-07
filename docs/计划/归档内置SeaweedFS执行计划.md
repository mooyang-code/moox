# 归档内置 SeaweedFS 执行计划

日期：2026-11-08　分支：feat/archive-s3（接在批 2 提交 46a91268 之后）　状态：v1，待审查

## 1. 目标与已定事项

用户定了方案 B：把 SeaweedFS 内置进 MooX，部署时不依赖用户自己装对象存储。要求：

1. 发布包按版本固定 weed，校验和写进仓库；
2. 由 systemd 用户服务托管，只听 127.0.0.1；
3. 部署时在机器上生成密钥和 `s3.json`，建桶幂等；
4. 有健康检查，进 Monitor；
5. archive-worker 默认用本机 SeaweedFS；`moox.toml` 配了外部 S3 就用外部的；
6. 文档和测试跟上。

与批 2 一起上线（同一个 PR、同一次原地升级），因子机上现有的手工原型由本次部署接管。

## 2. 关键取舍：weed 随 archive-worker 部署单元交付，不在服务目录里新增组件

服务目录里的“外部程序”要求程序是 Access 调用方（同名外部身份、`moox-<id>` 二进制、`health` 子命令、签名的 `/readyz`），weed 四条都不满足。
新增目录组件要改校验规则、外部身份白名单、Admin 的调用方密钥签发、Monitor 探测路径白名单和 `StartExternalService` 的就绪命令，
而且目录一改，Admin、Monitor、各台 host-gateway、Access 必须同一提交整体发布，还要在 `[deployments]` 里加组件（会和 feat/multi-market 的发布门槛撞上）。

weed 只给本机的 archive-worker 用，生命周期跟着 worker 走，所以按 host-gateway 带 `moox-runtime` 的先例做成 archive-worker 单元的**附带二进制**：

- `unitpackage.unitSpecs["archive-worker"].helpers` 加 `weed`，资源加服务模板和许可证；
- `deploy-archive-worker.sh` 顺带安装、配置、启动 `moox-seaweedfs.service`；
- 影响面只有因子机的 archive-worker 单元和 control 单元（archive-mgr、monitor），批 2 原地升级本来就要发这两处，不动服务目录、不用整体发布。

## 3. 版本固定与打包

- 版本 4.48（Apache-2.0）。官方只发 `.md5`，先按 md5 核对，再把 sha256 写进仓库：
  - `linux_amd64.tar.gz` 46067365 字节，md5 `867076808db89e5e3800aa0a2120a7ae`，sha256 `4a7d108384d044d95212d1342cdda9533fa55842c1c9b41f606ca3c8a9561124`
  - `linux_arm64.tar.gz` 40558283 字节，md5 `b1e7a5826b0b5838ea93d6f36e9bf095`，sha256 `557e92c38c5c7d180748eb8e2b2b45e426f8e5282a4caca8e098a90d09f03a07`
- 新文件 `scripts/build/seaweedfs-sha256.txt`（版本、文件名、sha256 三列）和 `scripts/build/fetch-seaweedfs.sh <arch> <输出目录>`：
  缓存在 `~/.cache/moox/seaweedfs/<版本>/`（仓库外，避免二进制被 `git add` 带进提交），缺了就从 GitHub Releases 下载，`shasum -a 256` 不符就删掉并失败；解出 `weed` 放进输出目录，权限 0755。
- `scripts/build/build.sh archive-worker`：目标平台是 linux 时，编完 worker 再调 `fetch-seaweedfs.sh` 把 `weed` 放进同一个 bin 目录；其他平台不带。
  `release.go` 的 `buildLocalTargets` 与 `build-release.sh` 都走 `build.sh archive-worker`，两条路径自然都有 `weed`（编码时核对）。
- 许可证：仓库新增 `third_party/seaweedfs/LICENSE`（4.48 标签下的原文），作为 archive-worker 单元的资源打进包（`archive-worker/third_party/seaweedfs/LICENSE`），安装时拷到 SeaweedFS 目录。
- 编码时核对：`Binaries()` 把 helper 打进包，`validUnitELF` 接受 weed（静态 Go 程序、架构一致）。

## 4. 部署脚本（`scripts/deploy/deploy-archive-worker.sh`）

新增参数 `--builtin-object-store`（CLI 在 `moox.toml` 没有 `[archive_object_store]` 段时传），与 `--object-store-endpoint` 互斥；两者都不给时不启用对象存储（保留给手工单独运行脚本和合约测试）。
新增 `--seaweedfs-dir`，默认 `<archive-worker 安装目录的上级>/seaweedfs`（生产即 `/data/moox/seaweedfs`，和原型同一目录）。`weed` 取自 `--binary` 同目录的 `weed`。

内置模式的步骤（都在渲染 worker 配置之前完成）：

1. **目录**：`<sw>/{bin,data,config}`，`config` 为 0700。
2. **二进制**：sha256 与已装的不同才替换（`.new` 后 `mv`），记下“已变更”。
3. **端口**：显式指定，避开 8080、8888 这类常用端口，全部只听 127.0.0.1：
   master 11431、volume 11432、filer 11433、S3 11434，gRPC 端口按 weed 默认的 +10000（21431～21434）。
   启动前若端口被非本服务的进程占用就失败退出，提示占用者。
4. **密钥**：唯一来源是 `<sw>/config/s3-credentials.env`（`ACCESS_KEY_ID=`/`SECRET_ACCESS_KEY=`，0600）。不存在才生成（`/dev/urandom` 取随机，只含字母数字），已存在就沿用；不打印。
   每次部署从它派生：`<sw>/config/s3.json`（0600）与 worker 的 `<secrets>/archive-object-store.env`（0600）。文件内容变了才记“已变更”。
5. **`s3.json`**：一个身份 `moox-archive-worker`，`actions` 留空，挂策略 `moox-archive-writer`：
   `s3:PutObject`、`s3:GetObject` 限 `arn:aws:s3:::moox-archive/moox-archive/*`，`s3:ListBucket` 限桶。SeaweedFS 的简单动作 `Write` 含删除，所以必须用策略（原型已实测：删除与写到前缀外都回 403）。
   s3.json 不热加载，变更后必须重启。
6. **服务**：模板 `deploy/systemd/user/moox-seaweedfs.service.tmpl`，`Restart=always`，`LimitNOFILE=65536`，命令：
   `weed -logtostderr=true server -dir=<sw>/data -ip=127.0.0.1 -ip.bind=127.0.0.1 -master.port=11431 -volume.port=11432 -filer -filer.port=11433 -s3 -s3.port=11434 -s3.config=<sw>/config/s3.json -s3.port.iceberg=0 -s3.port.lance=0 -volume.max=0 -master.volumeSizeLimitMB=1024`
   （`-logtostderr` 让日志进 journal、不再写 /tmp；关掉 Iceberg 与 Lance 两个用不到的端口。参数名编码时按 4.48 的 `-h` 逐个核对。）
   单元文件、二进制、s3.json 任一变更就 `daemon-reload` + `restart`，否则 `enable --now`（已在跑就不动）。`--no-start` 只影响 worker，SeaweedFS 照常启动。
7. **就绪**：最多等 90 秒，S3 端口能连上且 `weed shell` 的 `cluster.check` 通过。
8. **建桶**：`s3.bucket.list` 里没有 `moox-archive` 才 `s3.bucket.create`；返回 “already exists” 也算成功。
9. **冒烟对象自动清理**：用 `fs.configure -locationPrefix=/buckets/moox-archive/moox-archive/_smoke/ -ttl=1d -apply` 给冒烟前缀设一天过期（编码时实测 4.48 是否生效；不生效就保留手工删除的说明）。
10. **worker 配置**：渲染 `object_store` 段为 endpoint `127.0.0.1:11434`、region `us-east-1`、bucket `moox-archive`、prefix `moox-archive/`、url_style `path`、use_tls `false`、不设 storage_class，凭据文件指向第 4 步派生的那份。
    改掉现有第 244～247 行“不启用对象存储时删凭据”的逻辑：内置模式下保留。

外部模式（给了 `--object-store-endpoint`）：若装过 `moox-seaweedfs.service`，`disable --now` 停掉，**不删数据**；其余照批 2。

接管原型：同一个目录与 `data/`，原型的桶和数据都留着（冒烟对象已清空）。原型的密钥在 `s3.json` 和 worker 凭据里，没有 `s3-credentials.env`，所以会生成新密钥并重写 `s3.json`、重启；没有别的程序用旧密钥，管理台里也不需要录。原型单元文件同名，被模板覆盖。

## 5. CLI

- `setup/config/archive_object_store.go`：语义改为“有这一段＝外部 S3，没有＝内置 SeaweedFS”。段内校验不变（外部必须有 `secret_id`）。
- `unitdeploy/host.go` / `external.go`：没有这一段时不读 Admin 密钥、不上传对象存储凭据，给脚本传 `--builtin-object-store`。
- 配置页（`configinit/editform.go`、`editor.html`）：这一组的开关文案改为“使用外部 S3（不打开则用因子机内置的 SeaweedFS）”；`moox.toml.example` 两份同步注释。
- 清除与扫描：`deployscan/wipe.py`、`inspect.py` 的 `SERVICES` 加 `moox-seaweedfs.service`，`wipe.go` 的 `known` 加 `seaweedfs`；`system_reset` 的 archive-worker 外部步骤说明里加“SeaweedFS 数据不随系统重置删除”。
- `setup deployment disable/enable` 只停启 worker，不动 SeaweedFS（它不持有任务状态，停 worker 做维护时让它继续跑）。

## 6. 健康检查进 Monitor

现有的远端积压规则要 3 天才升到异常，不够及时。新增一条直接的检查：

- **worker**：每分钟对一个固定的、不存在的键做 HEAD（`<prefix>_probe/absent`）。返回 404 算可用；连接失败、403、5xx 算不可用。
  心跳的 `ObjectStoreInfo` 新增 `probe_error`（最近一次失败原因，可用时为空）与 `unavailable_since`（连续不可用的起点，RFC3339，可用时为空）。外部 S3 也走这条，不区分内置与外部。
- **mgr**：随 worker 在线状态一起，每 30 秒报 `moox_archive_object_store_state{worker}`：0 可用、2 不可用超过 5 分钟、1 不可用未满 5 分钟；worker 没有配置对象存储或不新鲜时不报。指标定义放 `packages/report`，照 `worker_presence.go`。
- **Monitor**：照 `observability/worker_presence.go` 与 `bootstrap/business_freshness.go` 加检查“归档对象存储”：2 告警，原因带 `probe_error`；1 只写在原因里。
- `archive overview` 的 `worker.object_store` 带出这两个字段，便于排障。

## 7. 文档与测试

- 文档：`docs/部署与运维.md`“归档对象存储”改写：默认内置 SeaweedFS（自动部署做了什么、目录、端口、密钥来源、同盘不防盘坏、`Write` 含删除所以用策略），外部 S3（COS 的 A～G）作为可选；
  删掉已提交的手工安装步骤。`docs/模块/归档.md` 第 9 节与健康规则、Monitor 检查列表；`skills/moox/references/modules.md`、`host-registry.md` 提一句。
- 测试：
  - `fetch-seaweedfs.sh`：校验和不符时失败（用假文件）。
  - 部署合约测试 `test-deploy-archive-worker.sh`：内置模式用假的 `weed`（脚本桩）验证生成密钥只一次、二次部署沿用、s3.json 与 worker 凭据一致且 0600、外部模式停掉服务不删数据、内置与外部参数互斥。
  - CLI：没有段时传 `--builtin-object-store`、不调 Admin 取密钥；有段时行为不变。
  - unitpackage：archive-worker 包里有 `bin/weed` 与许可证。
  - worker 探测：用 fakes3 验证 404 → 可用、403/拒绝连接 → 不可用且 `unavailable_since` 保持起点。
  - mgr 指标与 Monitor 检查：照现有 worker presence 的测试补。

## 8. 上线（并入批 2 原地升级，见 `docs/模块/归档.md` 第 8 节）

1. 停 worker、暂停 archive-mgr、备份两个库、执行两份升级 SQL（批 2 原有步骤）。
2. 发 control 单元（含新 archive-mgr 与 monitor），恢复 archive-mgr。
3. `moox.toml` 不加 `[archive_object_store]`；`setup deploy-unit --host factor --profile archive-worker --release <ID>`，再 `setup deployment enable --host factor --component archive-worker --yes`。
4. 核对：`systemctl --user is-active moox-seaweedfs moox-archive-worker`；`ss -ltnp` 只有 127.0.0.1 上的 1143x/2143x；`s3-credentials.env`、`s3.json`、worker 凭据 0600；`ls /tmp | grep weed` 不再有新日志文件。
5. 在因子机上 `moox-archive-worker objectstore-check --config <安装目录>/config/app.yaml --large`：第 1、3～7、10 步通过（第 6、7 步必须 403）。
6. 观察 `archive tasks list` 的 `remote_pending_count` 降到 0、`partitions_uploaded` 有值；抽一个分区用 `objectstore-check --key --sha256` 核对。
7. 故障演练：`systemctl --user stop moox-seaweedfs`，5 分钟后 Monitor 出“归档对象存储”告警，`archive overview` 显示 `probe_error`；`start` 后告警消失，积压自动补传。
8. 清理原型遗留：原型的 9333/8333 端口应已不再监听；`/data/moox/seaweedfs/download/` 是原型的下载目录，验收后删除（先确认里面只有安装包与脚本）。

## 9. 不做

- 不做多副本、纠删码、异地复制；SeaweedFS 和归档文件同盘，只防误删和本地文件损坏，不防整机或整盘故障。要异地副本时换外部 S3。
- 不做 SeaweedFS 的版本自动升级；升级就是改 `seaweedfs-sha256.txt` 里的版本和校验和再发布。
- 不给 SeaweedFS 单独的 enable/disable 命令和 Admin 密钥。

## 10. v2 修订（2026-11-08 独立审查后，以本节为准）

1. **正式发布带上 weed**：`build-release.sh` 走 `build-linux-local.sh`，它只拷 `moox-*` 文件。改为在 `build-linux-local.sh` 的过滤规则里放行 `weed`（同步更新 `test-build-linux-local.sh`）；`build.sh all` 在 linux 目标下也取 weed。文档写明自给 `--binary-dir` 时目录里必须有 `weed`。
2. **mgr 落库**：`internal/service/convert.go` 的 `objectStoreJSON` 与两个转换函数补 `probe_error`、`unavailable_since`（JSON 列，不改 schema）。
3. **`weed shell`**：退出码不可信、master 连不上会卡住。每次都带 `-master=127.0.0.1:11460 -filer=127.0.0.1:11462`，外层 `timeout 20`，按输出文本判断（`cluster.check` 的 ok 行、`s3.bucket.list` 含 `moox-archive`、create 的 “already exists”）。
4. **端口**：11431 已被 strategy 占用，改为 master 11470、volume 11471、filer 11472、S3 11473，gRPC 21470～21473（仓库里无占用）。
5. **遥测**：启动命令加 `-master.telemetry=false`。
6. **顺序**（保持“check-config 不过就什么都不动”）：① 生成/沿用 `s3-credentials.env`，把派生的 worker 凭据写成 `.new`；② 渲染配置并 check-config（指向 `.new` 凭据）；③ 通过后装 weed、写 s3.json、启动/重启 SeaweedFS、等就绪、建桶；④ 再替换 worker 凭据、配置与二进制。
7. **Monitor 落点**：`bootstrap/business_freshness.go` 的类型白名单与检查 ID/名称分支、`observability/overview.go` 调用新构建函数。
8. **原型改为全新部署**：上线时停掉并 disable 原型服务，删除 `/data/moox/seaweedfs`（只有空桶，没有依赖方；含原型的 `download/`），再部署。清理 `/tmp/weed.*` 原型日志；核对改为“部署后 `/tmp/weed.*` 无新文件”（`/tmp/seaweedfs-*.sock` 是 weed 的正常 socket）。
9. **去掉 TTL 步骤**：冒烟对象用 `weed shell` 的 `fs.rm -r` 手工清理，写进文档。
10. **合约测试**：`systemctl`、`ss`、端口连通检查都经 PATH 里的桩替换；`--skip-build` 时 weed 沿用已装的 `<sw>/bin/weed`，没有则失败；密钥用 `od -An -tx1 -N20 /dev/urandom | tr -d ' \n'`，不用 `tr </dev/urandom | head`（pipefail 下 SIGPIPE 返回 141）。
