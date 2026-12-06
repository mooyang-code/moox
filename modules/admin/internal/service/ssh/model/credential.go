package model

import (
	"encoding/json"
	"errors"
	"fmt"

	mooxsecurity "github.com/mooyang-code/moox/packages/security"
)

// Credential 是主机的 SSH 登录凭据（密码或私钥）明文。它整体序列化成 JSON，用 Admin 主密钥 AES-GCM 加密后
// 存进 t_hosts.c_ssh_credential，随主机行一起增删；只有主机同步写它、SSH 服务读它，不经过密钥管理接口。
type Credential struct {
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
}

// Validate 要求密码与私钥恰好给一个，口令只能配合私钥。
func (c Credential) Validate() error {
	switch {
	case c.Password == "" && c.PrivateKey == "":
		return errors.New("SSH 凭据必须提供密码或私钥")
	case c.Password != "" && c.PrivateKey != "":
		return errors.New("SSH 凭据不能同时提供密码和私钥")
	case c.Password != "" && c.Passphrase != "":
		return errors.New("私钥口令只能配合私钥使用")
	}
	return nil
}

// Seal 校验后序列化并加密，返回写入 t_hosts.c_ssh_credential 的密文。错误信息不含凭据内容。
func (c Credential) Seal(encryptionKey string) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return mooxsecurity.Encrypt(string(raw), encryptionKey)
}

// OpenCredential 解密 t_hosts.c_ssh_credential 并解析成凭据。
func OpenCredential(sealed, encryptionKey string) (Credential, error) {
	plain, err := mooxsecurity.Decrypt(sealed, encryptionKey)
	if err != nil {
		return Credential{}, fmt.Errorf("解密主机 SSH 凭据失败: %w", err)
	}
	var c Credential
	if err := json.Unmarshal([]byte(plain), &c); err != nil {
		return Credential{}, fmt.Errorf("SSH 凭据格式无效: %w", err)
	}
	return c, c.Validate()
}
