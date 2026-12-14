package identitybundle

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/fsutil"
	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/servicecatalog/hostbundle"
)

// 操作电脑身份目录（~/.config/moox）里的文件。
const (
	// OperatorKeyFile 是 moox-cli 的签名私钥，只在这台电脑上生成、保存。
	OperatorKeyFile = "moox-cli.key"
	// OperatorPinFile 记下控制机与 MooX CA 的指纹；OperatorCAFile 是按这个指纹校验过的根证书。
	OperatorPinFile = "gateway-bootstrap.json"
	OperatorCAFile  = "moox-ca.crt"
)

// OperatorPin 是第一次部署控制机时记下的公开信息：之后取别的主机的身份包都按这个 CA 校验。
type OperatorPin struct {
	ControlHostID string `json:"control_host_id"`
	CA            string `json:"ca_sha256"`
}

func ensurePhysicalOperatorDir(directory string, create bool) (*os.Root, string, error) {
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return nil, "", err
	}
	if _, statErr := os.Lstat(absDir); errors.Is(statErr, fs.ErrNotExist) {
		if !create {
			return nil, absDir, fs.ErrNotExist
		}
		// 在 MkdirAll 之前校验最近已存在的祖先目录无符号链接/Junction，避免失败前穿透上级软链创建子目录。
		ancestor := filepath.Dir(absDir)
		for {
			if _, err := os.Lstat(ancestor); err == nil {
				break
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, absDir, err
			}
			parent := filepath.Dir(ancestor)
			if parent == ancestor {
				break
			}
			ancestor = parent
		}
		if err := fsutil.VerifyNoSymlinkAncestors(ancestor); err != nil {
			return nil, absDir, err
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return nil, absDir, err
		}
	} else if statErr != nil {
		return nil, absDir, statErr
	}
	root, err := fsutil.OpenPhysicalRoot(absDir, true)
	if err != nil {
		return nil, absDir, err
	}
	return root, absDir, nil
}

func ReadOperatorPin(directory string) (OperatorPin, error) {
	var pin OperatorPin
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return pin, err
	}
	root, err := fsutil.OpenPhysicalRoot(absDir, true)
	if err != nil {
		return pin, err
	}
	defer root.Close()
	raw, err := fsutil.ReadPrivate(root, OperatorPinFile, 4096)
	if err != nil {
		return pin, err
	}
	if err := canonical(raw, &pin); err != nil {
		return pin, err
	}
	if pin.ControlHostID == "" || !validHash(pin.CA) {
		return pin, errors.New("operator bootstrap pin is invalid")
	}
	return pin, nil
}

// InstallOperatorTrust 把已校验的控制机身份包里的根证书与它的指纹存到这台电脑。已有的指纹属于另一套 CA 时拒绝：
// 换部署要先清掉旧的（setup wipe 会做）。
func InstallOperatorTrust(directory string, source hostbundle.Metadata, ca []byte) error {
	if _, err := certificate(ca, source.CA.CertificateInfo); err != nil {
		return err
	}
	root, _, err := ensurePhysicalOperatorDir(directory, true)
	if err != nil {
		return err
	}
	defer root.Close()
	pin, err := json.Marshal(OperatorPin{ControlHostID: source.ControlHostID, CA: source.CA.SHA256})
	if err != nil {
		return err
	}
	pin = append(pin, '\n')
	createdPin := false
	if _, err := root.Lstat(OperatorPinFile); err == nil {
		old, err := fsutil.ReadPrivate(root, OperatorPinFile, 4096)
		if err != nil || !bytes.Equal(old, pin) {
			return errors.New("installed operator identity belongs to another control CA")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	} else {
		if err := fsutil.WritePrivate(root, OperatorPinFile, pin, false); err != nil {
			return err
		}
		createdPin = true
	}
	// 操作端经 control 中转连接只能出站的主机时用这份根证书校验证书。
	if err := fsutil.WritePrivate(root, OperatorCAFile, ca, true); err != nil {
		if createdPin {
			_ = root.Remove(OperatorPinFile)
		}
		return err
	}
	return nil
}

// InstallOperatorTrustFromCA 校验经控制机 SSH 取回的独立自签名 MooX CA 根证书（{部署根}/secrets/moox-ca.crt），
// 将其与指纹写入这台电脑的操作员身份目录（供 setup operator --register 在无 moox-bundle 的新电脑上一步完成信任接管）。
func InstallOperatorTrustFromCA(directory, controlHostID string, ca []byte) (string, error) {
	if !servicecatalog.ValidHostID(controlHostID) {
		return "", errors.New("invalid control host id")
	}
	der, err := onePEM(ca, "CERTIFICATE")
	if err != nil {
		return "", err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", errors.New("invalid control CA certificate")
	}
	now := time.Now()
	if !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage&x509.KeyUsageCertSign == 0 ||
		now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) || cert.CheckSignatureFrom(cert) != nil {
		return "", errors.New("control CA is not a valid current self-signed trust root")
	}
	sha := digest(der)
	meta := hostbundle.Metadata{
		ControlHostID: controlHostID,
		CA: hostbundle.CAInfo{
			CertificateInfo: hostbundle.CertificateInfo{
				SHA256:   sha,
				Serial:   cert.SerialNumber.Text(16),
				NotAfter: cert.NotAfter,
			},
		},
	}
	if err := InstallOperatorTrust(directory, meta, ca); err != nil {
		return "", err
	}
	return sha, nil
}

