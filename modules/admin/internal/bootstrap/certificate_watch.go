package bootstrap

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/admin/internal/pki"
	"github.com/mooyang-code/moox/modules/admin/internal/service/sysdeploy"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	certificateWatchTimerService = "trpc.moox.admin.certificates.timer"
	certificateWatchTimeout      = 30 * time.Second
	certificateExpiryWarning     = 90 * 24 * time.Hour
	// hostCertificatePrefix 是主机证书在告警里的对象名前缀，后接主机 ID。
	hostCertificatePrefix = "host_gateway@"

	attentionCertificateInvalid  = "certificate_invalid"
	attentionCertificateExpiring = "certificate_expiring"
)

var adminAttentionKinds = []report.AttentionKind{
	{Kind: attentionCertificateInvalid, Name: "证书巡检失败", Severity: report.AttentionCritical},
	{Kind: attentionCertificateExpiring, Name: "证书将在 90 天内到期", Severity: report.AttentionWarning},
}

// certificateWatch 只读取固定的公开证书路径，不初始化 PKI、不读私钥、不签发或修复缺失的信任根；
// 巡检结果作为关注项经指标上报给 Monitor，由检查表统一展示与告警。
type certificateWatch struct {
	PKIDir    string
	Hosts     func(context.Context) ([]pki.HostIdentity, error)
	Now       func() time.Time
	Attention *report.Attention
}

// adminPKIDir 是 MooX CA 所在目录：MOOX_ADMIN_PKI_DIR；没设时用 Admin 主密钥同目录下的 pki/，都没有时是 ../secrets/pki。
func adminPKIDir() string {
	if dir := strings.TrimSpace(os.Getenv("MOOX_ADMIN_PKI_DIR")); dir != "" {
		return dir
	}
	if master := strings.TrimSpace(os.Getenv("MOOX_ADMIN_ENCRYPTION_KEY_FILE")); master != "" {
		return filepath.Join(filepath.Dir(master), "pki")
	}
	return filepath.Join("..", "secrets", "pki")
}

func newCertificateWatchFromEnvironment(db *gorm.DB, attention *report.Attention) certificateWatch {
	return certificateWatch{
		PKIDir:    adminPKIDir(),
		Now:       time.Now,
		Attention: attention,
		Hosts: func(ctx context.Context) ([]pki.HostIdentity, error) {
			if db == nil {
				return nil, errors.New("主机证书清单需要可用的 Admin 数据库")
			}
			var rows []sysdeploy.HostRecord
			if err := db.WithContext(ctx).Select("c_host_id", "c_address", "c_private_address").Order("c_host_id").Limit(1025).Find(&rows).Error; err != nil {
				return nil, errors.New("已登记主机证书清单不可用")
			}
			hosts := make([]pki.HostIdentity, 0, len(rows))
			for _, row := range rows {
				hosts = append(hosts, pki.HostIdentity{HostID: row.HostID, Address: row.Address, PrivateAddress: row.PrivateAddress})
			}
			return hosts, nil
		},
	}
}

type certificateFinding struct {
	name, detail string
}

