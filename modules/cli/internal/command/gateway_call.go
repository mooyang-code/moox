package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/spf13/cobra"
)

// newGatewayCallCommand 通过运维 SSH 网关调用任意内部服务方法（JSON 序列化），
// 用于没有专用命令的管理接口。响应里 ret_info.code 非成功时先打印响应，再以非 0 退出码结束。
func newGatewayCallCommand() *cobra.Command {
	var file, space, data, host string
	var yes bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "call <service> <method>",
		Short: "调用内部服务方法（JSON）",
		Long: "service 写完整服务名，例如 trpc.moox.strategy.StrategyMgr（可用的服务与方法见 gateway methods）；--data 为 JSON 文本，@文件 读取文件，- 读取标准输入。" +
			"请求与返回的字段见各模块 proto 与 skill 的接口配方。业务失败（ret_info.code 非 0）时退出码非 0。" +
			"返回密钥明文或完整 webhook 的方法、以及密钥的新建、修改、启停、删除被拒绝，见 gateway methods 的标注。" +
			"写方法（gateway methods 里标“写”）不带 --yes 只预览将要发出的请求。",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if reason, denied := gatewayCallDenied[args[0]+"/"+args[1]]; denied {
				return fmt.Errorf("gateway call 不允许调用 %s %s：%s", args[0], args[1], reason)
			}
			// 没有默认空间：漏写时不能静默落到某个空间。只有服务目录里标 global（不分空间）或 space_optional
			//（不带空间也能调，带了按空间过滤或裁剪）的方法可以省略，省略时请求不带空间头。
			space = strings.TrimSpace(space)
			if space == "" && !gatewayCallSpaceOptional(args[0], args[1]) {
				return errors.New("缺少 --space-id：这个方法要写明空间（服务目录里标 global 或 space_optional 的方法才能省略）")
			}
			body, err := readGatewayCallBody(data)
			if err != nil {
				return err
			}
			var request any
			if err := json.Unmarshal(body, &request); err != nil {
				return fmt.Errorf("--data 不是合法的 JSON: %w", err)
			}
			// Storage 只认请求体的 space_id（空串当作全部空间），--space-id 只进请求头管不住它：
			// 分空间的 Storage 方法要求请求体写明同一个空间，与管理台转发 Storage 的校验相同。
			if space != "" && gatewayStorageSpaceScoped(args[0], args[1]) {
				if _, err := spacecontext.RequestBodySpace(space, body); err != nil {
					return fmt.Errorf("%w（在 --data 里写 \"space_id\":\"%s\"）", err, space)
				}
			}
			if readOnly, known := gatewayMethodReadOnly(args[0], args[1]); known && !readOnly && !yes {
				preview := map[string]any{"service": args[0], "method": args[1], "host": host, "request": request, "note": "写方法默认只预览"}
				if space != "" {
					preview["space_id"] = space
				}
				return writePreview(cmd, preview)
			}
			cmd.SilenceUsage = true
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			return runRPC(ctx, cmd.OutOrStdout(), rpcInvocation{File: file, Service: args[0], Method: args[1], SpaceID: space, HostID: host, Request: request}, false)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().StringVar(&space, "space-id", "", "请求携带的空间 ID：服务目录里标 global 的方法不分空间，可省略；标 space_optional 的方法带上时按空间过滤或裁剪、省略时不按空间；其余方法必填")
	cmd.Flags().StringVar(&data, "data", "{}", "请求 JSON；@文件 读取文件，- 读取标准输入")
	cmd.Flags().StringVar(&host, "host", "", "只调用这台主机上的服务（moox.toml 里的主机名）；默认本机优先")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行写方法；不加只预览（只读方法不受影响）")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "调用超时")
	return cmd
}

