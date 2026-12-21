package configinit

import (
	"context"
	"errors"
	"sync"
)

// fakeCloud 按地址返回预置的实例；其余地址视为不在账号下。
type fakeCloud struct {
	mu        sync.Mutex
	instances map[string]Instance
	lookups   int
	// noAppID 模拟子用户没有 CAM 读权限、取不到 AppId。
	noAppID bool
}

func newFakeCloud() *fakeCloud {
	return &fakeCloud{instances: map[string]Instance{
		"198.51.100.10": {Kind: "lighthouse", KindName: "轻量应用服务器", Region: "ap-guangzhou", RegionName: "广州", ZoneName: "广州三区", Name: "control", CPU: 4, MemoryGB: 4, DiskGB: 40},
		"198.51.100.11": {Kind: "lighthouse", KindName: "轻量应用服务器", Region: "ap-nanjing", RegionName: "南京", ZoneName: "南京一区", Name: "storage", CPU: 4, MemoryGB: 16, DiskGB: 100},
		"198.51.100.12": {Kind: "cvm", KindName: "云服务器", Region: "ap-hongkong", RegionName: "中国香港", ZoneName: "香港二区", Name: "hk"},
	}}
}

func (f *fakeCloud) Verify(_ context.Context, keys Keys) (Account, error) {
	if keys.SecretKey == "wrong" {
		return Account{}, errors.New("AuthFailure.SignatureFailure")
	}
	if f.noAppID {
		return Account{AccountID: "100012345678"}, nil
	}
	return Account{AccountID: "100012345678", AppID: "1250000001"}, nil
}

func (f *fakeCloud) Lookup(_ context.Context, _ Keys, address string) (Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	instance, ok := f.instances[address]
	if !ok {
		return Instance{}, errNotInAccount
	}
	return instance, nil
}

func (f *fakeCloud) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

// fakeProber 模拟录入页的 SSH 操作：hostKey 不为空且还没 Trust 时要求先确认指纹；
// needKey 为 true 时，只有用正确的 password 执行过 Authorize 的服务器才能免密登录。
type fakeProber struct {
	mu         sync.Mutex
	report     ProbeReport
	err        error
	hostKey    string
	trusted    string
	needKey    bool
	password   string
	authorized map[string]bool
	targets    []SSHTarget
	reachErr   error
	resets     []string
	resetErr   error
	// express 是一体机检测的结果；没设时按全部通过、不带行情源。
	express *ExpressReport
	// expressSources 记下每次一体机检测是否测了行情源。
	expressSources []bool
}

func linuxReport() ProbeReport {
	return ProbeReport{OK: true, OS: "linux", Items: []CheckItem{{Name: "系统", Status: CheckOK, Detail: "Ubuntu 26.04"}}}
}

func (p *fakeProber) Reach(_ context.Context, target SSHTarget) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, target)
	if p.reachErr != nil {
		return "", p.reachErr
	}
	return "SSH-2.0-OpenSSH_9.6", nil
}

func (p *fakeProber) Reset(_ context.Context, target SSHTarget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resets = append(p.resets, target.Address)
	p.trusted = ""
	return p.resetErr
}

func (p *fakeProber) Login(_ context.Context, target SSHTarget) (LoginReport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hostKey != "" && p.trusted != p.hostKey {
		return LoginReport{HostKey: p.hostKey}, nil
	}
	return LoginReport{Ready: !p.needKey || p.authorized[target.Address]}, nil
}

func (p *fakeProber) Authorize(_ context.Context, target SSHTarget, password string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hostKey != "" && p.trusted != p.hostKey {
		return errors.New("请先确认主机指纹")
	}
	if password != p.password {
		return errors.New("用密码登录失败")
	}
	if p.authorized == nil {
		p.authorized = map[string]bool{}
	}
	p.authorized[target.Address] = true
	return nil
}

func (p *fakeProber) Probe(_ context.Context, target SSHTarget) (ProbeReport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, target)
	if p.err != nil {
		return ProbeReport{}, p.err
	}
	return p.report, nil
}

func (p *fakeProber) Express(_ context.Context, target SSHTarget, sources bool) (ExpressReport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, target)
	p.expressSources = append(p.expressSources, sources)
	if p.err != nil {
		return ExpressReport{}, p.err
	}
	if p.express != nil {
		return *p.express, nil
	}
	return ExpressReport{OK: true, Items: []CheckItem{{Name: "系统", Status: CheckOK, Detail: "Ubuntu 26.04 · x86_64"}}}, nil
}

func (p *fakeProber) Trust(_ context.Context, _ SSHTarget, fingerprint string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fingerprint != p.hostKey {
		return resettable("%s 现在给出的主机指纹和刚才确认的不一致", "fake-host")
	}
	p.trusted = fingerprint
	return nil
}

func testEnv(cloud Cloud, prober Prober) Environment {
	cache := newCloudCache(cloud)
	return Environment{
		Verify: cache.verify,
		Lookup: cache.lookup,
		Login:  prober.Login,
		Probe: func(ctx context.Context, target SSHTarget) (ProbeReport, error) {
			target, err := target.normalize("因子机")
			if err != nil {
				return ProbeReport{}, err
			}
			return prober.Probe(ctx, target)
		},
		Express: func(ctx context.Context, target SSHTarget) (ExpressReport, error) {
			return prober.Express(ctx, target, false)
		},
	}
}