// RemoveOperatorTrust 删除这台电脑上记的控制机指纹与根证书。全新的控制机会生成新的 CA，旧的对不上。
// moox-cli 的私钥不动：新的控制机 bootstrap 时登记的就是它的公钥。
func RemoveOperatorTrust(directory string) error {
	return removeFiles(directory, OperatorPinFile, OperatorCAFile)
}

// RemoveOperatorIdentity 删除这台电脑上的全部操作员身份（清空全部主机之后）：指纹、根证书与 moox-cli 的私钥。
func RemoveOperatorIdentity(directory string) error {
	return removeFiles(directory, OperatorPinFile, OperatorCAFile, OperatorKeyFile)
}

func removeFiles(directory string, names ...string) error {
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	if _, statErr := os.Lstat(absDir); errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	root, err := fsutil.OpenPhysicalRoot(absDir, false)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range names {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ReadOperatorKey 读这台电脑上 moox-cli 的签名私钥。
func ReadOperatorKey(directory string) (ed25519.PrivateKey, error) {
	return gatewayauth.ReadSigningKey(filepath.Join(directory, OperatorKeyFile))
}

// EnsureSigningKeyFile 读一个签名私钥文件；没有时生成一把写进去（0600，所在目录 0700）。已有的文件原样复用，
// 所以重跑不会换掉密钥。created 报告这次是不是新生成的。
func EnsureSigningKeyFile(path string) (key ed25519.PrivateKey, created bool, err error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, false, err
	}
	dir, name := filepath.Dir(absPath), filepath.Base(absPath)
	root, _, err := ensurePhysicalOperatorDir(dir, true)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	if _, statErr := root.Lstat(name); statErr == nil {
		key, err = gatewayauth.ReadSigningKey(absPath)
		if err != nil {
			return nil, false, fmt.Errorf("已有的签名私钥 %s 读不出来（%w）；确认不再需要它之后删掉再重跑", path, err)
		}
		return key, false, nil
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, false, statErr
	}
	if key, err = gatewayauth.GenerateSigningKey(); err != nil {
		return nil, false, err
	}
	// O_EXCL：两个命令同时生成时只有一个成功，另一个报错后重跑会读到同一把。
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, err
	}
	_, writeErr := file.WriteString(gatewayauth.EncodeSigningKey(key) + "\n")
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		_ = root.Remove(name)
		return nil, false, err
	}
	if err := restrictPrivateKeyFile(absPath); err != nil {
		_ = root.Remove(name)
		return nil, false, err
	}
	return key, true, nil
}

// PublicKey 返回私钥对应公钥的 base64 写法。
func PublicKey(key ed25519.PrivateKey) string {
	return gatewayauth.EncodePublicKey(gatewayauth.Credentials{Key: key}.PublicKey())
}
