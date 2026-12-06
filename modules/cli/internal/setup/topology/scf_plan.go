package topology

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/tencentenv"
)

// SCFPlan 描述 SCF 定时触发采集（Timer 模式）：哪些空间、哪些市场在哪些地域运行，以及这些地域的函数网络。
// 部署据此渲染 Collector 的 scf_regions / scf_markets / scf_plan 配置；函数本身（数量、标的分配、定时器）
// 由 Collector 的对账协程按任务与标签成员自动创建和维护。
type SCFPlan struct {
	Enabled bool `toml:"enabled"`
	// CloudAccount 是 SCF 与 COS 使用的云账号。
	CloudAccount SCFCloudAccountConfig `toml:"cloud_account"`
	// PackageName 是全局代码包名称，默认 moox-collector-plan；各空间共享同一个二进制。
	PackageName string `toml:"package_name"`
	// MemoryMB 是每个函数的内存，默认 128。
	MemoryMB int `toml:"memory_mb"`
	// SymbolsPerFunction 是每个函数负责的标的数，默认 50；按空间可覆盖。
	SymbolsPerFunction int `toml:"symbols_per_function"`
	// BackfillReservedConcurrency 是补采函数的最大并发实例数（平台的函数级预留并发），默认 5；
	// 补齐与补缺口共用，历史补齐的并发是 地域数 ×（它 − 1），留 1 个给实时缺口的补采；要补得更快可以调到 10，前提是账号的预留并发总额够用。
	BackfillReservedConcurrency int `toml:"backfill_reserved_concurrency"`
	// Regions 是函数所在地域的网络。vpc 方式（默认）要求地域内有一台标了 external_entry、配置了 private_address 的主机；
	// public 方式用于没有 MooX 主机的地域，函数不绑 VPC，经公网连 entry_host 的外部入口。
	// 没被任何市场使用的地域也照样渲染：撤掉地域时，退役函数在计划推进期间还要用到它的网络与入口。
	Regions map[string]SCFPlanRegion `toml:"regions"`
	Spaces  []SCFPlanSpace           `toml:"spaces"`
}

// SCFCloudAccountConfig 是 [scf_plan.cloud_account]：全系统唯一的一份云配置，credential_secret_id 引用管理台里的腾讯云密钥。
// 它整块渲染进 Collector 的 scf_plan.cloud_account，Collector 不再入库登记云账号。
type SCFCloudAccountConfig struct {
	AccountID          string `toml:"account_id"`
	CredentialSecretID string `toml:"credential_secret_id"`
	COSRegion          string `toml:"cos_region"`
	COSBucket          string `toml:"cos_bucket"`
}

// SCFPlanRegion 是某个地域的函数网络。
type SCFPlanRegion struct {
	// Network 是函数访问外部入口的方式：vpc（默认）经同地域入口主机的私网；public 不绑 VPC，经公网连 entry_host。
	// 按地域生效，各空间共用。
	Network  string `toml:"network"`
	VPCID    string `toml:"vpc_id"`
	SubnetID string `toml:"subnet_id"`
	// EntryHost 指定函数入口用哪台主机的外部入口。vpc 方式下同地域只有一台有私网地址的入口主机时可省略；
	// public 方式必填，主机可以在任何地域，用它的公网地址。
	EntryHost string `toml:"entry_host"`
}

// SCF 函数访问外部入口的两种方式。
const (
	SCFNetworkVPC    = "vpc"
	SCFNetworkPublic = "public"
)

// SCFPlanSpace 是参与 Timer 采集的一个空间。
type SCFPlanSpace struct {
	SpaceID string `toml:"space_id"`
	// Markets 是市场（spot、swap、equity……）到运行地域的映射。
	Markets            map[string][]string `toml:"markets"`
	SymbolsPerFunction int                 `toml:"symbols_per_function"`
	// BackfillRegion 是补采函数所在的地域，不写时用各市场的第一个地域。写了要在 [scf_plan.regions] 里配好它的网络。
	BackfillRegion string `toml:"backfill_region"`
}

