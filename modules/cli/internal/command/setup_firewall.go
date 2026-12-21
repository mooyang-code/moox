package command

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	cloudtencent "github.com/mooyang-code/moox/modules/cli/internal/tencentcloud"
	"github.com/mooyang-code/moox/modules/cli/internal/tencenthost"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/spf13/cobra"
)

// setupFirewallSummary is intentionally small and secret-free so setup output
// can be persisted by CI without exposing Tencent credentials.
type setupFirewallSummary struct {
	Status      string `json:"status"`
	Targets     int    `json:"targets"`
	Rules       int    `json:"rules"`
	Skipped     int    `json:"skipped"`
	AlreadyOpen int    `json:"already_open"`
	Created     int    `json:"created"`
}

type setupFirewallTarget struct {
	Host  topology.Host
	Rules []cloudtencent.CreateFirewallRulesOptions
}

func newSetupFirewallCommand(deps setupDeps) *cobra.Command {
	var file string
	var yes bool
	cmd := &cobra.Command{
		Use:   "firewall",
		Short: "初始化所有目标主机的腾讯云防火墙端口（默认只预览，--yes 才执行）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			if !yes {
				targets, err := setupFirewallTargets(snapshot.Manifest)
				if err != nil {
					return err
				}
				return writePreview(cmd, map[string]any{"action": "open_firewall_ports", "targets": setupFirewallPreview(targets)})
			}
			result, err := deps.ensureFirewall(cmd.Context(), snapshot)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, result)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认放行；不加只预览将要放行的端口")
	return cmd
}

// setupFirewallPreview 把将要放行的规则整理成可读的预览。
func setupFirewallPreview(targets []setupFirewallTarget) []map[string]any {
	out := make([]map[string]any, 0, len(targets))
	for _, target := range targets {
		rules := make([]map[string]string, 0, len(target.Rules))
		for _, rule := range target.Rules {
			rules = append(rules, map[string]string{"protocol": rule.Protocol, "ports": rule.Ports, "cidr": rule.CidrBlock, "description": rule.Description})
		}
		out = append(out, map[string]any{"host": target.Host.Name, "address": target.Host.Address, "rules": rules})
	}
	return out
}

// defaultSetupEnsureFirewall opens only ports used by the deployed runtime.
// It is idempotent and is safe to run before or after any service deployment.
func defaultSetupEnsureFirewall(ctx context.Context, snapshot *setupSnapshot) (setupFirewallSummary, error) {
	if snapshot == nil {
		return setupFirewallSummary{}, fmt.Errorf("firewall: setup configuration is missing")
	}
	targets, err := setupFirewallTargets(snapshot.Manifest)
	if err != nil {
		return setupFirewallSummary{}, err
	}
	return ensureFirewallTargets(ctx, snapshot, targets)
}

// setupEnsureRelayFirewall 在部署只能出站的主机之前，经腾讯云接口确认 control 的跨主机端口（反向连接）
// 与 EventBus 主机上的 EventBus 端口（出站主机的 HostAgent 上报）对公网开放；出站主机的出口 IP 会变，只能按 0.0.0.0/0 放行，
// 认证由 TLS 与签名完成。任何一条规则无法确认都返回错误，不让部署在网络不通的情况下继续。
func setupEnsureRelayFirewall(ctx context.Context, snapshot *setupSnapshot) (setupFirewallSummary, error) {
	if snapshot == nil {
		return setupFirewallSummary{}, fmt.Errorf("firewall: setup configuration is missing")
	}
	summary, err := ensureFirewallTargets(ctx, snapshot, setupRelayFirewallTargets(snapshot.Manifest))
	if err != nil {
		return summary, err
	}
	if summary.Status != "ready" {
		return summary, fmt.Errorf("firewall: could not confirm control port %d and EventBus port %d are open for outbound hosts; check the Tencent Cloud credentials and the control and EventBus instances", servicecatalog.HostGatewayRemotePort, snapshot.Manifest.EventBus.Port)
	}
	return summary, nil
}

