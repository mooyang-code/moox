package client

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/servicecatalog"
)

// registryPageSize 是读登记时每页的条数（Admin 单页上限 100）。
const registryPageSize = 100

// Registry 是 Admin 里现有的主机与部署登记。
type Registry struct {
	Hosts       []*pb.DeploymentHost
	Deployments []*pb.ComponentDeployment
}

// Registry 只读取回全部主机与部署登记。
func (c *Client) Registry(ctx context.Context) (*Registry, error) {
	registry := &Registry{}
	for page := uint32(1); ; page++ {
		response := &pb.ListDeploymentHostsRsp{}
		if err := c.invoke(ctx, "trpc.moox.ops.SysDeploy", "ListHosts", &pb.ListDeploymentHostsReq{Page: &pb.Page{Page: page, Size: registryPageSize}}, response); err != nil {
			return nil, err
		}
		if err := checkRetInfo("ListHosts", response.GetRetInfo()); err != nil {
			return nil, err
		}
		registry.Hosts = append(registry.Hosts, response.GetHosts()...)
		if len(response.GetHosts()) < registryPageSize {
			break
		}
	}
	for page := uint32(1); ; page++ {
		response := &pb.ListDeploymentsRsp{}
		if err := c.invoke(ctx, "trpc.moox.ops.SysDeploy", "ListDeployments", &pb.ListDeploymentsReq{Page: &pb.Page{Page: page, Size: registryPageSize}}, response); err != nil {
			return nil, err
		}
		if err := checkRetInfo("ListDeployments", response.GetRetInfo()); err != nil {
			return nil, err
		}
		registry.Deployments = append(registry.Deployments, response.GetDeployments()...)
		if len(response.GetDeployments()) < registryPageSize {
			break
		}
	}
	return registry, nil
}

// RegistryDiff 是用 moox.toml 覆盖登记会带来的变化。
type RegistryDiff struct {
	// Changes 每条描述一处变化。
	Changes []string
	// CertificateHosts 是已登记、但地址或可达方式要变的主机：它们的主机证书要重新部署才会重签。
	CertificateHosts []string
}

// DiffRegistry 比较 moox.toml 的声明与线上登记。主机级组件由 Admin 自动补上，不参与比较；
// SSH 凭据不外传，无法比较。
func DiffRegistry(declared *pb.SyncTopologyReq, registry *Registry, catalog servicecatalog.Catalog) RegistryDiff {
	var diff RegistryDiff
	current := map[string]*pb.DeploymentHost{}
	for _, host := range registry.Hosts {
		current[host.GetHostId()] = host
	}
	deployed := map[string]map[string]bool{} // 主机 → 组件 → 是否启用
	for _, item := range registry.Deployments {
		if component, ok := catalog.Component(item.GetComponentId()); ok && component.Scope == servicecatalog.ScopeHost {
			continue
		}
		if deployed[item.GetHostId()] == nil {
			deployed[item.GetHostId()] = map[string]bool{}
		}
		deployed[item.GetHostId()][item.GetComponentId()] = item.GetStatus() == servicecatalog.Enabled
	}
	add := func(format string, args ...any) { diff.Changes = append(diff.Changes, fmt.Sprintf(format, args...)) }
	seen := map[string]bool{}
	for _, next := range declared.GetHosts() {
		id := next.GetHostId()
		seen[id] = true
		old, ok := current[id]
		if !ok {
			add("新增主机 %s（%s）", id, next.GetAddress())
			continue
		}
		reachability, _ := servicecatalog.ParseReachability(next.GetReachability())
		reissue := false
		for _, field := range []struct {
			name, before, after string
			certificate         bool
		}{
			{"公网地址", old.GetAddress(), next.GetAddress(), true},
			{"私网地址", old.GetPrivateAddress(), next.GetPrivateAddress(), true},
			{"可达方式", old.GetReachability(), servicecatalog.ReachabilityName(reachability), true},
			{"中文名", old.GetLabel(), next.GetLabel(), false},
			{"地域", old.GetRegion(), next.GetRegion(), false},
			{"启用", fmt.Sprint(old.GetStatus() == servicecatalog.Enabled), fmt.Sprint(next.GetEnabled()), false},
			{"外部入口", fmt.Sprint(old.GetExternalEntry()), fmt.Sprint(next.GetExternalEntry()), false},
			{"SSH 端口", fmt.Sprint(old.GetSshPort()), fmt.Sprint(next.GetSshPort()), false},
			{"SSH 用户", old.GetSshUser(), strings.TrimSpace(next.GetSshUser()), false},
		} {
			if field.before == field.after {
				continue
			}
			add("主机 %s 的%s：%q → %q", id, field.name, field.before, field.after)
			reissue = reissue || field.certificate
		}
		if reissue {
			diff.CertificateHosts = append(diff.CertificateHosts, id)
		}
		wanted := map[string]bool{}
		for _, component := range next.GetComponentIds() {
			wanted[component] = !slices.Contains(next.GetDisabledComponentIds(), component)
		}
		for _, component := range slices.Sorted(maps.Keys(wanted)) {
			enabled, exists := deployed[id][component]
			switch {
			case !exists:
				add("主机 %s 新增组件 %s", id, component)
			case enabled != wanted[component]:
				add("主机 %s 的组件 %s 启用：%t → %t", id, component, enabled, wanted[component])
			}
		}
		for _, component := range slices.Sorted(maps.Keys(deployed[id])) {
			if _, ok := wanted[component]; !ok {
				add("主机 %s 删除组件 %s", id, component)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(current)) {
		if !seen[id] {
			add("删除主机 %s（%s）", id, current[id].GetAddress())
		}
	}
	return diff
}