func (w certificateWatch) Validate(ctx context.Context) error {
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now().UTC()
	}
	var failures, warnings []certificateFinding
	fail := func(name string, err error) {
		detail := err.Error()
		// 主机证书的问题都靠重新部署这台主机的网关重签；写在告警里，看到就能处理。整条要短：全部关注项合起来只有 480 字节。
		if hostID, ok := strings.CutPrefix(name, hostCertificatePrefix); ok {
			detail += fmt.Sprintf("（重签：moox-cli setup deploy --host %s --component host-gateway，再重启它）", hostID)
		}
		failures = append(failures, certificateFinding{name, detail})
	}
	inspect := func(name string, certificates []*x509.Certificate) error {
		if err := validateCertificateTimes(certificates, now); err != nil {
			fail(name, err)
			return err
		}
		for _, cert := range certificates {
			log.DebugContextf(ctx, "certificate_watch name=%s sha256=%x not_after=%s", name, sha256.Sum256(cert.Raw), cert.NotAfter.UTC().Format(time.RFC3339))
			if !cert.NotAfter.After(now.Add(certificateExpiryWarning)) {
				warnings = append(warnings, certificateFinding{name, "expires at " + cert.NotAfter.UTC().Format(time.RFC3339)})
			}
		}
		return nil
	}
	root, err := openPublicPKIRoot(w.PKIDir)
	if err != nil {
		fail("moox_ca", err)
	} else {
		defer root.Close()
		certificates, err := readPublicCertificateBundle(root, "ca.crt")
		var ca *x509.Certificate
		if err != nil {
			fail("moox_ca", err)
		} else if len(certificates) != 1 || !certificates[0].IsCA || !certificates[0].BasicConstraintsValid || certificates[0].CheckSignatureFrom(certificates[0]) != nil {
			fail("moox_ca", errors.New("MooX root must be one valid self-signed CA certificate"))
		} else if inspect("moox_ca", certificates) == nil {
			ca = certificates[0]
		}
		var hosts []pki.HostIdentity
		if w.Hosts == nil {
			fail("host_inventory", errors.New("registered host certificate inventory is not configured"))
		} else if hosts, err = w.Hosts(ctx); err != nil {
			fail("host_inventory", err)
		} else if len(hosts) == 0 || len(hosts) > 1024 {
			fail("host_inventory", errors.New("registered host certificate inventory requires 1..1024 hosts"))
		} else {
			seen := map[string]bool{}
			for _, host := range hosts {
				if ctx.Err() != nil {
					fail("host_inventory", ctx.Err())
					break
				}
				if !servicecatalog.ValidHostID(host.HostID) || seen[host.HostID] || !servicecatalog.ValidHostAddress(host.Address) || host.PrivateAddress != "" && !servicecatalog.ValidHostAddress(host.PrivateAddress) {
					fail("host_inventory", errors.New("registered host identity is invalid or duplicated"))
					continue
				}
				seen[host.HostID] = true
				// 主机证书同时是这台主机上主机网关与 EventBus 的服务端证书。
				name := hostCertificatePrefix + host.HostID
				certificates, err := readPublicCertificateBundle(root, "hosts/"+host.HostID+".crt")
				if err != nil {
					fail(name, err)
					continue
				}
				if len(certificates) != 1 || certificates[0].IsCA {
					fail(name, errors.New("host inventory must contain exactly one server certificate"))
					continue
				}
				if inspect(name, certificates) != nil || ca == nil {
					continue
				}
				roots := x509.NewCertPool()
				roots.AddCert(ca)
				if _, err := certificates[0].Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now}); err != nil {
					fail(name, errors.New("证书不是当前 MooX CA 签发的服务端证书"))
					continue
				}
				var missing []string
				for _, identity := range []string{host.HostID, host.Address, host.PrivateAddress} {
					if identity != "" && certificates[0].VerifyHostname(identity) != nil && !slices.Contains(missing, identity) {
						missing = append(missing, identity)
					}
				}
				if len(missing) != 0 {
					fail(name, fmt.Errorf("证书 SAN 缺少登记的 %s", strings.Join(missing, "、")))
				}
			}
		}
	}
	w.reportFindings(ctx, failures, warnings)
	if len(failures) != 0 {
		return fmt.Errorf("certificate watch found %d invalid or unavailable public certificates/inventories", len(failures))
	}
	log.DebugContextf(ctx, "certificate_watch completed expiry_warnings=%d", len(warnings))
	return ctx.Err()
}

func (w certificateWatch) reportFindings(ctx context.Context, failures, warnings []certificateFinding) {
	items := map[string][]string{}
	for _, finding := range failures {
		log.WarnContextf(ctx, "certificate_watch severity=critical name=%s detail=%s", finding.name, finding.detail)
		items[attentionCertificateInvalid] = append(items[attentionCertificateInvalid], finding.name+": "+finding.detail)
	}
	for _, finding := range warnings {
		log.WarnContextf(ctx, "certificate_watch severity=warning name=%s detail=%s", finding.name, finding.detail)
		items[attentionCertificateExpiring] = append(items[attentionCertificateExpiring], finding.name+": "+finding.detail)
	}
	if w.Attention != nil {
		w.Attention.Set("certificate_watch", items)
	}
}
