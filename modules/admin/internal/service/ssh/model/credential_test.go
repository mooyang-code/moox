package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const testKey = "0123456789abcdef0123456789abcdef"

// 加密后的密文里没有明文；同一把主密钥解得回来，别的密钥解不开。
func TestCredentialSealAndOpen(t *testing.T) {
	credential := Credential{PrivateKey: "-----PRIVATE KEY-----", Passphrase: "phrase"}
	sealed, err := credential.Seal(testKey)
	require.NoError(t, err)
	require.NotContains(t, sealed, "PRIVATE KEY")
	require.NotContains(t, sealed, "phrase")

	opened, err := OpenCredential(sealed, testKey)
	require.NoError(t, err)
	require.Equal(t, credential, opened)

	_, err = OpenCredential(sealed, "another-key-0123456789abcdef0123")
	require.Error(t, err)
	_, err = OpenCredential("", testKey)
	require.Error(t, err)
}

func TestCredentialSealRejectsInvalidCredential(t *testing.T) {
	for name, credential := range map[string]Credential{
		"空凭据":     {},
		"密码和私钥都有": {Password: "p", PrivateKey: "k"},
		"密码带口令":   {Password: "p", Passphrase: "x"},
	} {
		_, err := credential.Seal(testKey)
		require.Error(t, err, name)
	}
	_, err := Credential{Password: "p"}.Seal("")
	require.Error(t, err, "没有主密钥不能加密")
}