// setupRelayFirewallTargets 是出站主机接入需要的端口：control 的网关端口，和 EventBus 所在主机的 EventBus 端口。
// 两者是同一台主机时合并成一个目标。
func setupRelayFirewallTargets(manifest *topology.Config) []setupFirewallTarget {
	gateway := cloudtencent.CreateFirewallRulesOptions{Protocol: "TCP", Ports: fmt.Sprint(servicecatalog.HostGatewayRemotePort), CidrBlock: "0.0.0.0/0", Action: "ACCEPT", Description: "MooX service gateway native"}
	control, bus := manifest.ControlHost(), manifest.EventBusHost()
	targets := []setupFirewallTarget{{Host: control, Rules: []cloudtencent.CreateFirewallRulesOptions{gateway}}}
	busRule := setupEventBusFirewallRule(manifest.EventBus.Port)
	if bus.Name == control.Name {
		targets[0].Rules = append(targets[0].Rules, busRule)
		return targets
	}
	return append(targets, setupFirewallTarget{Host: bus, Rules: []cloudtencent.CreateFirewallRulesOptions{busRule}})
}

func ensureFirewallTargets(ctx context.Context, snapshot *setupSnapshot, targets []setupFirewallTarget) (setupFirewallSummary, error) {
	targets = slices.DeleteFunc(targets, func(target setupFirewallTarget) bool { return !target.Host.IsTencent() })
	if len(targets) == 0 {
		return setupFirewallSummary{Status: "ready"}, nil
	}
	tencent, err := cloudtencent.NewClient(cloudtencent.ClientOptions{
		SecretID:  snapshot.Secrets.TencentCloud.SecretID,
		SecretKey: snapshot.Secrets.TencentCloud.SecretKey,
		Region:    snapshot.Manifest.CloudRegion(),
	})
	if err != nil {
		return setupFirewallSummary{}, fmt.Errorf("firewall: %w", err)
	}
	summary := setupFirewallSummary{Status: "ready", Targets: len(targets)}
	// 各主机并行：区域解析和回退按主机做一次，不再按规则。
	results := make([]firewallHostResult, len(targets))
	var workers sync.WaitGroup
	for i, target := range targets {
		workers.Add(1)
		go func() {
			defer workers.Done()
			results[i] = ensureFirewallHost(ctx, snapshot, tencent, target)
		}()
	}
	workers.Wait()
	for _, result := range results {
		if result.err != nil {
			return summary, result.err
		}
		summary.Rules += result.created + result.alreadyOpen
		summary.Created += result.created
		summary.AlreadyOpen += result.alreadyOpen
		summary.Skipped += result.skipped
	}
	if summary.Skipped > 0 {
		// A skipped target is not equivalent to an already-open rule. Keep the
		// command idempotent, but make partial cloud-account/region resolution
		// explicit to callers and initialization reports.
		summary.Status = "partial"
	}
	return summary, nil
}

type firewallHostResult struct {
	created, alreadyOpen, skipped int
	err                           error
}

func ensureFirewallHost(ctx context.Context, snapshot *setupSnapshot, tencent *cloudtencent.Client, target setupFirewallTarget) firewallHostResult {
	address, err := setupFirewallAddress(ctx, target.Host.Address)
	if err != nil {
		return firewallHostResult{err: fmt.Errorf("firewall %s: resolve address: %w", target.Host.Name, err)}
	}
	if !isPublicFirewallIP(address) {
		return firewallHostResult{skipped: 1}
	}
	result, err := tencent.EnsureFirewallRules(ctx, address, target.Rules)
	if err != nil {
		// The manifest home region need not be the region of every
		// configured host. Resolve the actual Tencent region before
		// falling back to a CVM security group or retrying Lighthouse.
		var fallbackErr error
		if result, fallbackErr = ensureFirewallRulesAtDiscoveredRegion(ctx, snapshot, address, target.Rules); fallbackErr != nil {
			fmt.Fprintf(os.Stderr, "firewall %s skipped: lighthouse=%v; discovered=%v\n", target.Host.Name, err, fallbackErr)
			return firewallHostResult{skipped: len(target.Rules)}
		}
	}
	return firewallHostResult{created: result.Created, alreadyOpen: result.AlreadyOpen}
}

