package configinit

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/browseropen"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/fsutil"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

// DefaultTimeout 是录入页的有效期：超时后令牌失效，进程退出。
const DefaultTimeout = time.Hour

//go:embed page.html
var pageSource string

// pageAssets 是录入页里的截图：欢迎屏的管理台截图，以及腾讯云控制台的创建子用户步骤。
//
//go:embed assets/*.webp
var pageAssets embed.FS

var pageTemplate = template.Must(template.New("page").Parse(pageSource))

// Options 控制一次录入。
type Options struct {
	// Output 是要写入的 moox.toml 路径，秘密文件写在同一目录；两份任何一份已存在都拒绝覆盖。
	Output string
	// EnsureDir 为 true 时，输出目录不存在则先校验无符号链接祖先再以 0700 自动创建（用于默认的 ~/.config/moox）。
	EnsureDir bool
	// Timeout 为零时用 DefaultTimeout。
	Timeout time.Duration
	// Open 为空时用系统默认浏览器；测试里替换。
	Open func(url string) error
	// Notice 接收给用户看的提示（不含任何填写的值）；为空则丢弃。
	Notice io.Writer
	// Cloud 与 Prober 为空时用腾讯云接口和真实的环境检测；测试里替换。
	Cloud  Cloud
	Prober Prober
	// KeyStore 为空时用本机的系统钥匙串（没有钥匙串时用仅本人可读的密钥文件）。
	KeyStore configcrypt.KeyStore
	// Replace 为 true 时允许覆盖已有配置：用户提交后先把已有的两份文件改名备份（<文件名>.bak-<时间>）再写新的；
	// 没提交（关掉页面、超时）时已有文件原样不动。解密密钥沿用本机已有的，备份仍能解密。
	Replace bool
}

// Result 只含「写到哪里、有哪些主机」，不含任何值。
type Result struct {
	Path        string   `json:"path"`
	SecretsPath string   `json:"secrets_path"`
	Hosts       []string `json:"hosts"`
	// Mode 是部署模式（standard 或 express）。
	Mode string `json:"mode"`
	// Spaces 是极速体验勾选的市场空间，安装时拼成 setup install --space-id；标准部署为空。
	Spaces []string `json:"spaces,omitempty"`
	// Backups 是 Replace 时已有配置改名后的备份路径；没有已有配置时为空。
	Backups []string `json:"backups,omitempty"`
}

