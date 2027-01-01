.PHONY: check-timer-startup build build-storage-linux check-boundaries check-factor-split check-module-boundaries check-proto-time-fields check-package-boundaries check-logship check-calendar-release-list check-gofmt check-error-language check-go-static check-arm64-no-fma check-go-race check-web-format check-format check-lint test-docs-architecture test-greenfield-contract test-trpc-plugin-config test-go-workspace-shard-contract test-check-build-env test-build-factor test-storage-boundary test-build-linux-local-contract test-build-version-contract test-release-bundle-manifest test-event-contracts test-skill-contracts proto-check test test-go test-web verify-pr verify test-moox-ca proto

build:
	./scripts/build/build.sh

build-storage-linux:
	bash scripts/build/build-linux-local.sh storage

check-boundaries: check-module-boundaries check-package-boundaries check-factor-split check-timer-startup check-logship check-calendar-release-list

check-factor-split:
	bash scripts/test/contract/test-check-factor-split.sh
	./scripts/check/check-factor-split.sh

check-timer-startup:
	./scripts/check/check-timer-startup.sh

check-module-boundaries:
	./scripts/check/check-module-boundaries.sh

check-proto-time-fields:
	bash scripts/test/contract/test-check-proto-time-fields.sh
	./scripts/check/check-proto-time-fields.sh

check-package-boundaries:
	./scripts/check/check-package-boundaries.sh

# modules/*/cmd 下的常驻组件 main 都直接引入 packages/logship。
check-logship:
	./scripts/check/check-logship.sh

# 依赖 packages/marketcalendar 的 modules/*/cmd 入口须在年度日历发布清单中全部归类，并与文档同步。
check-calendar-release-list:
	bash scripts/test/contract/test-check-calendar-release-list.sh
	./scripts/check/check-calendar-release-list.sh

test-storage-boundary:
	bash scripts/test/contract/test-storage-boundary-contract.sh

test-build-linux-local-contract:
	bash scripts/test/contract/test-build-linux-local.sh

# 发布构建出来的每个服务组件都要能上报版本号（不是 dev）。
test-build-version-contract:
	bash scripts/test/contract/test-build-version-injection.sh

test-event-contracts:
	bash scripts/check/verify-event-contracts.sh

# 起真实进程的联调：编译产物后依次跑 scripts/test/gates/ 下的脚本。主机网关那一条要 Linux 的 127.0.0.2，别的系统上跳过。
.PHONY: test-e2e-gates
test-e2e-gates:
	bash scripts/test/gates/run-e2e-gates.sh

test-trpc-plugin-config:
	bash scripts/test/contract/test-trpc-plugin-config.sh

test-go-workspace-shard-contract:
	bash scripts/test/contract/test-go-workspace-shard-contract.sh

test-check-build-env:
	bash scripts/test/contract/test-check-build-env.sh

test-build-factor:
	bash scripts/test/contract/test-build-factor.sh

check-gofmt:
	./scripts/check/check-gofmt.sh

# 接口层与命令行的报错必须是中文。
check-error-language:
	./scripts/check/check-error-language.sh

# staticcheck 与 deadcode；工具版本固定在脚本里，第一次运行要联网下载。
check-go-static:
	./scripts/check/check-go-static.sh

# 校验纯计算核心包在 linux/arm64 汇编中不含融合乘加（FMA）指令，防止跨架构浮点尾数漂移。
check-arm64-no-fma:
	./scripts/check/check-arm64-no-fma.sh

# 竞态检测，慢，不进 verify；由 .github/workflows/race.yml 每天跑一次。
check-go-race:
	./scripts/check/check-go-race.sh

check-web-format:
	pnpm --dir web run lint:prettier:check

check-format: check-gofmt check-web-format

check-lint:
	pnpm --dir web run lint:eslint:check

test-docs-architecture:
	bash scripts/test/contract/test-docs-architecture.sh

test-greenfield-contract:
	bash scripts/test/contract/test-greenfield-contract.sh

test: test-go test-web test-rust

# Rust SDK、示例与测试样本：格式、clippy（-D warnings）、单元测试、宏的编译期错误用例；
# 然后重新构建测试 wasm，并要求它们的一致性测试输出摘要与固定在 packages/factorudf/testdata/digests.json 里的预期值相同
# （摘要只取决于行为，不取决于 wasm 字节：不同平台构建出的字节可能不同，行为必须相同）。
.PHONY: test-rust udf-testdata
test-rust: udf-testdata
	cd sdk/rust && cargo fmt --all -- --check
	cd sdk/rust && cargo clippy --workspace --all-targets --locked -- -D warnings
	cd sdk/rust && cargo test --workspace --locked
	cd packages/factorudf && go test -count=1 -run 'TestPinnedConformanceDigests' ./...

udf-testdata:
	bash scripts/build/build-udf-testdata.sh

test-go:
	./scripts/test/contract/test-go-workspace.sh

.PHONY: test-release-bundle-manifest
test-release-bundle-manifest:
	./scripts/test/contract/test-release-bundle-manifest.sh

test-web:
	CI=true pnpm --dir web install --frozen-lockfile
	pnpm --dir web test
	pnpm --dir web build:prod