// ensureFirewallRulesAtDiscoveredRegion handles hosts placed outside the
// manifest's home region. Lighthouse rules and CVM security-group rules both
// require the actual region in their signed request, so retrying with the
// home-region client can never succeed for those hosts.
func ensureFirewallRulesAtDiscoveredRegion(ctx context.Context, snapshot *setupSnapshot, address string, rules []cloudtencent.CreateFirewallRulesOptions) (cloudtencent.EnsureFirewallRulesResult, error) {
	network, err := cloudtencent.NewNetworkClient(cloudtencent.ClientOptions{
		SecretID: snapshot.Secrets.TencentCloud.SecretID, SecretKey: snapshot.Secrets.TencentCloud.SecretKey,
		Region: snapshot.Manifest.CloudRegion(),
	})
	if err != nil {
		return cloudtencent.EnsureFirewallRulesResult{}, err
	}
	lighthouse, err := cloudtencent.NewClient(cloudtencent.ClientOptions{
		SecretID: snapshot.Secrets.TencentCloud.SecretID, SecretKey: snapshot.Secrets.TencentCloud.SecretKey,
		Region: snapshot.Manifest.CloudRegion(),
	})
	if err != nil {
		return cloudtencent.EnsureFirewallRulesResult{}, err
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	instance, err := (tencenthost.TencentCloud{Network: network, Lighthouse: lighthouse}).LookupHost(
		lookupCtx, address, cloudtencent.ProbeRegions(snapshot.Manifest.CloudRegion()),
	)
	if err != nil {
		return cloudtencent.EnsureFirewallRulesResult{}, err
	}
	switch instance.Kind {
	case cloudtencent.KindLighthouse:
		return lighthouse.ForRegion(instance.Region).EnsureFirewallRules(ctx, address, rules)
	case cloudtencent.KindCVM:
		cvm, err := cloudtencent.NewCVMClient(cloudtencent.ClientOptions{
			SecretID: snapshot.Secrets.TencentCloud.SecretID, SecretKey: snapshot.Secrets.TencentCloud.SecretKey,
			Region: instance.Region,
		})
		if err != nil {
			return cloudtencent.EnsureFirewallRulesResult{}, err
		}
		return cvm.EnsureSecurityGroupRules(ctx, address, rules)
	default:
		return cloudtencent.EnsureFirewallRulesResult{}, fmt.Errorf("unsupported Tencent instance kind %q", instance.Kind)
	}
}

func setupFirewallAddress(ctx context.Context, address string) (string, error) {
	address = strings.TrimSpace(address)
	if ip := net.ParseIP(address); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), nil
		}
		return "", fmt.Errorf("IPv4 address is required")
	}
	return eventBusFirewallIP(ctx, address, net.DefaultResolver.LookupIP)
}

