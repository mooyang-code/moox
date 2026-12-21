package configinit

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/tencentenv"
)

// Request 是录入页提交的内容。其中的密码和密钥只用来渲染 moox.secrets.toml，不写日志、不回显、不出现在错误信息里。
type Request struct {
	// Mode 是部署模式：空或 standard 是标准部署，express 是极速体验（一台机器、不要腾讯云密钥）。
	Mode  string `json:"mode"`
	Admin struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"admin"`
	Tencent Keys `json:"tencent"`
	// Notification 是可选的初始告警渠道；WebhookURL 为空表示不配，装完再到管理台添加。
	Notification Notification `json:"notification"`
	// Servers 按用途收集服务器；交易服务器和因子机可选（nil 表示不配置）。
	Servers struct {
		Storage *Server    `json:"storage"`
		Control *Server    `json:"control"`
		Trading *Server    `json:"trading"`
		Factor  *SSHTarget `json:"factor"`
		// Single 是极速体验的那一台机器。
		Single *SSHTarget `json:"single"`
	} `json:"servers"`
	// Spaces 是极速体验勾选的市场空间（不是秘密，随结果交回，由 Agent 带到 setup install --space-id）。
	Spaces []string `json:"spaces"`

	// 以下由 normalize 算出，供渲染使用。
	hosts  []Host
	region string
	// appID 是密钥所属账号的 AppId，渲染 A 股云函数（SCF）的代码包桶名用。
	appID string
}

// Notification 是录入页「告警渠道」一步填写的内容。机器人地址带令牌，只渲染进加密的 moox.secrets.toml，
// 不写日志、不回显、不出现在错误信息里；用途固定为全部，之后在管理台调整。
type Notification struct {
	ChannelType string `json:"channel_type"`
	WebhookURL  string `json:"webhook_url"`
	Secret      string `json:"secret"`
}

// Server 是一台腾讯云服务器的填写内容；地域等信息由公网 IP 识别得到，不让用户填。
type Server struct {
	// SharedWith 不为空时表示与该角色共用同一台服务器（只有管理台服务器可以），其余字段忽略。
	SharedWith string `json:"shared_with"`
	SSHTarget
}

// Host 是渲染进 moox.toml 的一台主机。
type Host struct {
	ID string
	// Label 为空时用主机 ID 对应的默认中文名。
	Label    string
	Address  string
	Region   string
	Provider string
	SSHPort  int
	SSHUser  string
	// Outbound 为 true 表示只能出站（因子机），经 control 网关的反向连接中转。
	Outbound bool
	// ExternalEntry 为 true 表示这台主机的网关开外部入口（11004）。
	ExternalEntry bool
	Components    []string
	// 以下是识别到的私有网络，只有云函数的 VPC 入口主机用到：股票云函数在它的 VPC 里经私网地址访问它的外部入口。
	PrivateAddress string
	VpcID          string
	SubnetID       string
	// renderPrivateAddress 由 renderSCFPlan 决定：只给 VPC 地域的入口主机（A 股、美股入口与交易机入口）写 private_address。
	renderPrivateAddress bool
}

// Environment 是换算拓扑时要用的外部能力：识别腾讯云服务器、确认免密登录、检测因子机。
type Environment struct {
	Verify func(ctx context.Context, keys Keys) (Account, error)
	Lookup func(ctx context.Context, keys Keys, address string) (Instance, error)
	Login  func(ctx context.Context, target SSHTarget) (LoginReport, error)
	Probe  func(ctx context.Context, target SSHTarget) (ProbeReport, error)
	// Express 检测一体机的拦截项与建议配置（不测行情源），极速体验提交时用。
	Express func(ctx context.Context, target SSHTarget) (ExpressReport, error)
}

// requireLogin 确认这台服务器已经能用 MooX 密钥免密登录。
func (env Environment) requireLogin(ctx context.Context, title string, target SSHTarget) error {
	report, err := env.Login(ctx, target)
	if err != nil {
		return fmt.Errorf("%s：%w", title, err)
	}
	if !report.Ready {
		return fmt.Errorf("%s还不能免密登录，请回到「免密登录」一步完成授权", title)
	}
	return nil
}

const maxFieldBytes = 512

// normalize 检查填写内容，并借助 env 把服务器换算成主机与组件部署；格式与拓扑的语义校验交给 topology.Parse。
// 秘密字段原样保留（密码里的空格是有意义的），只拒绝控制字符与超长。
func (r *Request) normalize(ctx context.Context, env Environment) error {
	r.Admin.Username = strings.TrimSpace(r.Admin.Username)
	for _, field := range []struct {
		name, value string
		required    bool
	}{
		{"管理员用户名", r.Admin.Username, true}, {"管理员密码", r.Admin.Password, true},
	} {
		if err := checkText(field.name, field.value, field.required); err != nil {
			return err
		}
	}
	if err := r.Notification.normalize(); err != nil {
		return err
	}
	switch r.Mode {
	case "", ModeStandard:
		r.Mode = ModeStandard
		r.Spaces = nil
	case ModeExpress:
		return r.normalizeExpress(ctx, env)
	default:
		return fmt.Errorf("不认识的部署模式 %q", r.Mode)
	}
	keys, err := r.Tencent.normalize()
	if err != nil {
		return err
	}
	r.Tencent = keys
	account, err := env.Verify(ctx, keys)
	if err != nil {
		return err
	}
	r.appID = account.AppID
	return r.buildTopology(ctx, env)
}

// normalizeExpress 处理极速体验：不用腾讯云（不识别服务器、不生成云函数计划），只换算那一台机器和勾选的市场。
func (r *Request) normalizeExpress(ctx context.Context, env Environment) error {
	r.Tencent, r.appID, r.region = Keys{}, "", ""
	spaces, err := normalizeSpaces(r.Spaces)
	if err != nil {
		return err
	}
	r.Spaces = spaces
	host, err := r.expressHost(ctx, env)
	if err != nil {
		return err
	}
	r.hosts = []Host{host}
	return nil
}

// normalize 规整并校验初始告警渠道；没填地址就当没配。
func (n *Notification) normalize() error {
	checked := topology.Notification{ChannelType: n.ChannelType, WebhookURL: n.WebhookURL, Secret: n.Secret}
	if err := checked.Validate(); err != nil {
		return fmt.Errorf("告警渠道：%s", strings.TrimPrefix(err.Error(), "config_invalid: "))
	}
	n.ChannelType, n.WebhookURL, n.Secret = checked.ChannelType, checked.WebhookURL, checked.Secret
	return nil
}

// buildTopology 把各类服务器换算成部署主机（含组件部署）。
func (r *Request) buildTopology(ctx context.Context, env Environment) error {
	roles, err := loadRoles()
	if err != nil {
		return err
	}
	catalog, err := servicecatalog.LoadEmbedded()
	if err != nil {
		return err
	}
	r.hosts, r.region = nil, ""
	byRole := map[string]int{}
	var titles []string // 与 hosts 一一对应，用于错误提示
	for _, item := range []struct {
		key    string
		server *Server
	}{{RoleStorage, r.Servers.Storage}, {RoleTrading, r.Servers.Trading}, {RoleControl, r.Servers.Control}} {
		role := roleByKey(roles, item.key)
		if item.server == nil {
			if role.Optional {
				continue
			}
			return fmt.Errorf("请填写%s", role.Title)
		}
		if shared := item.server.SharedWith; shared != "" {
			if !canShare(role, shared) {
				return fmt.Errorf("%s不能和 %q 共用", role.Title, shared)
			}
			index, ok := byRole[shared]
			if !ok {
				return fmt.Errorf("%s选择了和%s共用，但没有配置%s", role.Title, roleByKey(roles, shared).Title, roleByKey(roles, shared).Title)
			}
			target := &r.hosts[index]
			target.Components = append(target.Components, role.components...)
			target.ExternalEntry = target.ExternalEntry || role.externalEntry
			continue
		}
		host, err := item.server.host(ctx, env, r.Tencent, role, catalog)
		if err != nil {
			return err
		}
		byRole[item.key] = len(r.hosts)
		r.hosts = append(r.hosts, host)
		titles = append(titles, role.Title)
	}
	// 管理台单独部署时排到最前面，生成的文件与示例模板的顺序一致。
	if i, ok := byRole[RoleControl]; ok && i > 0 {
		r.hosts = append(append([]Host{r.hosts[i]}, r.hosts[:i]...), r.hosts[i+1:]...)
		titles = append(append([]string{titles[i]}, titles[:i]...), titles[i+1:]...)
	}
	// 腾讯云的默认地域取管理台所在的地域。
	for _, host := range r.hosts {
		if slices.Contains(host.Components, "admin") {
			r.region = host.Region
		}
	}
	if r.Servers.Factor != nil {
		role := roleByKey(roles, RoleFactor)
		factor, err := r.factorHost(ctx, env, role, catalog)
		if err != nil {
			return err
		}
		r.hosts = append(r.hosts, factor)
		titles = append(titles, role.Title)
	}
	addresses := map[string]string{}
	for i, host := range r.hosts {
		if other, ok := addresses[host.Address]; ok {
			if other == roleByKey(roles, RoleControl).Title || titles[i] == roleByKey(roles, RoleControl).Title {
				return fmt.Errorf("%s和%s的 IP 相同；如果是同一台服务器，请在管理台服务器里选择共用", other, titles[i])
			}
			return fmt.Errorf("%s和%s的 IP 相同，这两类服务器需要分开", other, titles[i])
		}
		addresses[host.Address] = titles[i]
	}
	// 交易机上的 collector-stream、出口代理要直连币安、OKX（topology.Parse 也会拦，这里先给出页面能看懂的说明）。
	trading := roleByKey(roles, RoleTrading)
	for _, host := range r.hosts {
		if host.ID == trading.hostID && tencentenv.IsMainlandRegion(host.Region) {
			return fmt.Errorf("%s要直连币安、OKX，必须放在中国大陆以外（建议中国香港）；这台服务器在%s", trading.Title, tencentenv.RegionName(host.Region))
		}
	}
	return nil
}

func canShare(role Role, with string) bool {
	for _, option := range role.Share {
		if option.Value != "" && option.Value == with {
			return true
		}
	}
	return false
}

// host 校验一台腾讯云服务器的填写内容，用公网 IP 识别它，并换算成带组件部署的主机。
func (s *Server) host(ctx context.Context, env Environment, keys Keys, role Role, catalog servicecatalog.Catalog) (Host, error) {
	target, err := s.SSHTarget.normalize(role.Title)
	if err != nil {
		return Host{}, err
	}
	s.SSHTarget = target
	for _, id := range role.components {
		if component, ok := catalog.Component(id); !ok || component.Scope == servicecatalog.ScopeHost {
			return Host{}, fmt.Errorf("%s的组件 %q 不在服务目录里，请同步模板", role.Title, id)
		}
	}
	instance, err := env.Lookup(ctx, keys, s.Address)
	if err != nil {
		return Host{}, fmt.Errorf("%s：%w", role.Title, err)
	}
	if err := env.requireLogin(ctx, role.Title, target); err != nil {
		return Host{}, err
	}
	return Host{
		ID: role.hostID, Address: s.Address, Region: instance.Region, Provider: "tencent",
		SSHPort: target.SSHPort, SSHUser: target.SSHUser, Components: append([]string(nil), role.components...),
		ExternalEntry: role.externalEntry, PrivateAddress: instance.PrivateIP, VpcID: instance.VpcID, SubnetID: instance.SubnetID,
	}, nil
}

// factorHost 检测因子机并换算成只能出站的部署主机，部署 factor-engine 与 archive-worker。
func (r *Request) factorHost(ctx context.Context, env Environment, role Role, catalog servicecatalog.Catalog) (Host, error) {
	target, err := r.Servers.Factor.normalize(role.Title)
	if err != nil {
		return Host{}, err
	}
	for _, id := range role.components {
		if component, ok := catalog.Component(id); !ok || component.Scope == servicecatalog.ScopeHost {
			return Host{}, fmt.Errorf("%s的组件 %q 不在服务目录里，请同步模板", role.Title, id)
		}
	}
	if err := env.requireLogin(ctx, role.Title, target); err != nil {
		return Host{}, err
	}
	report, err := env.Probe(ctx, target)
	if err != nil {
		return Host{}, err
	}
	if !report.OK {
		for _, item := range report.Items {
			if item.Status == CheckFail {
				return Host{}, fmt.Errorf("%s环境检测没有通过：%s %s", role.Title, item.Name, item.Detail)
			}
		}
		return Host{}, fmt.Errorf("%s环境检测没有通过", role.Title)
	}
	return Host{
		ID: role.hostID, Address: target.Address, SSHPort: target.SSHPort, SSHUser: target.SSHUser,
		Outbound: true, Components: append([]string(nil), role.components...),
	}, nil
}

func sshPort(title string, port int) (int, error) {
	if port == 0 {
		return 22, nil
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s的 SSH 端口 %d 不合法", title, port)
	}
	return port, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// checkText 拒绝控制字符（包括换行）、非法 UTF-8 和超长，保证渲染进 TOML 的值不会破坏文件结构。
func checkText(name, value string, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("%s不能为空", name)
		}
		return nil
	}
	if len(value) > maxFieldBytes {
		return fmt.Errorf("%s超过 %d 字节", name, maxFieldBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s不是合法的 UTF-8 文本", name)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s含有控制字符或换行", name)
		}
	}
	return nil
}
