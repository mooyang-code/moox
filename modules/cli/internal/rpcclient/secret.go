package rpcclient

import (
	"context"
	"fmt"

	adminpb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
)

const secretMgrService = "trpc.moox.ops.SecretMgr"

func (c *Client) GetSecretValue(ctx context.Context, secretID string) (*adminpb.SecretMaterial, error) {
	rsp := &adminpb.GetSecretValueRsp{}
	if err := c.InvokeChecked(ctx, secretMgrService, "GetSecretValue", &adminpb.GetSecretValueReq{SecretId: secretID}, rsp); err != nil {
		return nil, err
	}
	secret := rsp.GetSecret()
	if secret == nil {
		return nil, fmt.Errorf("GetSecretValue: 响应缺少 secret")
	}
	if secret.GetStatus() != "active" || secret.GetCategory() != "cloud" || secret.GetProvider() != "tencent" {
		return nil, fmt.Errorf("secret must be active category=cloud provider=tencent")
	}
	return secret, nil
}