proto-check:
	$(MAKE) proto
	@dirty="$$(git status --porcelain)"; \
	if [ -n "$$dirty" ]; then \
		echo "proto-check 失败：重新运行 make proto 后产生未提交差异，请执行 make proto 并提交变更：" >&2; \
		git status --short >&2; \
		git diff --stat >&2; \
		git diff | head -n 60 >&2; \
		exit 1; \
	fi

.PHONY: check-go-module-graph
check-go-module-graph:
	bash scripts/ci/check-go-module-graph.sh

# proto-check 需要固定版本的 trpc-open、protoc、protoc-gen-go、goimports，且要求生成结果与提交逐字节一致。
# PR CI 的 verify (core) 与自托管运行器的 verify-trusted 均通过 scripts/ci/install-proto-tools.sh 启用此检查；
# 本地未安装代码生成工具时可用 SKIP_PROTO_CHECK=1 跳过。
PROTO_CHECK := $(if $(SKIP_PROTO_CHECK),,proto-check)

# make verify 由下面几组检查组成，PR 上的 CI 按组并行运行（make verify-ci-<组>）；本机和自托管运行器的 make verify 仍然依次全跑。
# 新增检查时放进某一组，verify 与各组自动保持一致。组之间互不依赖：需要前端依赖的检查都放在 web 组，由 test-web 先安装。
VERIFY_PR_UNITS := check-go-module-graph $(PROTO_CHECK) test-greenfield-contract
VERIFY_PR_CONTRACTS := test-event-contracts test-build-linux-local-contract test-build-version-contract test-check-build-env test-build-factor test-release-bundle-manifest test-e2e-gates
VERIFY_CORE_CHECKS := check-gofmt check-error-language check-boundaries check-proto-time-fields test-trpc-plugin-config test-go-workspace-shard-contract test-docs-architecture test-moox-ca test-skill-contracts
VERIFY_STORAGE_CHECKS := test-storage-boundary
VERIFY_STATIC_CHECKS := check-go-static check-arm64-no-fma

verify-pr: $(VERIFY_PR_UNITS) $(VERIFY_PR_CONTRACTS) test

.PHONY: verify-ci-core verify-ci-contracts verify-ci-storage verify-ci-static verify-ci-web
verify-ci-core: $(VERIFY_PR_UNITS) $(VERIFY_CORE_CHECKS)
verify-ci-contracts: $(VERIFY_PR_CONTRACTS)
verify-ci-storage: $(VERIFY_STORAGE_CHECKS)
verify-ci-static: $(VERIFY_STATIC_CHECKS)
verify-ci-web: test-web check-web-format check-lint
	CI=true pnpm install --frozen-lockfile
	pnpm docs:build

# Go 工作区测试不属于任何一组：CI 里按 MOOX_GO_SHARD 切成几片并行跑，完整的 make verify 通过 test 目标运行它。
verify: verify-ci-core verify-ci-contracts verify-ci-storage verify-ci-static test verify-ci-web

test-moox-ca:
	bash scripts/test/contract/test-install-moox-ca.sh

test-skill-contracts:
	bash skills/moox/scripts/test-find-bin.sh
	bash skills/moox/scripts/test-private-network-contract.sh
	bash skills/moox/scripts/test-eventbus-credentials-contract.sh
	bash skills/moox/scripts/test-factor-convert-contract.sh
	bash skills/moox/scripts/test-strategy-check-contract.sh
	bash skills/moox/scripts/test-monitor-db-check.sh
	bash skills/moox/scripts/test-import-verify.sh
	bash skills/moox/scripts/test-cleanup-scan.sh

proto:
	$(MAKE) -C packages/commonpb all
	$(MAKE) -C packages/gatewayclient/directorypb all
	$(MAKE) -C packages/metricspb all
	$(MAKE) -C packages/logship/logshippb all
	$(MAKE) -C packages/hostmetricpb all
	$(MAKE) -C packages/events all
	$(MAKE) -C modules/storage proto
	$(MAKE) -C modules/admin/proto all
	$(MAKE) -C modules/trade/proto all
	$(MAKE) -C modules/collector/proto all
	$(MAKE) -C modules/egressproxy/proto all
	$(MAKE) -C modules/factor/proto all
	$(MAKE) -C modules/monitor/proto all
	$(MAKE) -C modules/eventbus/proto all
	$(MAKE) -C modules/hostagent/proto all
	$(MAKE) -C modules/strategy/proto all
	$(MAKE) -C modules/archive/proto all
	$(MAKE) -C modules/logcenter/proto all

.PHONY: test-deployment-packages
test-deployment-packages:
	go test ./modules/cli/internal/setup/bundle ./modules/cli/internal/setup/fetchunit ./modules/cli/internal/setup/deploy ./modules/cli/internal/setup/deployscan

.PHONY: test-host-deployment
test-host-deployment:
	go test ./modules/admin/internal/service/sysdeploy/... ./modules/admin/cmd/cli ./modules/cli/internal/setup/client ./modules/cli/internal/doctor ./modules/cli/internal/command -run 'TestHostTopologyAPIOverRealTRPC|TestTopology|TestSyncTopology|TestDoctorDeployments'

.PHONY: test-host-identity-bundles
test-host-identity-bundles:
	go test ./modules/admin/cmd/cli ./modules/admin/internal/pki ./packages/gatewayclient ./packages/servicecatalog/hostgatewayconfig -run 'TestBootstrap|TestHostBundle|TestInfo|TestPersistentCA|TestFileConfig'
	go test ./modules/cli/internal/setup/identitybundle