func setupFirewallTargets(manifest *topology.Config) ([]setupFirewallTarget, error) {
	byAddress := make(map[string]int)
	targets := make([]setupFirewallTarget, 0, len(manifest.Hosts()))
	add := func(host topology.Host, rules []cloudtencent.CreateFirewallRulesOptions) {
		// 只能出站的主机不接受入站连接，它的地址也不是可放行的公网地址；停用的主机只写登记，不碰它的防火墙；
		// 不是腾讯云的主机没有可调用的防火墙接口，由用户自己放行。
		if strings.TrimSpace(host.Address) == "" || len(rules) == 0 || host.Reachability == servicecatalog.ReachabilityOutbound || !host.Enabled || !host.IsTencent() {
			return
		}
		key := strings.ToLower(strings.TrimSpace(host.Address))
		if index, ok := byAddress[key]; ok {
			targets[index].Rules = appendUniqueFirewallRules(targets[index].Rules, rules...)
			return
		}
		byAddress[key] = len(targets)
		targets = append(targets, setupFirewallTarget{Host: host, Rules: append([]cloudtencent.CreateFirewallRulesOptions(nil), rules...)})
	}

	controlRules := setupControlFirewallRules()
	controlRules = appendUniqueFirewallRules(controlRules, setupRuntimeFirewallRules()...)
	add(manifest.ControlHost(), controlRules)
	// EventBus 端口只在 EventBus 所在的主机上放行（与控制机同机时由 add 按地址合并）。
	if setupconfigHostConfigured(manifest.EventBusHost()) {
		add(manifest.EventBusHost(), []cloudtencent.CreateFirewallRulesOptions{setupEventBusFirewallRule(manifest.EventBus.Port)})
	}

	if setupconfigHostConfigured(manifest.StorageHost()) {
		add(manifest.StorageHost(), []cloudtencent.CreateFirewallRulesOptions{{Protocol: "TCP", Ports: "11003", CidrBlock: "0.0.0.0/0", Action: "ACCEPT", Description: "MooX remote Storage native gateway"}})
	}
	if setupconfigHostConfigured(manifest.HostByID(manifest.ComponentHost("storage-view"))) {
		add(manifest.HostByID(manifest.ComponentHost("storage-view")), []cloudtencent.CreateFirewallRulesOptions{{Protocol: "TCP", Ports: "11003", CidrBlock: "0.0.0.0/0", Action: "ACCEPT", Description: "MooX remote Storage native gateway"}})
	}
	// 每台启用且可直达的主机都运行主机级网关（host-gateway 监听 11003），包括仅部署行情流（egress-proxy / collector-stream）、
	// 直连云端因子机或新增待排布组件的主机；业务服务端口（如 Trade 的 11200）只听本机，经主机网关 11003 进入，不放行。
	for _, host := range manifest.Hosts() {
		if setupconfigHostConfigured(host) {
			add(host, setupRuntimeFirewallRules())
		}
	}
	// 公网地域的 SCF 函数经公网连 entry_host 的外部入口（11004），为这些入口主机对公网放行 11004；
	// VPC 地域的函数经私网连入口主机：只对私网网段放行 11004，不依赖安全组默认是否放通内网（全新账号的默认安全组不一定放通）。
	// 私网网段写三段 RFC 1918 地址而不是具体 VPC 网段：腾讯云 VPC 只能建在这三段里，配置里也没有 VPC 网段，私网地址从公网又到不了。
	if manifest.SCFEnabled() {
		regions := make([]string, 0, len(manifest.SCFPlan.Regions))
		for region := range manifest.SCFPlan.Regions {
			regions = append(regions, region)
		}
		sort.Strings(regions)
		for _, region := range regions {
			netCfg := manifest.SCFPlan.Regions[region]
			host := manifest.HostByID(netCfg.EntryHost)
			if !setupconfigHostConfigured(host) || !host.ExternalEntry {
				continue
			}
			port := strconv.Itoa(servicecatalog.HostGatewayExternalPort)
			if strings.EqualFold(strings.TrimSpace(netCfg.Network), topology.SCFNetworkPublic) {
				add(host, []cloudtencent.CreateFirewallRulesOptions{
					{Protocol: "TCP", Ports: port, CidrBlock: "0.0.0.0/0", Action: "ACCEPT", Description: "MooX external entry gateway"},
				})
				continue
			}
			rules := make([]cloudtencent.CreateFirewallRulesOptions, 0, len(privateNetworkCIDRs))
			for _, cidr := range privateNetworkCIDRs {
				rules = append(rules, cloudtencent.CreateFirewallRulesOptions{Protocol: "TCP", Ports: port, CidrBlock: cidr, Action: "ACCEPT", Description: "MooX external entry gateway (VPC)"})
			}
			add(host, rules)
		}
	}
	return targets, nil
}

// privateNetworkCIDRs 是 VPC 地域入口主机放行 11004 的来源网段（RFC 1918 三段私网地址）。
var privateNetworkCIDRs = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

func setupconfigHostConfigured(host topology.Host) bool {
	return strings.TrimSpace(host.Name) != "" && strings.TrimSpace(host.Address) != ""
}

func appendUniqueFirewallRules(dst []cloudtencent.CreateFirewallRulesOptions, rules ...cloudtencent.CreateFirewallRulesOptions) []cloudtencent.CreateFirewallRulesOptions {
	for _, rule := range rules {
		duplicate := false
		for _, existing := range dst {
			if strings.EqualFold(existing.Protocol, rule.Protocol) && existing.Ports == rule.Ports && existing.CidrBlock == rule.CidrBlock && strings.EqualFold(existing.Action, rule.Action) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dst = append(dst, rule)
		}
	}
	return dst
}
