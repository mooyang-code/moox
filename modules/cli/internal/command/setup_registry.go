package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	"github.com/mooyang-code/moox/packages/servicecatalog"
)

const acceptRegistryFlag = "accept-registry-changes"

const acceptRegistryUsage = "确认用 moox.toml 覆盖线上的主机与部署登记：两者有差异或读不到线上登记时，不加就停下"

// defaultSetupReadRegistry 读线上的主机与部署登记；控制机还没装过时没有可比的登记，返回 nil。
func defaultSetupReadRegistry(ctx context.Context, operatorDir, file string, snapshot *setupSnapshot) (*setupclient.Registry, error) {
	control := snapshot.Manifest.ControlHost().Name
	reports, err := defaultSetupScanDeployment(ctx, snapshot, deployscan.Options{Host: control})
	if err != nil {
		return nil, err
	}
	if len(reports) != 1 || !reports[0].Installed {
		return nil, nil
	}
	gateway, err := openCommandGateway(gatewayio.WithOperatorDir(ctx, operatorDir), file, snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	defer gateway.Close()
	return setupclient.New(gateway).Registry(ctx)
}

// checkSetupRegistry 在动任何主机之前比对 moox.toml 与线上登记：部署会按 moox.toml 整份覆盖登记，
// 拿错了配置会悄悄改掉线上的主机与部署。有差异或读不到时，没带 --accept-registry-changes 就停下。
// redeployed 是这次会重新部署的主机，它们的证书会随部署重签，不用另外提醒。
func checkSetupRegistry(ctx context.Context, deps setupDeps, log io.Writer, operatorDir, file string, snapshot *setupSnapshot, accept bool, redeployed ...string) error {
	registry, err := deps.readRegistry(ctx, operatorDir, file, snapshot)
	if err != nil {
		if !accept {
			return fmt.Errorf("registry_unreadable: 读不到线上的主机与部署登记，没法确认这次部署会改掉什么，没有动任何主机：%w。确认手上的 moox.toml 就是线上在用的那份后，加 --%s 重跑", err, acceptRegistryFlag)
		}
		fmt.Fprintf(log, "警告：读不到线上登记，按 --%s 直接用 moox.toml 覆盖：%v\n", acceptRegistryFlag, err)
		return nil
	}
	if registry == nil {
		return nil
	}
	declared, err := snapshot.Manifest.Declared()
	if err != nil {
		return err
	}
	catalog, err := servicecatalog.LoadEmbedded()
	if err != nil {
		return errors.Join(errors.New("读取服务目录失败"), err)
	}
	diff := setupclient.DiffRegistry(declared, registry, catalog)
	if len(diff.Changes) == 0 {
		return nil
	}
	message := "  " + strings.Join(diff.Changes, "\n  ")
	for _, host := range diff.CertificateHosts {
		if !slices.Contains(redeployed, host) {
			message += fmt.Sprintf("\n主机 %s 的地址或可达方式变了但这次不部署它，证书要另外重签：moox-cli setup deploy --host %s --component host-gateway，再 moox-cli setup restart --host %s --component host-gateway --yes 换上新证书（同机有 eventbus 时一起重启）", host, host, host)
		}
	}
	if !accept {
		return fmt.Errorf("registry_changed: moox.toml 与线上登记不一致，部署会按它整份覆盖，没有动任何主机：\n%s\n先确认这份 moox.toml 是对的；确实要改，加 --%s 重跑", message, acceptRegistryFlag)
	}
	fmt.Fprintf(log, "按 --%s 用 moox.toml 覆盖线上登记：\n%s\n", acceptRegistryFlag, message)
	return nil
}