// Run 起一个只绑回环地址的一次性页面，等用户提交，渲染并写出 moox.toml（明文）与 moox.secrets.toml（加密），都是 0600、不覆盖已有文件。
// 令牌放在 URL 路径里，写出成功后立即失效；超时或取消时返回错误且不写任何文件。
func Run(ctx context.Context, options Options) (Result, error) {
	output, err := filepath.Abs(options.Output)
	if err != nil || options.Output == "" {
		return Result{}, errors.New("需要指定输出文件路径")
	}
	if options.EnsureDir {
		if err := ensureDefaultConfigDir(filepath.Dir(output)); err != nil {
			return Result{}, err
		}
	}
	for _, path := range []string{output, topology.SecretsPathFor(output)} {
		if err := checkOutput(path, options.Replace); err != nil {
			return Result{}, err
		}
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	notice := options.Notice
	if notice == nil {
		notice = io.Discard
	}
	open := options.Open
	if open == nil {
		open = browseropen.Open
	}

	keys := options.KeyStore
	if keys == nil {
		keys = configcrypt.Default()
	}
	listener, err := listenLocal()
	if err != nil {
		return Result{}, err
	}
	session, err := newSession(listener.Addr().String(), output, time.Now().Add(timeout), keys)
	if err != nil {
		_ = listener.Close()
		return Result{}, err
	}
	session.replace = options.Replace
	cloud := options.Cloud
	if cloud == nil {
		cloud = tencentCloud{}
	}
	session.cloud = newCloudCache(cloud)
	session.prober = options.Prober
	if session.prober == nil {
		session.prober = systemProber{}
	}
	return serveLocal(ctx, listener, session.localPage, serveOptions{Timeout: timeout, Open: open, Notice: notice, Name: "录入页"}, session.result)
}

// checkOutput 在起页面之前就确认输出位置可用，免得用户填完才发现写不进去。replace 时已有文件留到提交时再改名备份。
func checkOutput(path string, replace bool) error {
	if info, err := os.Lstat(path); err == nil {
		if !replace {
			return fmt.Errorf("%s 已存在，不会覆盖：先问用户沿用还是重新填写；重新填写用 --replace（提交后自动改名备份旧文件），或用 --output 指定新的路径", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s 不是普通文件，不能改名备份", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || !info.IsDir() {
		return fmt.Errorf("输出目录 %s 不存在", filepath.Dir(path))
	}
	return nil
}

// ensureDefaultConfigDir 在默认 ~/.config/moox 尚未创建时安全建目录（0700），
// 并无论目录是否已存在，均统一以 fsutil.OpenPhysicalRoot(absDir, true) 校验无符号链接/Junction 祖先、属主与 0700 权限，
// 与后续 setup operator 的 identitybundle 物理目录要求完全一致。
func ensureDefaultConfigDir(dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if _, statErr := os.Lstat(absDir); errors.Is(statErr, os.ErrNotExist) {
		ancestor := filepath.Dir(absDir)
		for {
			if _, err := os.Lstat(ancestor); err == nil {
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			parent := filepath.Dir(ancestor)
			if parent == ancestor {
				break
			}
			ancestor = parent
		}
		if err := fsutil.VerifyNoSymlinkAncestors(ancestor); err != nil {
			return fmt.Errorf("默认配置目录 %s 的上级路径含符号链接（%w）；请用 --output 或 MOOX_CONFIG 指定物理目录", absDir, err)
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return fmt.Errorf("创建默认配置目录 %s 失败：%w", absDir, err)
		}
	} else if statErr != nil {
		return statErr
	}
	root, err := fsutil.OpenPhysicalRoot(absDir, true)
	if err != nil {
		return fmt.Errorf("默认配置目录 %s 不满足物理私密目录要求（%w）；请修正目录权限为 0700 并移除符号链接/Junction，或用 --output / MOOX_CONFIG 指定物理目录", absDir, err)
	}
	return root.Close()
}

type session struct {
	*localPage
	output  string
	replace bool
	keys    configcrypt.KeyStore
	cloud   *cloudCache
	prober  Prober
	result  chan Result
}

// newSession 的 deadline 只用于让页面显示倒计时；真正的超时由 serveLocal 负责。
func newSession(addr, output string, deadline time.Time, keys configcrypt.KeyStore) (*session, error) {
	roles, err := loadRoles()
	if err != nil {
		return nil, err
	}
	page, err := newLocalPage(addr, pageTemplate, map[string]any{"roles": roles, "deadline": deadline.UnixMilli(), "key_store": keys.Where()})
	if err != nil {
		return nil, err
	}
	page.assets = assetsFS()
	s := &session{localPage: page, output: output, keys: keys, result: make(chan Result, 1)}
	page.routes = map[string]http.HandlerFunc{
		"submit":         s.submit,
		"tencent/verify": s.verifyTencent,
		"tencent/lookup": s.lookupServer,
		"ssh/key":        s.sshKey,
		"ssh/reach":      s.reach,
		"ssh/check":      s.checkLogin,
		"ssh/trust":      s.trustHost,
		"ssh/reset-host": s.resetHost,
		"ssh/authorize":  s.authorize,
		"factor/check":   s.checkFactor,
		"express/check":  s.checkExpress,
	}
	return s, nil
}

func (s *session) verifyTencent(w http.ResponseWriter, r *http.Request) {
	var keys Keys
	if !s.decode(w, r, &keys) {
		return
	}
	account, err := s.cloud.verify(r.Context(), keys)
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error()})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Account: &account})
}

func (s *session) lookupServer(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Tencent Keys   `json:"tencent"`
		Address string `json:"address"`
	}
	if !s.decode(w, r, &request) {
		return
	}
	instance, err := s.cloud.lookup(r.Context(), request.Tencent, request.Address)
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error()})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Instance: &instance})
}

// sshKey 返回本机的 MooX 公钥（没有时生成），页面展示给用户并用于生成 ssh-copy-id 命令。
func (s *session) sshKey(w http.ResponseWriter, r *http.Request) {
	key, err := ensureSSHKey()
	if err != nil {
		reply(w, http.StatusInternalServerError, response{Message: err.Error()})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Key: &key})
}