// newGatewayMethodsCommand 从内嵌的服务目录列出内部服务与方法，标出只读方法和 moox-cli 是否有权调用；不连网。
func newGatewayMethodsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "methods [服务名关键字]",
		Short: "列出 gateway call 可调用的内部服务与方法（只读，不连网）",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			catalog, err := servicecatalog.LoadEmbedded()
			if err != nil {
				return err
			}
			keyword := ""
			if len(args) == 1 {
				keyword = strings.ToLower(args[0])
			}
			out := cmd.OutOrStdout()
			for _, component := range catalog.Components {
				for _, service := range component.Services {
					if keyword != "" && !strings.Contains(strings.ToLower(service.Path), keyword) {
						continue
					}
					allowed := map[string]bool{}
					for _, method := range service.MethodNames() {
						if catalog.Allowed(servicecatalog.OperatorMooxCLI, service.Path, method) {
							allowed[method] = true
						}
					}
					if len(allowed) == 0 {
						continue
					}
					fmt.Fprintf(out, "%s（组件 %s）\n", service.Path, component.ID)
					for _, method := range service.MethodNames() {
						kind := "写"
						if catalog.ReadOnly(service.Path, method) {
							kind = "只读"
						}
						if !allowed[method] {
							kind += "，moox-cli 无权调用"
						} else if _, denied := gatewayCallDenied[service.Path+"/"+method]; denied {
							kind += "，gateway call 已禁用（含明文，见 --help）"
						}
						fmt.Fprintf(out, "  %-36s %s\n", method, kind)
					}
				}
			}
			return nil
		},
	}
}

// embeddedCatalog 只解析一次内嵌服务目录：每条规格命令的帮助文本都要查它。
var embeddedCatalog = sync.OnceValues(servicecatalog.LoadEmbedded)

// gatewayMethodReadOnly 查内嵌服务目录：方法是否只读；服务或方法不在目录里时 known 为 false，交给网关按 ACL 处理。
func gatewayMethodReadOnly(service, method string) (readOnly, known bool) {
	catalog, err := embeddedCatalog()
	if err != nil {
		return false, false
	}
	item, ok := catalog.Service(service)
	if !ok {
		return false, false
	}
	if _, declared := item.Method(method); !declared {
		return false, false
	}
	return catalog.ReadOnly(service, method), true
}

// gatewayStorageSpaceScoped 判断方法是不是分空间的 Storage 方法（控制台名 storage、空间策略不是 global）。
func gatewayStorageSpaceScoped(service, method string) bool {
	catalog, err := embeddedCatalog()
	if err != nil {
		return false
	}
	item, ok := catalog.Service(service)
	if !ok || item.ConsoleName != "storage" {
		return false
	}
	policy, known := gatewayMethodSpacePolicy(service, method)
	return known && policy != servicecatalog.SpacePolicyGlobal
}

// gatewayCallSpaceOptional 判断 gateway call 能否省略 --space-id：服务目录里标 global 或 space_optional 的方法可以。
func gatewayCallSpaceOptional(service, method string) bool {
	policy, known := gatewayMethodSpacePolicy(service, method)
	return known && (policy == servicecatalog.SpacePolicyGlobal || policy == servicecatalog.SpacePolicyOptional)
}

// gatewayMethodSpacePolicy 查内嵌服务目录：方法的空间策略（方法级优先，其次服务级；带控制台名的服务省略时是 space_required；
// 不带控制台名的服务不走控制台空间策略，如 HostAgentMgr、EventBusMgr、EngineControl，允许省略 --space-id）。
func gatewayMethodSpacePolicy(service, method string) (policy string, known bool) {
	catalog, err := embeddedCatalog()
	if err != nil {
		return "", false
	}
	item, ok := catalog.Service(service)
	if !ok {
		return "", false
	}
	declared, ok := item.Method(method)
	switch {
	case !ok:
		return "", false
	case declared.SpacePolicy != "":
		return declared.SpacePolicy, true
	case item.SpacePolicy != "":
		return item.SpacePolicy, true
	case item.ConsoleName != "":
		return servicecatalog.SpacePolicyRequired, true
	default:
		return servicecatalog.SpacePolicyOptional, true
	}
}

func readGatewayCallBody(data string) ([]byte, error) {
	switch {
	case data == "-":
		return io.ReadAll(os.Stdin)
	case strings.HasPrefix(data, "@"):
		return os.ReadFile(strings.TrimPrefix(data, "@"))
	default:
		return []byte(data), nil
	}
}

func init() {
	gatewayCmd := &cobra.Command{Use: "gateway", Short: "直接调用内部服务（没有专用命令的管理接口）"}
	gatewayCmd.AddCommand(newGatewayCallCommand(), newGatewayMethodsCommand())
	rootCmd.AddCommand(gatewayCmd)
}