const (
	// DefaultSCFPackageName 是各空间共享的默认 SCF 代码包名称。
	DefaultSCFPackageName            = "moox-collector-plan"
	defaultSCFPlanMemoryMB           = 128
	defaultSCFPlanSymbolsPerFunction = 50
)

var scfPlanNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// SCFEnabled 表示是否启用 SCF 采集。
func (c *Config) SCFEnabled() bool { return c.SCFPlan.Enabled }

// Normalize 去掉首尾空白、小写化地域与空间，并补上缺省的代码包名、命名空间、内存与每函数标的数。
func (p *SCFPlan) Normalize() {
	p.CloudAccount.AccountID = strings.TrimSpace(p.CloudAccount.AccountID)
	p.CloudAccount.CredentialSecretID = strings.TrimSpace(p.CloudAccount.CredentialSecretID)
	p.CloudAccount.COSRegion = strings.TrimSpace(p.CloudAccount.COSRegion)
	p.CloudAccount.COSBucket = strings.TrimSpace(p.CloudAccount.COSBucket)
	p.PackageName = strings.TrimSpace(p.PackageName)
	if p.PackageName == "" {
		p.PackageName = DefaultSCFPackageName
	}
	regions := make(map[string]SCFPlanRegion, len(p.Regions))
	for name, region := range p.Regions {
		region.VPCID, region.SubnetID = strings.TrimSpace(region.VPCID), strings.TrimSpace(region.SubnetID)
		region.EntryHost = strings.TrimSpace(region.EntryHost)
		region.Network = strings.ToLower(strings.TrimSpace(region.Network))
		if region.Network == "" {
			region.Network = SCFNetworkVPC
		}
		regions[strings.ToLower(strings.TrimSpace(name))] = region
	}
	p.Regions = regions
	for i := range p.Spaces {
		space := &p.Spaces[i]
		space.SpaceID = strings.ToLower(strings.TrimSpace(space.SpaceID))
		markets := make(map[string][]string, len(space.Markets))
		for market, list := range space.Markets {
			normalized := make([]string, 0, len(list))
			for _, region := range list {
				normalized = append(normalized, strings.ToLower(strings.TrimSpace(region)))
			}
			markets[strings.ToLower(strings.TrimSpace(market))] = normalized
		}
		space.Markets = markets
		space.BackfillRegion = strings.ToLower(strings.TrimSpace(space.BackfillRegion))
	}
	if p.MemoryMB == 0 {
		p.MemoryMB = defaultSCFPlanMemoryMB
	}
	if p.SymbolsPerFunction == 0 {
		p.SymbolsPerFunction = defaultSCFPlanSymbolsPerFunction
	}
}

// 预留并发按函数、地域各占账号的预留并发总额，上限取平台函数级预留并发的合理范围。
const maxBackfillReservedConcurrency = 100