// reach 只测网络连通（TCP 端口和 SSH 问候），让用户在填完 IP 后就能发现 IP、端口和防火墙的问题。
func (s *session) reach(w http.ResponseWriter, r *http.Request) {
	var target SSHTarget
	if !s.decode(w, r, &target) {
		return
	}
	target, err := target.normalize("服务器")
	var banner string
	if err == nil {
		banner, err = s.prober.Reach(r.Context(), target)
	}
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error()})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Message: "网络通畅，对方的 SSH 服务正常（" + banner + "）。SSH 用户名和登录方式在下一步验证。"})
}

func (s *session) checkLogin(w http.ResponseWriter, r *http.Request) {
	var target SSHTarget
	if !s.decode(w, r, &target) {
		return
	}
	s.replyLogin(w, r, target, func(SSHTarget) error { return nil })
}

// trustHost 在用户确认指纹后记录服务器的主机密钥，再检测一次免密登录。
func (s *session) trustHost(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Target      SSHTarget `json:"target"`
		Fingerprint string    `json:"fingerprint"`
	}
	if !s.decode(w, r, &request) {
		return
	}
	s.replyLogin(w, r, request.Target, func(target SSHTarget) error {
		if err := checkText("主机指纹", strings.TrimSpace(request.Fingerprint), true); err != nil {
			return err
		}
		return s.prober.Trust(r.Context(), target, request.Fingerprint)
	})
}

// resetHost 清除本机记录的这台主机的指纹，再检测一次；页面随后会重新要求核对指纹。
func (s *session) resetHost(w http.ResponseWriter, r *http.Request) {
	var target SSHTarget
	if !s.decode(w, r, &target) {
		return
	}
	s.replyLogin(w, r, target, func(target SSHTarget) error { return s.prober.Reset(r.Context(), target) })
}

// authorize 用一次性的密码安装 MooX 公钥，再检测一次免密登录。密码不保存、不写日志。
func (s *session) authorize(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Target   SSHTarget `json:"target"`
		Password string    `json:"password"`
	}
	if !s.decode(w, r, &request) {
		return
	}
	defer func() { request.Password = "" }()
	s.replyLogin(w, r, request.Target, func(target SSHTarget) error {
		if err := checkText("SSH 密码", request.Password, true); err != nil {
			return err
		}
		return s.prober.Authorize(r.Context(), target, request.Password)
	})
}

// replyLogin 校验目标、先执行 before（记录指纹或安装公钥），再报告免密登录状态和手工开通的命令。
func (s *session) replyLogin(w http.ResponseWriter, r *http.Request, target SSHTarget, before func(SSHTarget) error) {
	target, err := target.normalize("服务器")
	if err == nil {
		err = before(target)
	}
	var report LoginReport
	if err == nil {
		report, err = s.prober.Login(r.Context(), target)
	}
	if err != nil {
		var fixable *resettableError
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error(), Resettable: errors.As(err, &fixable)})
		return
	}
	login := loginReply{LoginReport: report}
	if !report.Ready && report.HostKey == "" {
		if key, err := ensureSSHKey(); err == nil {
			login.CopyID = copyIDCommand(key, target)
		}
	}
	reply(w, http.StatusOK, response{OK: true, Login: &login})
}

// loginReply 在还没安装公钥时附带用户可以自己在终端执行的 ssh-copy-id 命令。
type loginReply struct {
	LoginReport
	CopyID string `json:"copy_id,omitempty"`
}

func (s *session) checkFactor(w http.ResponseWriter, r *http.Request) {
	var target SSHTarget
	if !s.decode(w, r, &target) {
		return
	}
	report, err := s.probe(r.Context(), target)
	if err != nil {
		var fixable *resettableError
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error(), Resettable: errors.As(err, &fixable)})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Report: &report})
}

// checkExpress 检测一体机：拦截项、建议配置与各市场的行情源。
func (s *session) checkExpress(w http.ResponseWriter, r *http.Request) {
	var target SSHTarget
	if !s.decode(w, r, &target) {
		return
	}
	target, err := target.normalize("服务器")
	var report ExpressReport
	if err == nil {
		report, err = s.prober.Express(r.Context(), target, true)
	}
	if err != nil {
		var fixable *resettableError
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error(), Resettable: errors.As(err, &fixable)})
		return
	}
	reply(w, http.StatusOK, response{OK: true, Express: &report})
}

// expressCheck 是提交时的一体机检测：只看拦截项，不测行情源。
func (s *session) expressCheck(ctx context.Context, target SSHTarget) (ExpressReport, error) {
	return s.prober.Express(ctx, target, false)
}

