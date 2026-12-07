# 构建

构建一律在本机进行，环境准备、各系统的前置依赖、构建与发布步骤见仓库 `docs/构建手册.md`。

最常用的几条（在仓库根目录运行）：

```bash
# 检查本机缺什么，并给出本机系统上的安装命令；Agent 用 --json
bash scripts/build/check-build-env.sh --profile all

# 构建 linux/amd64 服务端二进制：纯 Go 的在本机交叉编译，含 CGO 的（Storage）自动进 Docker；用 --out bin-linux 与本机 macOS bin/ 区分
# 注：storage 目标会同时编出 moox-storage-primary、moox-storage-view 与配套 moox-storage-cli（单独编 storage-primary 不含 moox-storage-cli，部署会报 binary_missing）
bash scripts/build/build-linux-local.sh --out bin-linux admin collector storage

# 本机自己用的二进制（例如 moox-cli）；加 TARGET_GOOS / TARGET_GOARCH 可编成别的系统
./scripts/build/build.sh cli
```

- 构建 `admin` 时默认通过 Docker 自动构建并嵌入管理台前端（`scripts/build/build-web-docker.sh`），无需在本机单独安装 Node.js。
- Go 版本以仓库根的 `.go-version` 为准，构建脚本要求完全一致；没有就运行 `bash scripts/build/install-go.sh`。
- 构建目标即 `scripts/build/build.sh` 的参数，`build-linux-local.sh` 不支持 `all`，要逐个写明目标。
- 边界检查：`make check-boundaries`；推送前的本地预检：`bash scripts/ci/local-verify.sh`。
- 发布到线上见 [`source-deploy.md`](source-deploy.md)。