// CheckSCFPlan 规整并校验 [scf_plan]；用到的地域要有网络和一台可用的入口主机。
func (c *Config) CheckSCFPlan() error {
	plan := &c.SCFPlan
	plan.Normalize()
	if !plan.Enabled {
		return nil
	}
	account := plan.CloudAccount
	if account.AccountID == "" || account.CredentialSecretID == "" || account.COSRegion == "" || account.COSBucket == "" {
		return fmt.Errorf("config_invalid: 启用 scf_plan 要在 scf_plan.cloud_account 里填 account_id、credential_secret_id、cos_region 与 cos_bucket")
	}
	if !tencentenv.IsSCFRegion(account.COSRegion) {
		return fmt.Errorf("config_invalid: scf_plan.cloud_account.cos_region %q 不是支持的地域", account.COSRegion)
	}
	if plan.BackfillReservedConcurrency < 0 || plan.BackfillReservedConcurrency > maxBackfillReservedConcurrency {
		return fmt.Errorf("config_invalid: scf_plan.backfill_reserved_concurrency 要在 0 到 %d 之间", maxBackfillReservedConcurrency)
	}
	if plan.MemoryMB < 64 || plan.MemoryMB > 3072 {
		return fmt.Errorf("config_invalid: scf_plan.memory_mb 要在 64 到 3072 之间")
	}
	if plan.SymbolsPerFunction < 1 || plan.SymbolsPerFunction > 200 {
		return fmt.Errorf("config_invalid: scf_plan.symbols_per_function 要在 1 到 200 之间")
	}
	if len(plan.Spaces) == 0 {
		return fmt.Errorf("config_invalid: 启用 scf_plan 时 scf_plan.spaces 不能为空")
	}
	seen := map[string]struct{}{}
	used := map[string]struct{}{}
	for i := range plan.Spaces {
		space := &plan.Spaces[i]
		path := fmt.Sprintf("scf_plan.spaces[%d]", i)
		if !scfPlanNamePattern.MatchString(space.SpaceID) {
			return fmt.Errorf("config_invalid: %s.space_id 要以小写字母开头，只含小写字母、数字、下划线与连字符，最长 32 个字符", path)
		}
		if _, dup := seen[space.SpaceID]; dup {
			return fmt.Errorf("config_invalid: %s.space_id %q 重复", path, space.SpaceID)
		}
		seen[space.SpaceID] = struct{}{}
		if space.SymbolsPerFunction < 0 || space.SymbolsPerFunction > 200 {
			return fmt.Errorf("config_invalid: %s.symbols_per_function 要在 0 到 200 之间", path)
		}
		if len(space.Markets) == 0 {
			return fmt.Errorf("config_invalid: %s.markets 不能为空", path)
		}
		if space.BackfillRegion != "" {
			if !tencentenv.IsSCFRegion(space.BackfillRegion) {
				return fmt.Errorf("config_invalid: %s.backfill_region %q 不是支持的地域", path, space.BackfillRegion)
			}
			used[space.BackfillRegion] = struct{}{}
		}
		for market, regions := range space.Markets {
			if !scfPlanNamePattern.MatchString(market) || len(regions) == 0 {
				return fmt.Errorf("config_invalid: %s.markets.%s 的市场名要小写，且至少配一个地域", path, market)
			}
			for _, region := range regions {
				if !tencentenv.IsSCFRegion(region) {
					return fmt.Errorf("config_invalid: %s.markets.%s 的地域 %q 不是支持的地域", path, market, region)
				}
				used[region] = struct{}{}
			}
		}
	}
	for region := range used {
		if _, ok := plan.Regions[region]; !ok {
			return fmt.Errorf("config_invalid: 缺少 scf_plan.regions.%s：空间用到的每个地域都要配网络", region)
		}
	}
	for region, network := range plan.Regions {
		if !tencentenv.IsSCFRegion(region) {
			return fmt.Errorf("config_invalid: scf_plan.regions.%s 不是支持的地域", region)
		}
		switch network.Network {
		case SCFNetworkVPC:
			if network.VPCID == "" || network.SubnetID == "" {
				return fmt.Errorf("config_invalid: scf_plan.regions.%s 要填 vpc_id 与 subnet_id（函数在这个地域的 VPC 里运行）；地域里没有 MooX 主机时用 network = \"public\"", region)
			}
		case SCFNetworkPublic:
			if network.VPCID != "" || network.SubnetID != "" {
				return fmt.Errorf("config_invalid: scf_plan.regions.%s 用 network = \"public\" 时不能填 vpc_id 或 subnet_id", region)
			}
			if network.EntryHost == "" {
				return fmt.Errorf("config_invalid: scf_plan.regions.%s 用 network = \"public\" 时要填 entry_host（经公网访问的外部入口主机）", region)
			}
		default:
			return fmt.Errorf("config_invalid: scf_plan.regions.%s.network 只能是 \"vpc\" 或 \"public\"", region)
		}
		if _, _, err := c.SCFPlanEntry(region); err != nil {
			return err
		}
	}
	return nil
}

