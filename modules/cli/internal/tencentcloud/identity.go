package tencentcloud

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	sts "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/sts/v20180813"
)

type CallerIdentity struct {
	Provider  string
	AccountID string
	RequestID string
}

type IdentityOptions struct {
	Credentials Credentials
	Endpoint    string
	HTTPClient  *http.Client
}

type IdentityValidator struct {
	client *sts.Client
}

const defaultIdentityRegion = "ap-guangzhou"

func NewIdentityValidator(options IdentityOptions) (*IdentityValidator, error) {
	if err := options.Credentials.validate(); err != nil {
		return nil, err
	}
	clientProfile := profile.NewClientProfile()
	clientProfile.HttpProfile.ReqTimeout = 15
	if endpoint := strings.TrimSpace(options.Endpoint); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Host == "" {
			return nil, ErrRequestFailed
		}
		clientProfile.HttpProfile.Scheme = strings.ToUpper(parsed.Scheme)
		clientProfile.HttpProfile.Endpoint = parsed.Host
	}
	credential := common.NewCredential(strings.TrimSpace(options.Credentials.SecretID), options.Credentials.SecretKey)
	client, err := sts.NewClient(credential, defaultIdentityRegion, clientProfile)
	if err != nil {
		return nil, ErrRequestFailed
	}
	client.WithHttpTransport(httpTransport(options.HTTPClient))
	return &IdentityValidator{client: client}, nil
}

func (v *IdentityValidator) GetCallerIdentity(ctx context.Context) (CallerIdentity, error) {
	response, err := v.client.GetCallerIdentityWithContext(ctx, sts.NewGetCallerIdentityRequest())
	if err != nil {
		return CallerIdentity{}, sanitizedSDKError(err)
	}
	if response == nil || response.Response == nil || response.Response.AccountId == nil {
		return CallerIdentity{}, ErrRequestFailed
	}
	identity := CallerIdentity{
		Provider:  "tencent",
		AccountID: pointerString(response.Response.AccountId),
		RequestID: pointerString(response.Response.RequestId),
	}
	if identity.AccountID == "" {
		return CallerIdentity{}, ErrRequestFailed
	}
	return identity, nil
}

func pointerString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