func (s *session) probe(ctx context.Context, target SSHTarget) (ProbeReport, error) {
	target, err := target.normalize("因子机")
	if err != nil {
		return ProbeReport{}, err
	}
	return s.prober.Probe(ctx, target)
}

func (s *session) login(ctx context.Context, target SSHTarget) (LoginReport, error) {
	return s.prober.Login(ctx, target)
}

func (s *session) submit(w http.ResponseWriter, r *http.Request) {
	var request Request
	if !s.decode(w, r, &request) {
		return
	}
	rendered, err := Render(r.Context(), &request, Environment{Verify: s.cloud.verify, Lookup: s.cloud.lookup, Login: s.login, Probe: s.probe, Express: s.expressCheck})
	if err != nil {
		// 校验没过不消耗令牌：用户改完可以直接再提交。
		reply(w, http.StatusUnprocessableEntity, response{Message: err.Error()})
		return
	}
	sealed, err := configcrypt.Encrypt(rendered.Secrets, s.keys)
	clear(rendered.Secrets)
	if err != nil {
		reply(w, http.StatusInternalServerError, response{Message: "加密配置失败：" + err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		reply(w, http.StatusGone, response{Message: "页面已使用完毕"})
		return
	}
	secretsPath := topology.SecretsPathFor(s.output)
	var backups []backupMove
	if s.replace {
		if backups, err = backupExisting(time.Now(), s.output, secretsPath); err != nil {
			reply(w, http.StatusInternalServerError, response{Message: err.Error()})
			return
		}
	}
	if err := writePair(s.output, rendered.Config, secretsPath, sealed); err != nil {
		restoreBackups(backups)
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrExist) {
			status = http.StatusConflict
		}
		reply(w, status, response{Message: err.Error()})
		return
	}
	s.done = true
	result := Result{Path: s.output, SecretsPath: secretsPath, Mode: request.Mode, Spaces: request.Spaces}
	for _, move := range backups {
		result.Backups = append(result.Backups, move.to)
	}
	for _, host := range request.hosts {
		result.Hosts = append(result.Hosts, host.ID)
	}
	reply(w, http.StatusOK, response{OK: true})
	s.result <- result
}

type backupMove struct{ from, to string }

// backupExisting 把已有的配置改名为 <文件名>.bak-<时间>（同一目录、不覆盖已有备份）；中途失败时把已改名的还原。
func backupExisting(now time.Time, paths ...string) ([]backupMove, error) {
	stamp := now.Format("20060102-150405")
	var moves []backupMove
	for _, path := range paths {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			restoreBackups(moves)
			return nil, err
		}
		target := path + ".bak-" + stamp
		if _, err := os.Lstat(target); err == nil {
			restoreBackups(moves)
			return nil, fmt.Errorf("备份文件 %s 已存在，请稍后再提交", target)
		}
		if err := os.Rename(path, target); err != nil {
			restoreBackups(moves)
			return nil, fmt.Errorf("改名备份 %s 失败: %w", path, err)
		}
		moves = append(moves, backupMove{from: path, to: target})
	}
	return moves, nil
}

// restoreBackups 在新配置写不成时把改名的旧配置还原回去。
func restoreBackups(moves []backupMove) {
	for i := len(moves) - 1; i >= 0; i-- {
		_ = os.Rename(moves[i].to, moves[i].from)
	}
}

// writePair 新建两份文件：先写秘密文件，再写 moox.toml；后一份写不成时删掉前一份，不留下只有一半的配置。
func writePair(configPath string, config []byte, secretsPath string, secrets []byte) error {
	if err := writeNew(secretsPath, secrets); err != nil {
		return err
	}
	if err := writeNew(configPath, config); err != nil {
		_ = os.Remove(secretsPath)
		return err
	}
	return nil
}

// writeNew 创建新文件（已存在则失败）、权限 0600，写完落盘；写失败时删掉半截文件。
func writeNew(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s 已存在，不会覆盖：请先改名备份，或用 --output 指定新的路径: %w", path, os.ErrExist)
		}
		return fmt.Errorf("无法创建 %s: %w", path, err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	return nil
}

func assetsFS() fs.FS {
	sub, err := fs.Sub(pageAssets, "assets")
	if err != nil {
		panic(err)
	}
	return sub
}