// SCFPlanEntry 返回某地域 SCF 函数用的外部入口地址与主机 ID。
// vpc 方式：该地域内标了 external_entry、配置了私网地址的主机的私网地址；函数在地域的 VPC 里运行，只能用私网访问，
// 同地域有多台候选时必须用 scf_plan.regions.<region>.entry_host 指定。
// public 方式：entry_host 的公网地址（任何地域）；入口主机的安全组要对公网放行外部入口端口。
func (c *Config) SCFPlanEntry(region string) (address, host string, err error) {
	region = strings.ToLower(strings.TrimSpace(region))
	if network := c.SCFPlan.Regions[region]; network.Network == SCFNetworkPublic {
		return c.scfPlanPublicEntry(region, network.EntryHost)
	}
	var inRegion, usable []Host
	for _, host := range c.Hosts() {
		if host.Region != region || !host.ExternalEntry {
			continue
		}
		inRegion = append(inRegion, host)
		if host.PrivateAddress != "" {
			usable = append(usable, host)
		}
	}
	if len(inRegion) == 0 {
		return "", "", fmt.Errorf("config_invalid: scf_plan 的地域 %s 里要有一台 external_entry = true 的主机（hosts.<id>.region）", region)
	}
	var chosen Host
	if want := c.SCFPlan.Regions[region].EntryHost; want != "" {
		for _, host := range inRegion {
			if host.Name == want {
				chosen = host
			}
		}
		if chosen.Name == "" {
			return "", "", fmt.Errorf("config_invalid: scf_plan.regions.%s.entry_host %q 不是这个地域里的外部入口主机", region, want)
		}
	} else {
		switch len(usable) {
		case 1:
			chosen = usable[0]
		case 0:
			return "", "", fmt.Errorf("config_invalid: 要填 hosts.%s.private_address：%s 的 scf_plan 函数经 VPC 私网访问外部入口", inRegion[0].Name, region)
		default:
			names := make([]string, 0, len(usable))
			for _, host := range usable {
				names = append(names, host.Name)
			}
			return "", "", fmt.Errorf("config_invalid: scf_plan 的地域 %s 有多台配了私网地址的外部入口主机（%s），要用 scf_plan.regions.%s.entry_host 指定一台", region, strings.Join(names, ", "), region)
		}
	}
	if chosen.PrivateAddress == "" {
		return "", "", fmt.Errorf("config_invalid: 要填 hosts.%s.private_address：%s 的 scf_plan 函数经 VPC 私网访问外部入口", chosen.Name, region)
	}
	return net.JoinHostPort(chosen.PrivateAddress, strconv.Itoa(servicecatalog.HostGatewayExternalPort)), chosen.Name, nil
}

// scfPlanPublicEntry 返回 public 方式地域的入口：entry_host 的公网地址加外部入口端口。
func (c *Config) scfPlanPublicEntry(region, want string) (string, string, error) {
	for _, host := range c.Hosts() {
		if host.Name != want {
			continue
		}
		if !host.ExternalEntry {
			return "", "", fmt.Errorf("config_invalid: scf_plan.regions.%s.entry_host %q 不是外部入口主机（要 hosts.%s.external_entry = true）", region, want, want)
		}
		if host.Address == "" {
			return "", "", fmt.Errorf("config_invalid: 要填 hosts.%s.address：%s 的 scf_plan 函数经公网访问它的外部入口", want, region)
		}
		return net.JoinHostPort(host.Address, strconv.Itoa(servicecatalog.HostGatewayExternalPort)), host.Name, nil
	}
	return "", "", fmt.Errorf("config_invalid: scf_plan.regions.%s.entry_host %q 不是已配置的主机", region, want)
}

// SCFPlanConfiguredRegions 返回 [scf_plan.regions] 里配置的全部地域（排序），含没被市场使用的地域。
func (c *Config) SCFPlanConfiguredRegions() []string {
	names := make([]string, 0, len(c.SCFPlan.Regions))
	for name := range c.SCFPlan.Regions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
